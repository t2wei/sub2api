package service

// [OXSCI] P198 T4: OpenAI policy blocks on the Messages translation are
// answered as Claude refusals: no failover, no account side effects.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// The wording OpenAI's biological-risk classifier blocked Dell's request
// with on 11-27 (P193 T17), and the shapes the block can come in.
const (
	xsciBioMessage = "This content was flagged for possible biological risk. If you believe this is an error, please try again or contact us."

	xsciBioBareErrorTopLevel = `{"type":"error","code":"bio_policy","message":"` + xsciBioMessage + `","param":null,"sequence_number":2}`
	xsciBioBareErrorNested   = `{"type":"error","error":{"type":"invalid_request_error","code":"bio_policy","message":"` + xsciBioMessage + `","param":null},"sequence_number":2}`
	xsciBioResponseFailed    = `{"type":"response.failed","response":{"id":"resp_bio","object":"response","model":"gpt-5.5","status":"failed","output":[],"error":{"code":"bio_policy","message":"` + xsciBioMessage + `"},"usage":{"input_tokens":40,"output_tokens":7,"total_tokens":47}}}`
	xsciBioHTTPBody          = `{"error":{"type":"invalid_request_error","code":"bio_policy","message":"` + xsciBioMessage + `","param":null}}`
	xsciCreated              = `{"type":"response.created","response":{"id":"resp_bio","object":"response","model":"gpt-5.5","status":"in_progress","output":[]}}`
	xsciTextDelta            = `{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"Step one is"}`
)

func TestDetectOpenAIPolicyBlock(t *testing.T) {
	cases := []struct {
		name     string
		payload  string
		hit      bool
		code     string
		category string
	}{
		{"bare error, top-level code", xsciBioBareErrorTopLevel, true, "bio_policy", "bio"},
		{"bare error, nested code", xsciBioBareErrorNested, true, "bio_policy", "bio"},
		{"response.failed", xsciBioResponseFailed, true, "bio_policy", "bio"},
		{"HTTP error body", xsciBioHTTPBody, true, "bio_policy", "bio"},
		{"cyber_policy", `{"type":"response.failed","response":{"status":"failed","error":{"code":"cyber_policy","message":"flagged for cyber policy"}}}`, true, "cyber_policy", "cyber"},
		{"other *_policy", `{"type":"error","code":"Violence_Policy","message":"blocked"}`, true, "violence_policy", "violence"},
		{"content_policy_violation", `{"error":{"code":"content_policy_violation","message":"Your request was rejected"}}`, true, "content_policy_violation", ""},
		{"invalid_prompt for safety", `{"error":{"code":"invalid_prompt","message":"Invalid prompt: we've limited access to this content for safety reasons."}}`, true, "invalid_prompt", ""},
		{"no code, classifier wording", `{"type":"error","message":"` + xsciBioMessage + `"}`, true, "", ""},
		{"invalid_prompt, malformed", `{"error":{"code":"invalid_prompt","message":"Invalid prompt: missing input"}}`, false, "", ""},
		{"server_error", `{"type":"response.failed","response":{"status":"failed","error":{"code":"server_error","message":"An error occurred. Please try again."}}}`, false, "", ""},
		{"rate limit", `{"type":"error","code":"rate_limit_exceeded","message":"Rate limit reached"}`, false, "", ""},
		{"context window", `{"type":"error","code":"context_length_exceeded","message":"Your input exceeds the context window of this model."}`, false, "", ""},
		{"not JSON", `data: nope`, false, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			blk, ok := detectOpenAIPolicyBlock([]byte(tc.payload))
			require.Equal(t, tc.hit, ok)
			if !tc.hit {
				return
			}
			require.Equal(t, tc.code, blk.Code)
			require.Equal(t, tc.category, blk.Category)
			require.NotEmpty(t, blk.Message)
		})
	}
}

func TestOpenAIStreamFailoverClassifiersKeepPolicyBlocks(t *testing.T) {
	for _, payload := range []string{xsciBioBareErrorTopLevel, xsciBioBareErrorNested, xsciBioResponseFailed} {
		message := extractOpenAISSEErrorMessage([]byte(payload))
		require.False(t, openAIStreamErrorEventShouldFailover([]byte(payload), message), payload)
		require.False(t, openAIStreamFailedEventShouldFailover([]byte(payload), message), payload)
	}
	// The buffered reader turns a bare error event into a failed response;
	// the nested code must survive that, or the block fails over (P193 T17).
	var event apicompat.ResponsesStreamEvent
	require.NoError(t, json.Unmarshal([]byte(xsciBioBareErrorNested), &event))
	resp := openAICompatTerminalResponse(&event, []byte(xsciBioBareErrorNested))
	require.Equal(t, "bio_policy", resp.Error.Code)
}

func xsciSSE(events ...string) string {
	var b strings.Builder
	for _, e := range events {
		_, _ = b.WriteString("data: ")
		_, _ = b.WriteString(e)
		_, _ = b.WriteString("\n\n")
	}
	return b.String()
}

func xsciUpstream(status int, body string) *httpUpstreamRecorder {
	ct := "text/event-stream"
	if status >= 400 {
		ct = "application/json"
	}
	return &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{ct}, "x-request-id": []string{"rid_bio"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}}
}

// xsciForwardMessages runs ForwardAsAnthropic for one /v1/messages request on
// the Anthropic surface (the contract layer's mark, as the route sets it).
func xsciForwardMessages(t *testing.T, upstream *httpUpstreamRecorder, stream bool, onSurface bool) (*httptest.ResponseRecorder, *gin.Context, *OpenAIForwardResult, error) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	body := []byte(`{"model":"gpt-5.5","max_tokens":1024,"messages":[{"role":"user","content":"hi"}],"stream":` + map[bool]string{true: "true", false: "false"}[stream] + `}`)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	if onSurface {
		MarkXSciAnthropicSurface(c)
	}
	svc := &OpenAIGatewayService{httpUpstream: upstream}
	result, err := svc.ForwardAsAnthropic(context.Background(), c, compatCyberOAuthAccount(), body, "", "gpt-5.5")
	return rec, c, result, err
}

// requireStreamRefusal checks a streamed answer ends as a Claude refusal and
// carries no error event.
func requireStreamRefusal(t *testing.T, body, category, explanation string) {
	t.Helper()
	require.NotContains(t, body, "event: error", body)
	require.Equal(t, 1, strings.Count(body, "event: message_start"), body)
	require.True(t, strings.HasSuffix(strings.TrimRight(body, "\n"), "event: message_stop\ndata: {\"type\":\"message_stop\"}"), body)
	var delta string
	for _, block := range strings.Split(body, "\n\n") {
		if strings.HasPrefix(block, "event: message_delta\n") {
			delta = strings.TrimPrefix(block, "event: message_delta\ndata: ")
		}
	}
	require.NotEmpty(t, delta, body)
	require.Equal(t, "refusal", gjson.Get(delta, "delta.stop_reason").String(), delta)
	require.Equal(t, "refusal", gjson.Get(delta, "delta.stop_details.type").String(), delta)
	if category == "" {
		require.Equal(t, gjson.Null, gjson.Get(delta, "delta.stop_details.category").Type, delta)
	} else {
		require.Equal(t, category, gjson.Get(delta, "delta.stop_details.category").String(), delta)
	}
	require.Equal(t, explanation, gjson.Get(delta, "delta.stop_details.explanation").String(), delta)
}

func requireNoFailover(t *testing.T, err error) {
	t.Helper()
	var failoverErr *UpstreamFailoverError
	require.False(t, errors.As(err, &failoverErr), "a policy block must not fail over: %v", err)
}

func TestForwardAsAnthropic_PolicyBlockBeforeOutputIsStreamRefusal(t *testing.T) {
	for name, block := range map[string]string{
		"bare error, top-level code": xsciBioBareErrorTopLevel,
		"bare error, nested code":    xsciBioBareErrorNested,
		"response.failed":            xsciBioResponseFailed,
	} {
		t.Run(name, func(t *testing.T) {
			upstream := xsciUpstream(http.StatusOK, xsciSSE(xsciCreated, block))
			rec, c, result, err := xsciForwardMessages(t, upstream, true, true)

			require.NoError(t, err)
			require.NotNil(t, result, "a decline is an answer: usage is recorded as usual")
			require.Len(t, upstream.requests, 1)
			require.Equal(t, http.StatusOK, rec.Code)
			requireStreamRefusal(t, rec.Body.String(), "bio", xsciBioMessage)
			require.True(t, XSciOpenAIPolicyRefused(c))
			require.Nil(t, GetOpsCyberPolicy(c), "bio_policy does not run the cyber governance")
			streamErrs := GetOpsStreamErrors(c)
			require.Len(t, streamErrs, 1)
			require.Equal(t, "bio_policy", streamErrs[0].Code)
			require.True(t, streamErrs[0].RequestScoped, "a decline is request-scoped, not the account's")
		})
	}
}

func TestForwardAsAnthropic_PolicyBlockWithoutCreatedStillStartsMessage(t *testing.T) {
	rec, _, result, err := xsciForwardMessages(t, xsciUpstream(http.StatusOK, xsciSSE(xsciBioBareErrorTopLevel)), true, true)
	require.NoError(t, err)
	require.NotNil(t, result)
	requireStreamRefusal(t, rec.Body.String(), "bio", xsciBioMessage)
}

func TestForwardAsAnthropic_PolicyBlockMidStreamKeepsOutput(t *testing.T) {
	upstream := xsciUpstream(http.StatusOK, xsciSSE(xsciCreated, xsciTextDelta, xsciBioResponseFailed))
	rec, _, result, err := xsciForwardMessages(t, upstream, true, true)

	require.NoError(t, err)
	body := rec.Body.String()
	require.Contains(t, body, `"text":"Step one is"`)
	requireStreamRefusal(t, body, "bio", xsciBioMessage)
	require.Equal(t, 7, result.Usage.OutputTokens, "the upstream's usage on the failed event is kept")
}

func TestForwardAsAnthropic_PolicyBlockBufferedIsJSONRefusal(t *testing.T) {
	for name, block := range map[string]string{
		"bare error, nested code":    xsciBioBareErrorNested,
		"bare error, top-level code": xsciBioBareErrorTopLevel,
		"response.failed":            xsciBioResponseFailed,
	} {
		t.Run(name, func(t *testing.T) {
			upstream := xsciUpstream(http.StatusOK, xsciSSE(xsciCreated, block))
			rec, c, result, err := xsciForwardMessages(t, upstream, false, true)

			require.NoError(t, err)
			requireNoFailover(t, err)
			require.NotNil(t, result)
			require.Len(t, upstream.requests, 1)
			require.Equal(t, http.StatusOK, rec.Code)
			out := rec.Body.String()
			require.Equal(t, "message", gjson.Get(out, "type").String(), out)
			require.Equal(t, "refusal", gjson.Get(out, "stop_reason").String(), out)
			require.Equal(t, "bio", gjson.Get(out, "stop_details.category").String(), out)
			require.Equal(t, xsciBioMessage, gjson.Get(out, "stop_details.explanation").String(), out)
			streamErrs := GetOpsStreamErrors(c)
			require.Len(t, streamErrs, 1)
			require.True(t, streamErrs[0].NonStream)
		})
	}
}

func TestForwardAsAnthropic_PolicyBlockHTTPErrorIsRefusal(t *testing.T) {
	t.Run("stream", func(t *testing.T) {
		upstream := xsciUpstream(http.StatusBadRequest, xsciBioHTTPBody)
		rec, _, result, err := xsciForwardMessages(t, upstream, true, true)
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"))
		requireStreamRefusal(t, rec.Body.String(), "bio", xsciBioMessage)
	})
	t.Run("json", func(t *testing.T) {
		upstream := xsciUpstream(http.StatusBadRequest, xsciBioHTTPBody)
		rec, _, result, err := xsciForwardMessages(t, upstream, false, true)
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, http.StatusOK, rec.Code)
		out := rec.Body.String()
		require.Equal(t, "refusal", gjson.Get(out, "stop_reason").String(), out)
		require.Equal(t, xsciBioMessage, gjson.Get(out, "stop_details.explanation").String(), out)
	})
}

func TestForwardAsAnthropic_CyberPolicyOnSurfaceIsRefusalAndKeepsGovernance(t *testing.T) {
	cyber := `{"type":"response.failed","response":{"id":"resp_cyber","object":"response","model":"gpt-5.5","status":"failed","output":[],"error":{"code":"cyber_policy","message":"flagged for cyber policy"}}}`
	for _, stream := range []bool{true, false} {
		upstream := xsciUpstream(http.StatusOK, xsciSSE(xsciCreated, cyber))
		rec, c, result, err := xsciForwardMessages(t, upstream, stream, true)

		require.ErrorIs(t, err, errOpenAICyberPolicyForwarded, "the handler keeps writing upstream's tokens=0 cyber row")
		require.Nil(t, result)
		requireNoFailover(t, err)
		require.NotNil(t, GetOpsCyberPolicy(c))
		require.True(t, XSciOpenAIPolicyRefused(c))
		require.Equal(t, http.StatusOK, rec.Code)
		if stream {
			requireStreamRefusal(t, rec.Body.String(), "cyber", "flagged for cyber policy")
		} else {
			require.Equal(t, "refusal", gjson.Get(rec.Body.String(), "stop_reason").String(), rec.Body.String())
			require.Equal(t, "cyber", gjson.Get(rec.Body.String(), "stop_details.category").String())
		}
	}
}

func TestForwardAsAnthropic_PolicyBlockOffSurfaceKeepsUpstreamBehaviour(t *testing.T) {
	rec, c, _, err := xsciForwardMessages(t, xsciUpstream(http.StatusOK, xsciSSE(xsciCreated, xsciBioBareErrorNested)), true, false)
	require.Error(t, err)
	requireNoFailover(t, err)
	require.False(t, XSciOpenAIPolicyRefused(c))
	require.Contains(t, rec.Body.String(), "event: error")
}

func TestForwardAsAnthropic_ContentFilterAndRefusalPartMapToRefusal(t *testing.T) {
	refusal := `{"type":"response.refusal.delta","output_index":0,"content_index":0,"delta":"I can't help with that."}`
	completed := `{"type":"response.completed","response":{"id":"resp_bio","object":"response","model":"gpt-5.5","status":"completed","output":[],"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}}`
	filtered := `{"type":"response.incomplete","response":{"id":"resp_bio","object":"response","model":"gpt-5.5","status":"incomplete","incomplete_details":{"reason":"content_filter"},"output":[],"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}}`

	rec, c, result, err := xsciForwardMessages(t, xsciUpstream(http.StatusOK, xsciSSE(xsciCreated, refusal, completed)), true, true)
	require.NoError(t, err)
	require.NotNil(t, result)
	requireStreamRefusal(t, rec.Body.String(), "", "I can't help with that.")
	require.False(t, XSciOpenAIPolicyRefused(c), "a model refusal is an ordinary answer, not a policy block")

	rec, _, _, err = xsciForwardMessages(t, xsciUpstream(http.StatusOK, xsciSSE(xsciCreated, xsciTextDelta, filtered)), false, true)
	require.NoError(t, err)
	require.Equal(t, "refusal", gjson.Get(rec.Body.String(), "stop_reason").String(), rec.Body.String())
	require.Equal(t, "Step one is", gjson.Get(rec.Body.String(), "content.0.text").String(), rec.Body.String())
}
