package service

// [OXSCI] P198 T4: OpenAI policy blocks on the Messages translation.
//
// OpenAI blocks some requests with a policy code — bio_policy ("This content
// was flagged for possible biological risk…"), cyber_policy, and the like —
// as an `error` / `response.failed` event in the stream (before or after
// output started) or as an HTTP error before the stream. That is the
// upstream's answer to this request: every account gives the same one, so it
// is no account failure. On the Anthropic surface (/v1/messages, an OpenAI
// group with the Messages translation on) it is answered the way Claude
// declines a request: HTTP 200, stop_reason "refusal", stop_details
// {"type":"refusal","category":<"bio" / "cyber" / …>,"explanation":<the
// upstream's text>}. No failover, no account cooldown, no account health
// failure. A client that knows Claude's refusals (the Claude CLI, oma-core's
// stop_reason criterion, docs/xsci-client-error-contract.md §2b) needs nothing
// new.
//
// cyber_policy keeps upstream sub2api's governance as before (risk-control
// log, tokens=0 usage row, optional session block): only the bytes the client
// sees change. Other policy codes are marked as a request-scoped in-band error
// for the ops error log (the Gemini content-policy precedent), so a decline is
// still found there.
//
// Off the surface (other paths, upstream's own tests) nothing here runs.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// openAIPolicyBlock is an OpenAI policy block: the upstream's code (lower
// case), its message, and the Claude refusal category the code names.
type openAIPolicyBlock struct {
	Code     string
	Message  string
	Category string
}

const xsciOpenAIPolicyRefusedKey = "xsci_openai_policy_refused"

// openAIPolicyCodePattern matches OpenAI's policy-block codes: bio_policy,
// cyber_policy and any other <topic>_policy.
var openAIPolicyCodePattern = regexp.MustCompile(`^([a-z0-9]+(?:_[a-z0-9]+)*)_policy$`)

// openAIFlaggedRiskMessage is the wording of OpenAI's policy classifiers
// ("This content was flagged for possible biological risk…"), for a block
// whose code did not survive a relay.
var openAIFlaggedRiskMessage = regexp.MustCompile(`(?i)\bflagged\s+for\s+possible\s+[a-z\- ]*\brisk\b`)

// detectOpenAIPolicyBlock reports whether an upstream error payload (an
// `error` / `response.failed` event, or an HTTP error body) is a policy
// block. The code is read wherever OpenAI puts it: response.error.code,
// error.code, or the top-level code of a bare `error` event.
func detectOpenAIPolicyBlock(payload []byte) (openAIPolicyBlock, bool) {
	if len(payload) == 0 || !gjson.ValidBytes(payload) {
		return openAIPolicyBlock{}, false
	}
	code := ""
	for _, path := range []string{"response.error.code", "error.code", "code"} {
		if v := gjson.GetBytes(payload, path); v.Type == gjson.String && strings.TrimSpace(v.String()) != "" {
			code = strings.ToLower(strings.TrimSpace(v.String()))
			break
		}
	}
	message := ""
	for _, path := range []string{"response.error.message", "error.message", "message"} {
		if v := gjson.GetBytes(payload, path); v.Type == gjson.String && strings.TrimSpace(v.String()) != "" {
			message = sanitizeUpstreamErrorMessage(strings.TrimSpace(v.String()))
			break
		}
	}
	blk := openAIPolicyBlock{Code: code, Message: message}
	lowerMsg := strings.ToLower(message)
	switch {
	case openAIPolicyCodePattern.MatchString(code):
		blk.Category = openAIPolicyCodePattern.FindStringSubmatch(code)[1]
		return blk, true
	case code == "content_policy_violation":
		return blk, true
	case code == "invalid_prompt" && (strings.Contains(lowerMsg, "safety") ||
		strings.Contains(lowerMsg, "usage policy") || strings.Contains(lowerMsg, "flagged")):
		// "Invalid prompt: we've limited access to this content for safety
		// reasons…" — OpenAI's decline for reasoning models.
		return blk, true
	case openAIFlaggedRiskMessage.MatchString(message):
		return blk, true
	}
	return openAIPolicyBlock{}, false
}

// xsciOpenAIPolicyBlockOnSurface is detectOpenAIPolicyBlock for a request the
// contract layer shapes (the Anthropic surface); off the surface it never
// reports a block.
func xsciOpenAIPolicyBlockOnSurface(c *gin.Context, payload []byte) (openAIPolicyBlock, bool) {
	if !XSciAnthropicSurface(c) {
		return openAIPolicyBlock{}, false
	}
	return detectOpenAIPolicyBlock(payload)
}

// XSciOpenAIPolicyRefused reports whether this request was answered as a
// refusal for an OpenAI policy block. The handler then reports no account
// failure for it.
func XSciOpenAIPolicyRefused(c *gin.Context) bool {
	return c != nil && c.GetBool(xsciOpenAIPolicyRefusedKey)
}

// xsciMarkOpenAIPolicyRefusal records a policy block answered as a refusal:
// cyber_policy through upstream's cyber governance (as before), any other
// code as a request-scoped in-band error for the ops log. upstreamStatus is
// the HTTP status the block came with (200 inside a stream).
func xsciMarkOpenAIPolicyRefusal(c *gin.Context, blk openAIPolicyBlock, payload []byte, upstreamStatus int, stream bool, usage OpenAIUsage) {
	if c == nil {
		return
	}
	c.Set(xsciOpenAIPolicyRefusedKey, true)
	if blk.Code == "cyber_policy" {
		MarkOpsCyberPolicy(c, CyberPolicyMark{
			Code:           blk.Code,
			Message:        blk.Message,
			Body:           truncateString(string(payload), 4096),
			UpstreamStatus: upstreamStatus,
			UpstreamInTok:  usage.InputTokens,
			UpstreamOutTok: usage.OutputTokens,
		})
		return
	}
	code := blk.Code
	if code == "" {
		code = "policy_refusal"
	}
	MarkOpsStreamErrorValue(c, OpsStreamError{
		ErrType:        "invalid_request_error",
		Code:           code,
		Message:        blk.Message,
		IntendedStatus: http.StatusBadRequest,
		RequestScoped:  true,
		NonStream:      !stream,
	})
}

// xsciOpenAIPolicyRefusalReturn is what Forward returns once a refusal was
// written: the upstream's usage as a normal result, or — for cyber_policy —
// upstream's cyber sentinel, so the handler keeps writing its tokens=0 row.
func xsciOpenAIPolicyRefusalReturn(c *gin.Context, result *OpenAIForwardResult) (*OpenAIForwardResult, error) {
	if GetOpsCyberPolicy(c) != nil {
		return nil, errOpenAICyberPolicyForwarded
	}
	return result, nil
}

// writeAnthropicRefusalSSE writes translated refusal events as SSE.
func writeAnthropicRefusalSSE(c *gin.Context, events []apicompat.AnthropicStreamEvent) error {
	for _, evt := range events {
		sse, err := apicompat.ResponsesAnthropicEventToSSE(evt)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprint(c.Writer, sse); err != nil {
			return err
		}
	}
	c.Writer.Flush()
	return nil
}

// xsciAnswerOpenAIPolicyRefusalHTTP answers an upstream HTTP error (before
// any stream) that is a policy block, as a refusal. answered is false when it
// is not one, or the request is off the surface; the caller then goes on as
// before.
func (s *OpenAIGatewayService) xsciAnswerOpenAIPolicyRefusalHTTP(
	c *gin.Context,
	resp *http.Response,
	respBody []byte,
	clientStream bool,
	originalModel, billingModel, upstreamModel string,
	startTime time.Time,
) (result *OpenAIForwardResult, err error, answered bool) {
	blk, ok := xsciOpenAIPolicyBlockOnSurface(c, respBody)
	if !ok {
		return nil, nil, false
	}
	xsciMarkOpenAIPolicyRefusal(c, blk, respBody, resp.StatusCode, clientStream, OpenAIUsage{})
	setOpsUpstreamError(c, resp.StatusCode, blk.Message, "")
	model := compositeClientModel(c.Request.Context(), originalModel)
	if clientStream {
		if !c.Writer.Written() {
			s.newStreamHeaderWriter(c, resp.Header)()
		}
		state := apicompat.NewResponsesEventToAnthropicState()
		state.Model = model
		_ = writeAnthropicRefusalSSE(c, apicompat.ResponsesAnthropicRefusalEvents(state, blk.Category, blk.Message, nil))
	} else {
		if s.responseHeaderFilter != nil {
			responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
		}
		c.JSON(http.StatusOK, apicompat.AnthropicRefusalResponse(nil, model, blk.Category, blk.Message))
	}
	MarkResponseCommitted(c)
	result, err = xsciOpenAIPolicyRefusalReturn(c, &OpenAIForwardResult{
		RequestID:       resp.Header.Get("x-request-id"),
		UpstreamHeaders: resp.Header,
		Model:           originalModel,
		BillingModel:    billingModel,
		UpstreamModel:   upstreamModel,
		Stream:          clientStream,
		Duration:        time.Since(startTime),
	})
	return result, err, true
}

// xsciWriteBufferedOpenAIPolicyRefusal answers a stream:false request whose
// upstream stream ended on a policy block: what the upstream produced before
// it (rebuilt from the deltas), as a refusal.
func (s *OpenAIGatewayService) xsciWriteBufferedOpenAIPolicyRefusal(
	c *gin.Context,
	resp *http.Response,
	finalResponse *apicompat.ResponsesResponse,
	acc *apicompat.BufferedResponseAccumulator,
	usage OpenAIUsage,
	blk openAIPolicyBlock,
	payload []byte,
	originalModel string,
) {
	xsciMarkOpenAIPolicyRefusal(c, blk, payload, http.StatusOK, false, usage)
	if acc != nil {
		acc.SupplementResponseOutput(finalResponse)
	}
	out := apicompat.AnthropicRefusalResponse(finalResponse, compositeClientModel(c.Request.Context(), originalModel), blk.Category, blk.Message)
	if s.responseHeaderFilter != nil {
		responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	}
	c.Header("Content-Type", "application/json; charset=utf-8")
	c.JSON(http.StatusOK, out)
	MarkResponseCommitted(c)
}

// openAIPolicyRefusalUsage is the upstream's usage on the event that carried
// the block, for the refusal's message_delta.
func openAIPolicyRefusalUsage(payload []byte) *apicompat.ResponsesUsage {
	for _, path := range []string{"response.usage", "usage"} {
		raw := gjson.GetBytes(payload, path)
		if !raw.IsObject() {
			continue
		}
		var usage apicompat.ResponsesUsage
		if err := json.Unmarshal([]byte(raw.Raw), &usage); err == nil {
			return &usage
		}
	}
	return nil
}
