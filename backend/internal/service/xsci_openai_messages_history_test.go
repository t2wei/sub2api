package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// [OXSCI] P198 T9: what the Messages translation sends of the history to an
// OpenAI account (A1: GPT's reasoning across turns; A2: the full history on
// API keys).

const xsciTestOpenAISignature = "gAAAAB-xsci-test-reasoning"

func xsciTestAPIKeyAccount() *Account {
	return &Account{
		ID:          901,
		Name:        "openai-apikey",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeAPIKey,
		Concurrency: 1,
		Credentials: map[string]any{
			"api_key":  "sk-test",
			"base_url": "https://api.openai.com/v1",
		},
	}
}

func xsciTestSeatAccount() *Account {
	return &Account{
		ID:          902,
		Name:        "openai-seat",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Concurrency: 1,
		Credentials: map[string]any{
			"access_token":       "oauth-token",
			"chatgpt_account_id": "chatgpt-acc",
		},
	}
}

func xsciTestGatewayService(upstream *httpUpstreamRecorder) *OpenAIGatewayService {
	return &OpenAIGatewayService{
		httpUpstream: upstream,
		cfg:          &config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{Enabled: false}}},
	}
}

func xsciTestForwardAsAnthropic(t *testing.T, svc *OpenAIGatewayService, account *Account, body []byte, mappedModel string) (*OpenAIForwardResult, *httptest.ResponseRecorder, error) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	result, err := svc.ForwardAsAnthropic(context.Background(), c, account, body, "xsci-session", mappedModel)
	return result, rec, err
}

// xsciTestToolLoopBody is a Claude Code tool loop: the model reasoned (GPT's
// encrypted reasoning as the thinking signature), called a tool, and the
// client sends the result back.
func xsciTestToolLoopBody(signature string) []byte {
	return []byte(`{"model":"claude-sonnet-4-5","max_tokens":64,"stream":false,` +
		`"tools":[{"name":"Read","description":"read a file","input_schema":{"type":"object","properties":{"file_path":{"type":"string"}}}}],` +
		`"messages":[` +
		`{"role":"user","content":"read a.go"},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"I should read the file.","signature":"` + signature + `"},{"type":"tool_use","id":"call_1","name":"Read","input":{"file_path":"a.go"}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"package a"}]}` +
		`]}`)
}

func xsciTestInvalidEncryptedContentResponse() *http.Response {
	return &http.Response{
		StatusCode: http.StatusBadRequest,
		Header:     http.Header{"Content-Type": []string{"application/json"}, "x-request-id": []string{"rid_invalid_enc"}},
		Body: io.NopCloser(strings.NewReader(`{"error":{"message":"The encrypted content for item rs_1 could not be verified.",` +
			`"type":"invalid_request_error","param":null,"code":"invalid_encrypted_content"}}`)),
	}
}

func xsciTestReasoningItems(body []byte) []gjson.Result {
	var out []gjson.Result
	for _, item := range gjson.GetBytes(body, "input").Array() {
		if item.Get("type").String() == "reasoning" {
			out = append(out, item)
		}
	}
	return out
}

func TestXSciReplaysOpenAIReasoningOnlyToOpenAIAccounts(t *testing.T) {
	t.Parallel()
	require.True(t, xsciReplaysOpenAIReasoning(xsciTestAPIKeyAccount()))
	require.True(t, xsciReplaysOpenAIReasoning(xsciTestSeatAccount()))
	require.True(t, xsciReplaysOpenAIReasoning(&Account{Platform: PlatformOpenAI, Type: AccountTypeSetupToken}))
	require.False(t, xsciReplaysOpenAIReasoning(&Account{Platform: PlatformGrok, Type: AccountTypeOAuth}))
	require.False(t, xsciReplaysOpenAIReasoning(&Account{Platform: PlatformGrok, Type: AccountTypeAPIKey}))
	require.False(t, xsciReplaysOpenAIReasoning(&Account{Platform: PlatformAnthropic, Type: AccountTypeAPIKey}))
	require.False(t, xsciReplaysOpenAIReasoning(nil))
}

func TestXSciMessagesReplaysGPTReasoningToOpenAIAccounts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		account *Account
		model   string
	}{
		{"api key", xsciTestAPIKeyAccount(), "gpt-6.2-sol"},
		{"chatgpt seat", xsciTestSeatAccount(), "gpt-5.4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			upstream := &httpUpstreamRecorder{resp: openAICompatSSECompletedResponse("resp_1", tc.model)}
			result, _, err := xsciTestForwardAsAnthropic(t, xsciTestGatewayService(upstream), tc.account, xsciTestToolLoopBody(xsciTestOpenAISignature), tc.model)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Len(t, upstream.bodies, 1)

			sent := upstream.bodies[0]
			reasoning := xsciTestReasoningItems(sent)
			require.Len(t, reasoning, 1)
			require.Equal(t, xsciTestOpenAISignature, reasoning[0].Get("encrypted_content").String())
			require.True(t, reasoning[0].Get("summary").IsArray(), "OpenAI requires summary on a reasoning item")
			require.False(t, reasoning[0].Get("id").Exists(), "store is false: no item id")
			require.Contains(t, gjson.GetBytes(sent, "include").String(), "reasoning.encrypted_content")
			require.False(t, gjson.GetBytes(sent, "store").Bool())

			// The reasoning sits right before the tool call it led to.
			input := gjson.GetBytes(sent, "input").Array()
			for i, item := range input {
				if item.Get("type").String() == "reasoning" {
					require.Less(t, i+1, len(input))
					require.Equal(t, "function_call", input[i+1].Get("type").String())
					require.Equal(t, "call_1", input[i+1].Get("call_id").String())
				}
			}
		})
	}
}

func TestXSciMessagesSkipsClaudeSignatureOnOpenAIAccounts(t *testing.T) {
	t.Parallel()
	// [OXSCI] P206 T7: a signature that is not GPT reasoning cannot be read by
	// an OpenAI account, and sent without a summary it is a malformed item
	// (Bedrock: 400 "Invalid 'input'"). It is skipped.
	upstream := &httpUpstreamRecorder{resp: openAICompatSSECompletedResponse("resp_1", "gpt-6.2-sol")}
	_, _, err := xsciTestForwardAsAnthropic(t, xsciTestGatewayService(upstream), xsciTestAPIKeyAccount(), xsciTestToolLoopBody("EqQBCkgIBhABGAIiQClaude-signature"), "gpt-6.2-sol")
	require.NoError(t, err)
	require.Empty(t, xsciTestReasoningItems(upstream.bodies[0]))
	require.Equal(t, "package a", gjson.GetBytes(upstream.bodies[0], "input.#(type==\"function_call_output\").output").String())
}

// [OXSCI] P206 T7: GPT on Amazon Bedrock (account #41 aws-openai). Bedrock
// writes its own reasoning blobs (rsn_ + an AWS-signed token, not OpenAI's
// gAAAA) and cannot read OpenAI's; OpenAI cannot read Bedrock's.

const xsciTestBedrockSignature = "rsn_eyJhbGciOiJFUzI1NiIsInR5cCI6ImFyY2granciLCJpc3MiOiJhd3MifQ.xsci-test.sig"

func xsciTestBedrockAccount() *Account {
	return &Account{
		ID:          941,
		Name:        "aws-openai",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeAPIKey,
		Concurrency: 1,
		Credentials: map[string]any{
			"api_key":  "bedrock-test-key",
			"base_url": "https://bedrock-runtime.ap-southeast-1.amazonaws.com/openai/v1",
		},
	}
}

// xsciTestMixedReasoningBody is a tool loop whose history holds reasoning from
// both issuers: a turn served by a ChatGPT seat, then one served by Bedrock.
func xsciTestMixedReasoningBody() []byte {
	return []byte(`{"model":"claude-sonnet-4-5","max_tokens":64,"stream":false,` +
		`"tools":[{"name":"Read","description":"read a file","input_schema":{"type":"object","properties":{"file_path":{"type":"string"}}}}],` +
		`"messages":[` +
		`{"role":"user","content":"read a.go and b.go"},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"a first","signature":"` + xsciTestOpenAISignature + `"},{"type":"tool_use","id":"call_1","name":"Read","input":{"file_path":"a.go"}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"package a"}]},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"now b","signature":"` + xsciTestBedrockSignature + `"},{"type":"text","text":"Reading b."},{"type":"tool_use","id":"call_2","name":"Read","input":{"file_path":"b.go"}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_2","content":"package b"}]}` +
		`]}`)
}

func TestXSciOpenAIReasoningReplayIssuer(t *testing.T) {
	t.Parallel()
	require.Equal(t, apicompat.OpenAIReasoningIssuerOpenAI, xsciOpenAIReasoningReplayIssuer(xsciTestAPIKeyAccount()))
	require.Equal(t, apicompat.OpenAIReasoningIssuerOpenAI, xsciOpenAIReasoningReplayIssuer(xsciTestSeatAccount()))
	require.Equal(t, apicompat.OpenAIReasoningIssuerBedrock, xsciOpenAIReasoningReplayIssuer(xsciTestBedrockAccount()))
	mantle := xsciTestBedrockAccount()
	mantle.Credentials["base_url"] = "https://bedrock-mantle.us-east-1.api.aws/v1"
	require.Equal(t, apicompat.OpenAIReasoningIssuerBedrock, xsciOpenAIReasoningReplayIssuer(mantle))
	relay := xsciTestBedrockAccount()
	relay.Credentials["base_url"] = "https://openrouter.ai/api/v1"
	require.Equal(t, apicompat.OpenAIReasoningIssuerOpenAI, xsciOpenAIReasoningReplayIssuer(relay))
	require.Equal(t, apicompat.OpenAIReasoningIssuerNone, xsciOpenAIReasoningReplayIssuer(&Account{Platform: PlatformGrok, Type: AccountTypeAPIKey}))
	require.Equal(t, apicompat.OpenAIReasoningIssuerNone, xsciOpenAIReasoningReplayIssuer(nil))
}

func TestXSciMessagesReplaysEachAccountItsIssuersReasoning(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		account *Account
		want    string
		before  string
	}{
		{"bedrock api key", xsciTestBedrockAccount(), xsciTestBedrockSignature, "call_2"},
		{"openai api key", xsciTestAPIKeyAccount(), xsciTestOpenAISignature, "call_1"},
		{"chatgpt seat", xsciTestSeatAccount(), xsciTestOpenAISignature, "call_1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			upstream := &httpUpstreamRecorder{resp: openAICompatSSECompletedResponse("resp_1", "gpt-6.2-sol")}
			result, _, err := xsciTestForwardAsAnthropic(t, xsciTestGatewayService(upstream), tc.account, xsciTestMixedReasoningBody(), "gpt-6.2-sol")
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Len(t, upstream.bodies, 1)

			sent := upstream.bodies[0]
			reasoning := xsciTestReasoningItems(sent)
			require.Len(t, reasoning, 1, "only the reasoning this account's issuer wrote")
			require.Equal(t, tc.want, reasoning[0].Get("encrypted_content").String())
			require.True(t, reasoning[0].Get("summary").IsArray())
			require.False(t, reasoning[0].Get("id").Exists())
			require.Len(t, gjson.GetBytes(sent, `input.#(type=="function_call")#`).Array(), 2)
			require.Len(t, gjson.GetBytes(sent, `input.#(type=="function_call_output")#`).Array(), 2)

			// The kept reasoning still leads the turn it belongs to.
			input := gjson.GetBytes(sent, "input").Array()
			for i, item := range input {
				if item.Get("type").String() != "reasoning" {
					continue
				}
				for _, next := range input[i+1:] {
					if next.Get("type").String() == "function_call" {
						require.Equal(t, tc.before, next.Get("call_id").String())
						break
					}
				}
			}
		})
	}
}

func xsciTestBedrockInvalidEncryptedReasoningResponse() *http.Response {
	return &http.Response{
		StatusCode: http.StatusBadRequest,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{"error":{"message":"invalid encrypted reasoning",` +
			`"type":"invalid_request_error","param":null,"code":"validation_error"}}`)),
	}
}

func TestXSciMessagesBedrockUndecryptableReasoningRetriesOnceWithoutIt(t *testing.T) {
	t.Parallel()
	upstream := &httpUpstreamRecorder{responses: []*http.Response{
		xsciTestBedrockInvalidEncryptedReasoningResponse(),
		openAICompatSSECompletedResponse("resp_retry", "gpt-6.2-sol"),
	}}
	result, rec, err := xsciTestForwardAsAnthropic(t, xsciTestGatewayService(upstream), xsciTestBedrockAccount(), xsciTestToolLoopBody(xsciTestBedrockSignature), "gpt-6.2-sol")
	require.NoError(t, err, "not an account failure and no failover")
	require.NotNil(t, result)
	require.Equal(t, "resp_retry", result.ResponseID)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, upstream.requests, 2, "one retry, on the same account")
	require.Len(t, xsciTestReasoningItems(upstream.bodies[0]), 1)
	require.Empty(t, xsciTestReasoningItems(upstream.bodies[1]), "the retry carries no reasoning")
}

func TestXSciIsBedrockInvalidEncryptedReasoning(t *testing.T) {
	t.Parallel()
	body := []byte(`{"error":{"message":"invalid encrypted reasoning","type":"invalid_request_error","param":null,"code":"validation_error"}}`)
	require.True(t, xsciIsBedrockInvalidEncryptedReasoning(http.StatusBadRequest, "", body))
	require.True(t, xsciIsBedrockInvalidEncryptedReasoning(http.StatusBadRequest, "invalid encrypted reasoning", nil))
	require.False(t, xsciIsBedrockInvalidEncryptedReasoning(http.StatusInternalServerError, "", body))
	other := []byte(`{"error":{"message":"invalid request body: Invalid 'input': value did not match any expected variant","code":"validation_error"}}`)
	require.False(t, xsciIsBedrockInvalidEncryptedReasoning(http.StatusBadRequest, "", other))
}

func TestXSciMessagesUndecryptableReasoningRetriesOnceWithoutIt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		account *Account
		model   string
	}{
		{"api key", xsciTestAPIKeyAccount(), "gpt-6.2-sol"},
		{"chatgpt seat", xsciTestSeatAccount(), "gpt-5.4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			upstream := &httpUpstreamRecorder{responses: []*http.Response{
				xsciTestInvalidEncryptedContentResponse(),
				openAICompatSSECompletedResponse("resp_retry", tc.model),
			}}
			result, rec, err := xsciTestForwardAsAnthropic(t, xsciTestGatewayService(upstream), tc.account, xsciTestToolLoopBody(xsciTestOpenAISignature), tc.model)
			require.NoError(t, err, "not an account failure and no failover")
			require.NotNil(t, result)
			require.Equal(t, "resp_retry", result.ResponseID)
			require.Equal(t, http.StatusOK, rec.Code)

			require.Len(t, upstream.requests, 2, "one retry, on the same account")
			require.Len(t, xsciTestReasoningItems(upstream.bodies[0]), 1)
			require.Empty(t, xsciTestReasoningItems(upstream.bodies[1]), "the retry carries no reasoning")
			// The rest of the conversation is unchanged.
			require.Equal(t, gjson.GetBytes(upstream.bodies[0], "input.#(type==\"function_call\").call_id").String(),
				gjson.GetBytes(upstream.bodies[1], "input.#(type==\"function_call\").call_id").String())
			require.Equal(t, "package a", gjson.GetBytes(upstream.bodies[1], "input.#(type==\"function_call_output\").output").String())
		})
	}
}

func TestXSciMessagesUndecryptableReasoningIsRetriedOnlyOnce(t *testing.T) {
	t.Parallel()
	upstream := &httpUpstreamRecorder{responses: []*http.Response{
		xsciTestInvalidEncryptedContentResponse(),
		xsciTestInvalidEncryptedContentResponse(),
		openAICompatSSECompletedResponse("resp_never", "gpt-6.2-sol"),
	}}
	_, rec, err := xsciTestForwardAsAnthropic(t, xsciTestGatewayService(upstream), xsciTestAPIKeyAccount(), xsciTestToolLoopBody(xsciTestOpenAISignature), "gpt-6.2-sol")
	require.Error(t, err)
	var failoverErr *UpstreamFailoverError
	require.False(t, errors.As(err, &failoverErr), "a request-scoped 400 does not fail over")
	require.Len(t, upstream.requests, 2)
	require.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestXSciMessagesInvalidEncryptedContentWithoutReplayedReasoningIsNotRetried(t *testing.T) {
	t.Parallel()
	upstream := &httpUpstreamRecorder{responses: []*http.Response{
		xsciTestInvalidEncryptedContentResponse(),
		openAICompatSSECompletedResponse("resp_never", "gpt-6.2-sol"),
	}}
	body := []byte(`{"model":"claude-sonnet-4-5","max_tokens":64,"stream":false,"messages":[{"role":"user","content":"hello"}]}`)
	_, _, err := xsciTestForwardAsAnthropic(t, xsciTestGatewayService(upstream), xsciTestAPIKeyAccount(), body, "gpt-6.2-sol")
	require.Error(t, err)
	require.Len(t, upstream.requests, 1)
}

func TestXSciMessagesOtherBadRequestIsNotRetried(t *testing.T) {
	t.Parallel()
	upstream := &httpUpstreamRecorder{responses: []*http.Response{
		{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"Invalid value for 'tool_choice'.","type":"invalid_request_error","code":"invalid_value"}}`)),
		},
		openAICompatSSECompletedResponse("resp_never", "gpt-6.2-sol"),
	}}
	_, _, err := xsciTestForwardAsAnthropic(t, xsciTestGatewayService(upstream), xsciTestAPIKeyAccount(), xsciTestToolLoopBody(xsciTestOpenAISignature), "gpt-6.2-sol")
	require.Error(t, err)
	require.Len(t, upstream.requests, 1)
}

// xsciTestLongHistoryBody is a conversation of n messages whose first user
// message is the task brief.
func xsciTestLongHistoryBody(n int) []byte {
	messages := []string{`{"role":"user","content":"TASK BRIEF: review the manuscript"}`}
	for i := 1; i < n; i++ {
		if i%2 == 1 {
			messages = append(messages, fmt.Sprintf(`{"role":"assistant","content":[{"type":"tool_use","id":"call_%02d","name":"Read","input":{"file_path":"part-%02d.md"}}]}`, i, i))
		} else {
			messages = append(messages, fmt.Sprintf(`{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_%02d","content":"part %02d"}]}`, i-1, i-1))
		}
	}
	return []byte(`{"model":"claude-sonnet-4-5","max_tokens":64,"stream":false,` +
		`"metadata":{"user_id":"{\"device_id\":\"dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd\",\"account_uuid\":\"\",\"session_id\":\"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb\"}"},` +
		`"tools":[{"name":"Read","input_schema":{"type":"object","properties":{"file_path":{"type":"string"}}}}],` +
		`"messages":[` + strings.Join(messages, ",") + `]}`)
}

func xsciTestRequireFullHistory(t *testing.T, sent []byte, messages int) {
	t.Helper()
	require.False(t, gjson.GetBytes(sent, "previous_response_id").Exists())
	require.Contains(t, string(sent), "TASK BRIEF: review the manuscript")
	// 1 user message + (messages-1)/2 tool calls + (messages-1)/2 results.
	calls := gjson.GetBytes(sent, `input.#(type=="function_call")#`).Array()
	outputs := gjson.GetBytes(sent, `input.#(type=="function_call_output")#`).Array()
	require.Len(t, calls, messages/2)
	require.Len(t, outputs, (messages-1)/2)
	require.Equal(t, "call_01", calls[0].Get("call_id").String())
}

func TestXSciMessagesAPIKeySendsFullHistory(t *testing.T) {
	t.Parallel()
	const messages = 41 // well past the old 12-message tail
	for _, model := range []string{"gpt-6.2-sol", "gpt-5.3-codex", "gpt-6-luna"} {
		t.Run(model, func(t *testing.T) {
			t.Parallel()
			upstream := &httpUpstreamRecorder{responses: []*http.Response{
				openAICompatSSECompletedResponse("resp_1", model),
				openAICompatSSECompletedResponse("resp_2", model),
			}}
			svc := xsciTestGatewayService(upstream)
			account := xsciTestAPIKeyAccount()
			body := xsciTestLongHistoryBody(messages)

			// First turn after a restart: nothing bound for the session.
			result, _, err := xsciTestForwardAsAnthropic(t, svc, account, body, model)
			require.NoError(t, err)
			require.Equal(t, "resp_1", result.ResponseID)
			xsciTestRequireFullHistory(t, upstream.bodies[0], messages)

			// A later turn, even with a response id bound for the session.
			svc.bindOpenAICompatSessionResponseID(context.Background(), nil, account, "xsci-session", "resp_1")
			result, _, err = xsciTestForwardAsAnthropic(t, svc, account, body, model)
			require.NoError(t, err)
			require.Equal(t, "resp_2", result.ResponseID)
			require.Len(t, upstream.requests, 2, "no previous_response_id round trip")
			xsciTestRequireFullHistory(t, upstream.bodies[1], messages)
		})
	}
}

func TestXSciMessagesContinuationIsOff(t *testing.T) {
	t.Parallel()
	for _, model := range []string{"gpt-6.2-astra", "gpt-6.2-sol", "gpt-6-luna", "gpt-5.5", "gpt-5.3-codex"} {
		require.False(t, xsciOpenAIMessagesContinuationEnabled(xsciTestAPIKeyAccount(), model), model)
		require.False(t, xsciOpenAIMessagesContinuationEnabled(xsciTestSeatAccount(), model), model)
	}
}
