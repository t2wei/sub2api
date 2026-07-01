//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/websearch"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// --- helpers ---------------------------------------------------------------

func enableResponsesWebSearchEmulationForTest(t *testing.T) *SettingService {
	t.Helper()
	SetWebSearchManager(websearch.NewManager([]websearch.ProviderConfig{{Type: "tavily", APIKey: "k"}}, nil))
	setGlobalWebSearchConfig(&WebSearchEmulationConfig{
		Enabled:   true,
		Providers: []WebSearchProviderConfig{{Type: "tavily", APIKey: "k"}},
	})
	t.Cleanup(func() {
		SetWebSearchManager(nil)
		clearGlobalWebSearchConfig()
	})
	return newSettingServiceForWebSearchTest(true)
}

func stubResponsesWebSearch(t *testing.T, results map[string][]websearch.SearchResult) *[]string {
	t.Helper()
	var queries []string
	prev := responsesWebSearchFunc
	responsesWebSearchFunc = func(_ context.Context, _ *Account, query string) (*websearch.SearchResponse, error) {
		queries = append(queries, query)
		r, ok := results[query]
		if !ok {
			return nil, fmt.Errorf("no stub for %q", query)
		}
		return &websearch.SearchResponse{Query: query, Results: r}, nil
	}
	t.Cleanup(func() { responsesWebSearchFunc = prev })
	return &queries
}

func newEmulationTestAccount() *Account {
	return &Account{
		ID:          41,
		Name:        "aws-openai",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeAPIKey,
		Concurrency: 1,
		Credentials: map[string]any{"api_key": "sk-test", "base_url": "https://bedrock-runtime.ap-southeast-1.amazonaws.com/openai/v1"},
		Extra:       map[string]any{"openai_responses_supported": true, featureKeyWebSearchEmulation: WebSearchModeEnabled},
		Status:      StatusActive,
		Schedulable: true,
	}
}

func sseResponse(events ...string) *http.Response {
	var b strings.Builder
	for _, e := range events {
		b.WriteString("event: " + gjson.Get(e, "type").String() + "\n")
		b.WriteString("data: " + e + "\n\n")
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(b.String())),
	}
}

func jsonResponse(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

type clientSSEEvent struct {
	Type string
	Data gjson.Result
}

func parseClientSSE(t *testing.T, body string) []clientSSEEvent {
	t.Helper()
	var events []clientSSEEvent
	for _, frame := range strings.Split(body, "\n\n") {
		for _, line := range strings.Split(frame, "\n") {
			if data, ok := strings.CutPrefix(line, "data: "); ok && gjson.Valid(data) {
				events = append(events, clientSSEEvent{Type: gjson.Get(data, "type").String(), Data: gjson.Parse(data)})
			}
		}
	}
	return events
}

const codexLikeRequest = `{"model":"gpt-6.2-sol","stream":true,"store":false,` +
	`"include":["reasoning.encrypted_content","web_search_call.action.sources"],` +
	`"tools":[{"type":"function","name":"shell","parameters":{"type":"object","properties":{}}},{"type":"web_search","external_web_access":true}],` +
	`"input":[{"role":"user","content":[{"type":"input_text","text":"What is new in Go 1.27?"}]}]}`

// --- request rewrite -------------------------------------------------------

func TestPrepareResponsesWebSearchRequest_ReplacesHostedTool(t *testing.T) {
	var req map[string]any
	require.NoError(t, json.Unmarshal([]byte(codexLikeRequest), &req))
	req["tool_choice"] = map[string]any{"type": "web_search_preview"}
	require.True(t, prepareResponsesWebSearchRequest(req))

	out, _ := json.Marshal(req)
	tools := gjson.GetBytes(out, "tools").Array()
	require.Len(t, tools, 2)
	require.Equal(t, "shell", tools[0].Get("name").String())
	require.Equal(t, "function", tools[1].Get("type").String())
	require.Equal(t, "web_search", tools[1].Get("name").String())
	require.Equal(t, `{"name":"web_search","type":"function"}`, gjson.GetBytes(out, "tool_choice").Raw)
	require.Equal(t, `["reasoning.encrypted_content"]`, gjson.GetBytes(out, "include").Raw)
}

func TestPrepareResponsesWebSearchRequest_NoHostedToolOrNameTaken(t *testing.T) {
	var plain map[string]any
	require.NoError(t, json.Unmarshal([]byte(`{"tools":[{"type":"function","name":"shell"}],"input":"hi"}`), &plain))
	require.False(t, prepareResponsesWebSearchRequest(plain))

	var taken map[string]any
	require.NoError(t, json.Unmarshal([]byte(`{"tools":[{"type":"web_search"},{"type":"function","name":"web_search"}],"input":"hi"}`), &taken))
	require.False(t, prepareResponsesWebSearchRequest(taken))
}

func TestPrepareResponsesWebSearchRequest_HistoryWebSearchCalls(t *testing.T) {
	responsesWebSearchResults.put("ws_emu_cached1", "Web search results for \"go\":\n[1] Go\nURL: https://go.dev\n")
	var req map[string]any
	require.NoError(t, json.Unmarshal([]byte(`{"tools":[{"type":"web_search"}],"input":[
		{"role":"user","content":"q"},
		{"id":"ws_emu_cached1","type":"web_search_call","status":"completed","action":{"type":"search","query":"go","sources":[{"type":"url","url":"https://go.dev"}]}},
		{"id":"ws_real_9","type":"web_search_call","status":"completed","action":{"type":"search","queries":["rust"],"sources":[{"type":"url","url":"https://rust-lang.org"}]}}
	]}`), &req))
	require.True(t, prepareResponsesWebSearchRequest(req))
	out, _ := json.Marshal(req)
	input := gjson.GetBytes(out, "input").Array()
	require.Len(t, input, 5)

	require.Equal(t, "function_call", input[1].Get("type").String())
	require.Equal(t, "web_search", input[1].Get("name").String())
	require.Equal(t, "call_wsemu_cached1", input[1].Get("call_id").String())
	require.JSONEq(t, `{"query":"go"}`, input[1].Get("arguments").String())
	require.Equal(t, "function_call_output", input[2].Get("type").String())
	require.Equal(t, "call_wsemu_cached1", input[2].Get("call_id").String())
	require.Contains(t, input[2].Get("output").String(), "https://go.dev", "cached result text is replayed")

	require.JSONEq(t, `{"query":"rust"}`, input[3].Get("arguments").String())
	require.Contains(t, input[4].Get("output").String(), "Sources: https://rust-lang.org", "uncached call falls back to its sources")
}

func TestResponsesWebSearchEmulationApplies(t *testing.T) {
	settingSvc := enableResponsesWebSearchEmulationForTest(t)
	svc := &OpenAIGatewayService{settingService: settingSvc}
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx := context.Background()

	account := newEmulationTestAccount()
	require.True(t, svc.responsesWebSearchEmulationApplies(ctx, c, account, []byte(codexLikeRequest)))
	require.False(t, svc.responsesWebSearchEmulationApplies(ctx, c, account, []byte(`{"tools":[{"type":"function","name":"shell"}]}`)))

	off := newEmulationTestAccount()
	off.Extra[featureKeyWebSearchEmulation] = WebSearchModeDisabled
	require.False(t, svc.responsesWebSearchEmulationApplies(ctx, c, off, []byte(codexLikeRequest)))

	oauth := newEmulationTestAccount()
	oauth.Type = AccountTypeOAuth
	require.False(t, svc.responsesWebSearchEmulationApplies(ctx, c, oauth, []byte(codexLikeRequest)))
}

// --- Forward: stream ------------------------------------------------------

func TestForward_ResponsesWebSearchEmulation_StreamStitchesRounds(t *testing.T) {
	settingSvc := enableResponsesWebSearchEmulationForTest(t)
	queries := stubResponsesWebSearch(t, map[string][]websearch.SearchResult{
		"go 1.27 release notes": {{URL: "https://go.dev/doc/go1.27", Title: "Go 1.27 Release Notes", Snippet: "Go 1.27 adds ..."}},
	})

	round1 := sseResponse(
		`{"type":"response.created","sequence_number":0,"response":{"id":"resp_r1","status":"in_progress","output":[]}}`,
		`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"id":"rs_1","type":"reasoning","summary":[]}}`,
		`{"type":"response.output_item.done","sequence_number":2,"output_index":0,"item":{"id":"rs_1","type":"reasoning","summary":[],"encrypted_content":"enc1"}}`,
		`{"type":"response.output_item.added","sequence_number":3,"output_index":1,"item":{"id":"fc_1","type":"function_call","status":"in_progress","call_id":"call_a","name":"web_search","arguments":""}}`,
		`{"type":"response.function_call_arguments.delta","sequence_number":4,"output_index":1,"item_id":"fc_1","delta":"{\"query\":\"go 1.27 release notes\"}"}`,
		`{"type":"response.output_item.done","sequence_number":5,"output_index":1,"item":{"id":"fc_1","type":"function_call","status":"completed","call_id":"call_a","name":"web_search","arguments":"{\"query\":\"go 1.27 release notes\"}"}}`,
		`{"type":"response.completed","sequence_number":6,"response":{"id":"resp_r1","status":"completed","output":[],"usage":{"input_tokens":100,"output_tokens":20,"total_tokens":120,"input_tokens_details":{"cached_tokens":0},"output_tokens_details":{"reasoning_tokens":10}}}}`,
	)
	round2 := sseResponse(
		`{"type":"response.created","sequence_number":0,"response":{"id":"resp_r2","status":"in_progress","output":[]}}`,
		`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[]}}`,
		`{"type":"response.output_text.delta","sequence_number":2,"output_index":0,"item_id":"msg_1","content_index":0,"delta":"Go 1.27 adds ..."}`,
		`{"type":"response.output_item.done","sequence_number":3,"output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Go 1.27 adds ..."}]}}`,
		`{"type":"response.completed","sequence_number":4,"response":{"id":"resp_r2","status":"completed","output":[],"usage":{"input_tokens":300,"output_tokens":40,"total_tokens":340,"input_tokens_details":{"cached_tokens":100},"output_tokens_details":{"reasoning_tokens":5}}}}`,
	)
	upstream := &httpUpstreamRecorder{responses: []*http.Response{round1, round2}}
	svc := &OpenAIGatewayService{
		cfg:            &config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{Enabled: false}}},
		httpUpstream:   upstream,
		settingService: settingSvc,
	}

	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader([]byte(codexLikeRequest)))
	c.Request.Header.Set("Content-Type", "application/json")

	result, err := svc.Forward(context.Background(), c, newEmulationTestAccount(), []byte(codexLikeRequest))
	require.NoError(t, err)
	require.Equal(t, []string{"go 1.27 release notes"}, *queries)
	require.Equal(t, 1, ResponsesWebSearchEmulatedCalls(c))

	// Upstream: two rounds, both with the function tool instead of the hosted one.
	require.Len(t, upstream.bodies, 2)
	for _, body := range upstream.bodies {
		require.False(t, responsesBodyHasHostedWebSearchTool(body))
		hasFunction := false
		for _, tool := range gjson.GetBytes(body, "tools").Array() {
			if tool.Get("type").String() == "function" && tool.Get("name").String() == "web_search" {
				hasFunction = true
			}
		}
		require.True(t, hasFunction, "the function tool replaces the hosted one")
	}
	second := gjson.GetBytes(upstream.bodies[1], "input").Array()
	require.Len(t, second, 4, "user message + reasoning + function call + its output")
	require.Equal(t, "reasoning", second[1].Get("type").String())
	require.Equal(t, "enc1", second[1].Get("encrypted_content").String())
	require.Equal(t, "function_call", second[2].Get("type").String())
	require.False(t, second[2].Get("id").Exists(), "store=false: replayed items carry no ids")
	require.Equal(t, "function_call_output", second[3].Get("type").String())
	require.Equal(t, "call_a", second[3].Get("call_id").String())
	require.Contains(t, second[3].Get("output").String(), "https://go.dev/doc/go1.27")

	// Client: one response, the call shown as web_search_call, indexes and sequence numbers in order.
	events := parseClientSSE(t, rec.Body.String())
	var types []string
	created, completed := 0, 0
	lastSeq := int64(-1)
	for _, e := range events {
		types = append(types, e.Type)
		require.Greater(t, e.Data.Get("sequence_number").Int(), lastSeq)
		lastSeq = e.Data.Get("sequence_number").Int()
		switch e.Type {
		case "response.created":
			created++
		case "response.completed":
			completed++
		}
		require.NotEqual(t, "response.function_call_arguments.delta", e.Type, "the emulated call stays hidden")
	}
	require.Equal(t, 1, created)
	require.Equal(t, 1, completed)
	require.Contains(t, types, "response.web_search_call.searching")

	var doneItems []gjson.Result
	for _, e := range events {
		if e.Type == "response.output_item.done" {
			doneItems = append(doneItems, e.Data)
		}
	}
	require.Len(t, doneItems, 3)
	require.Equal(t, int64(0), doneItems[0].Get("output_index").Int())
	require.Equal(t, "reasoning", doneItems[0].Get("item.type").String())
	require.Equal(t, int64(1), doneItems[1].Get("output_index").Int())
	require.Equal(t, "web_search_call", doneItems[1].Get("item.type").String())
	require.Equal(t, "go 1.27 release notes", doneItems[1].Get("item.action.query").String())
	require.Equal(t, "https://go.dev/doc/go1.27", doneItems[1].Get("item.action.sources.0.url").String())
	require.Equal(t, int64(2), doneItems[2].Get("output_index").Int())
	require.Equal(t, "message", doneItems[2].Get("item.type").String())

	final := events[len(events)-1].Data
	require.Equal(t, "response.completed", final.Get("type").String())
	require.Equal(t, "resp_r1", final.Get("response.id").String())
	require.Equal(t, []string{"reasoning", "web_search_call", "message"}, []string{
		final.Get("response.output.0.type").String(), final.Get("response.output.1.type").String(), final.Get("response.output.2.type").String(),
	})
	require.Equal(t, int64(400), final.Get("response.usage.input_tokens").Int())
	require.Equal(t, int64(60), final.Get("response.usage.output_tokens").Int())
	require.Equal(t, int64(100), final.Get("response.usage.input_tokens_details.cached_tokens").Int())
	require.Equal(t, int64(15), final.Get("response.usage.output_tokens_details.reasoning_tokens").Int())

	// Billing sees the summed usage.
	require.Equal(t, 400, result.Usage.InputTokens)
	require.Equal(t, 60, result.Usage.OutputTokens)
}

func TestForward_ResponsesWebSearchEmulation_StopsAtClientToolCall(t *testing.T) {
	settingSvc := enableResponsesWebSearchEmulationForTest(t)
	stubResponsesWebSearch(t, map[string][]websearch.SearchResult{"x": {{URL: "https://x.example", Title: "X"}}})

	round1 := sseResponse(
		`{"type":"response.created","sequence_number":0,"response":{"id":"resp_r1","status":"in_progress","output":[]}}`,
		`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_s","name":"web_search","arguments":""}}`,
		`{"type":"response.output_item.done","sequence_number":2,"output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_s","name":"web_search","arguments":"{\"query\":\"x\"}"}}`,
		`{"type":"response.output_item.added","sequence_number":3,"output_index":1,"item":{"id":"fc_2","type":"function_call","call_id":"call_sh","name":"shell","arguments":""}}`,
		`{"type":"response.output_item.done","sequence_number":4,"output_index":1,"item":{"id":"fc_2","type":"function_call","call_id":"call_sh","name":"shell","arguments":"{}"}}`,
		`{"type":"response.completed","sequence_number":5,"response":{"id":"resp_r1","status":"completed","output":[],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}`,
	)
	upstream := &httpUpstreamRecorder{responses: []*http.Response{round1}}
	svc := &OpenAIGatewayService{
		cfg:            &config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{Enabled: false}}},
		httpUpstream:   upstream,
		settingService: settingSvc,
	}
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader([]byte(codexLikeRequest)))

	_, err := svc.Forward(context.Background(), c, newEmulationTestAccount(), []byte(codexLikeRequest))
	require.NoError(t, err)
	require.Len(t, upstream.bodies, 1, "the client must run its tool before the next round")

	events := parseClientSSE(t, rec.Body.String())
	final := events[len(events)-1].Data
	require.Equal(t, "response.completed", final.Get("type").String())
	require.Equal(t, "function_call", final.Get("response.output.0.type").String())
	require.Equal(t, "shell", final.Get("response.output.0.name").String())
	require.Equal(t, "web_search_call", final.Get("response.output.1.type").String())

	// The next turn's history gets the result text back from the cache.
	wsID := final.Get("response.output.1.id").String()
	text, ok := responsesWebSearchResults.get(wsID)
	require.True(t, ok)
	require.Contains(t, text, "https://x.example")
}

// --- Forward: non-stream --------------------------------------------------

func TestForward_ResponsesWebSearchEmulation_NonStream(t *testing.T) {
	settingSvc := enableResponsesWebSearchEmulationForTest(t)
	stubResponsesWebSearch(t, map[string][]websearch.SearchResult{"weather": {{URL: "https://w.example", Title: "W"}}})

	upstream := &httpUpstreamRecorder{responses: []*http.Response{
		jsonResponse(`{"id":"resp_1","object":"response","status":"completed","model":"gpt-6.2-sol","output":[` +
			`{"id":"fc_1","type":"function_call","status":"completed","call_id":"call_w","name":"web_search","arguments":"{\"query\":\"weather\"}"}],` +
			`"usage":{"input_tokens":7,"output_tokens":3,"total_tokens":10}}`),
		jsonResponse(`{"id":"resp_2","object":"response","status":"completed","model":"gpt-6.2-sol","output":[` +
			`{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Sunny."}]}],` +
			`"usage":{"input_tokens":20,"output_tokens":4,"total_tokens":24}}`),
	}}
	svc := &OpenAIGatewayService{
		cfg:            &config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{Enabled: false}}},
		httpUpstream:   upstream,
		settingService: settingSvc,
	}
	body := []byte(`{"model":"gpt-6.2-sol","stream":false,"tools":[{"type":"web_search"}],"input":"weather?"}`)
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))

	result, err := svc.Forward(context.Background(), c, newEmulationTestAccount(), body)
	require.NoError(t, err)
	require.Len(t, upstream.bodies, 2)
	require.Equal(t, "function_call_output", gjson.GetBytes(upstream.bodies[1], "input.2.type").String())
	require.Equal(t, "user", gjson.GetBytes(upstream.bodies[1], "input.0.role").String(), "string input becomes a user message")

	out := rec.Body.Bytes()
	require.Equal(t, "resp_1", gjson.GetBytes(out, "id").String())
	require.Equal(t, "web_search_call", gjson.GetBytes(out, "output.0.type").String())
	require.Equal(t, "message", gjson.GetBytes(out, "output.1.type").String())
	require.Equal(t, int64(27), gjson.GetBytes(out, "usage.input_tokens").Int())
	require.Equal(t, 27, result.Usage.InputTokens)
	require.Equal(t, 7, result.Usage.OutputTokens)
}

func TestForward_ResponsesWebSearchEmulation_LaterRoundErrorFailsTheResponse(t *testing.T) {
	settingSvc := enableResponsesWebSearchEmulationForTest(t)
	stubResponsesWebSearch(t, map[string][]websearch.SearchResult{"x": {{URL: "https://x.example"}}})

	round1 := sseResponse(
		`{"type":"response.created","sequence_number":0,"response":{"id":"resp_r1","status":"in_progress","output":[]}}`,
		`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_s","name":"web_search","arguments":""}}`,
		`{"type":"response.output_item.done","sequence_number":2,"output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_s","name":"web_search","arguments":"{\"query\":\"x\"}"}}`,
		`{"type":"response.completed","sequence_number":3,"response":{"id":"resp_r1","status":"completed","output":[],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}`,
	)
	round2 := &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"slow down","type":"rate_limit_error"}}`)),
	}
	upstream := &httpUpstreamRecorder{responses: []*http.Response{round1, round2}}
	svc := &OpenAIGatewayService{
		cfg:            &config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{Enabled: false}}},
		httpUpstream:   upstream,
		settingService: settingSvc,
	}
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader([]byte(codexLikeRequest)))

	_, _ = svc.Forward(context.Background(), c, newEmulationTestAccount(), []byte(codexLikeRequest))
	events := parseClientSSE(t, rec.Body.String())
	require.NotEmpty(t, events)
	final := events[len(events)-1].Data
	require.Equal(t, "response.failed", final.Get("type").String())
	require.Contains(t, final.Get("response.error.message").String(), "slow down")
	// The search the client already saw stays in its stream; the failed event
	// itself is reshaped by the regular stream handler.
	searched := false
	for _, e := range events {
		if e.Type == "response.output_item.done" && e.Data.Get("item.type").String() == "web_search_call" {
			searched = true
		}
	}
	require.True(t, searched)
}
