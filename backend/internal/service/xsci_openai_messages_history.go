package service

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

// [OXSCI] P198 T9: what the Messages translation (ForwardAsAnthropic, Responses
// upstream) sends of the conversation history to an OpenAI account.

// xsciReplaysOpenAIReasoning reports whether the account takes GPT's own
// encrypted reasoning back between turns (A1): an OpenAI account, ChatGPT seat
// or API key. Grok and the other Responses targets keep skipping it.
func xsciReplaysOpenAIReasoning(account *Account) bool {
	if account == nil || account.Platform != PlatformOpenAI {
		return false
	}
	return account.UsesOpenAICodexProtocol() || account.Type == AccountTypeAPIKey
}

// xsciOpenAIReasoningReplayIssuer names whose GPT reasoning blobs the account
// can read back, for the translation (apicompat.OpenAIReasoningIssuer): Amazon
// Bedrock for an API key on a Bedrock endpoint, OpenAI for any other OpenAI
// account, none when the account takes no reasoning back. [OXSCI] P206 T7
func xsciOpenAIReasoningReplayIssuer(account *Account) apicompat.OpenAIReasoningIssuer {
	if !xsciReplaysOpenAIReasoning(account) {
		return apicompat.OpenAIReasoningIssuerNone
	}
	if account.Type == AccountTypeAPIKey && xsciIsBedrockOpenAIBaseURL(account.GetOpenAIBaseURL()) {
		return apicompat.OpenAIReasoningIssuerBedrock
	}
	return apicompat.OpenAIReasoningIssuerOpenAI
}

// xsciIsBedrockOpenAIBaseURL reports a base URL on Amazon Bedrock's
// OpenAI-compatible endpoints: bedrock-runtime.<region>.amazonaws.com/openai/v1
// or bedrock-mantle.<region>.api.aws/v1 (FIPS variants included).
func xsciIsBedrockOpenAIBaseURL(baseURL string) bool {
	parsed, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	switch {
	case strings.HasPrefix(host, "bedrock-runtime") && (strings.HasSuffix(host, ".amazonaws.com") || strings.HasSuffix(host, ".amazonaws.com.cn")):
		return true
	case strings.HasPrefix(host, "bedrock-mantle") && strings.HasSuffix(host, ".api.aws"):
		return true
	}
	return false
}

type xsciReasoningStripRetriedKey struct{}

func xsciMarkReasoningStripRetried(ctx context.Context) context.Context {
	return context.WithValue(ctx, xsciReasoningStripRetriedKey{}, true)
}

func xsciReasoningStripRetried(ctx context.Context) bool {
	v, _ := ctx.Value(xsciReasoningStripRetriedKey{}).(bool)
	return v
}

// xsciOpenAIReasoningUndecryptable reports an upstream answer that it cannot
// decrypt replayed reasoning: another seat or account produced it, or it is
// no longer valid.
func xsciOpenAIReasoningUndecryptable(statusCode int, upstreamMsg string, respBody []byte) bool {
	return isOpenAIInvalidEncryptedContentError(statusCode, upstreamMsg, respBody) ||
		isGrokInvalidEncryptedContentResponse(statusCode, respBody) ||
		xsciIsBedrockInvalidEncryptedReasoning(statusCode, upstreamMsg, respBody)
}

// xsciIsBedrockInvalidEncryptedReasoning reports Bedrock's answer to a
// reasoning blob it cannot read (another issuer's, or altered): 400,
// {"error":{"message":"invalid encrypted reasoning","code":"validation_error"}}.
// [OXSCI] P206 T7
func xsciIsBedrockInvalidEncryptedReasoning(statusCode int, upstreamMsg string, respBody []byte) bool {
	if statusCode != http.StatusBadRequest {
		return false
	}
	for _, msg := range []string{extractUpstreamErrorMessage(respBody), upstreamMsg} {
		if strings.EqualFold(strings.TrimSpace(msg), "invalid encrypted reasoning") {
			return true
		}
	}
	return false
}

// xsciRetryOpenAIMessagesWithoutReasoning handles an upstream HTTP error on an
// OpenAI account that could not decrypt the reasoning replayed from earlier
// turns: it strips every thinking signature from the client body and sends the
// request once more on the same account. The account is not marked failed and
// the request does not fail over: the request, not the account, was at fault.
// retried is false when the error is something else, the request carried no
// encrypted reasoning, or this is already the retry; the caller then goes on
// as before.
func (s *OpenAIGatewayService) xsciRetryOpenAIMessagesWithoutReasoning(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	responsesBody []byte,
	promptCacheKey string,
	defaultMappedModel string,
	statusCode int,
	upstreamMsg string,
	respBody []byte,
) (result *OpenAIForwardResult, err error, retried bool) {
	if !xsciReplaysOpenAIReasoning(account) || xsciReasoningStripRetried(ctx) ||
		!xsciOpenAIReasoningUndecryptable(statusCode, upstreamMsg, respBody) ||
		!requestHasGrokEncryptedReasoning(responsesBody) {
		return nil, nil, false
	}
	stripped, ok := stripAnthropicThinkingSignatures(body)
	if !ok {
		return nil, nil, false
	}
	logger.L().Info("openai messages: upstream could not decrypt the replayed reasoning; retrying once on the same account without it",
		zap.Int64("account_id", account.ID),
		zap.String("upstream_error_preview", truncateOpenAIWSLogValue(upstreamMsg, 240)),
	)
	result, err = s.ForwardAsAnthropic(xsciMarkReasoningStripRetried(ctx), c, account, stripped, promptCacheKey, defaultMappedModel)
	return result, err, true
}

// xsciOpenAIMessagesStoresResponses is the store flag the translation sends
// (apicompat.AnthropicToResponsesWithOptions): false.
const xsciOpenAIMessagesStoresResponses = false

// xsciOpenAIMessagesContinuationEnabled reports whether a request may send
// previous_response_id with only the latest turn instead of the history (A2).
// Never on this path: the translation sends store:false, so over HTTP there is
// no stored answer to continue from, and the request has to carry the whole
// conversation, as on ChatGPT seats. Upstream sub2api tried continuation on
// API-key accounts and, whenever no id was bound (first turn after a restart
// or an hour idle, or after the upstream refused the id), cut the history to
// its last 12 messages, which could drop the task brief without an error. Both
// are off: every turn sends the full history. A history over the model's
// context window is the upstream's explicit 400 (contract §10, E-OAI-UP-4XX /
// E-OAI-STREAM-UPSTREAM-ERROR), never a silent cut.
func xsciOpenAIMessagesContinuationEnabled(account *Account, model string) bool {
	return xsciOpenAIMessagesStoresResponses && openAICompatContinuationEnabled(account, model)
}
