//go:build unit

package handler

// [OXSCI] Client error contract, OpenAI-platform groups (P198 T4).
//
// docs/xsci-client-error-contract.md §10 lists what a client sees on
// /v1/messages of an OpenAI group (the Messages translation). This file holds
// §10.2 as Go (ceOpenAIContract) and
//
//   - TestXSciOpenAIClientErrorContract drives every row through
//     OpenAIGatewayHandler.Messages + OpenAIGatewayService with a scripted
//     upstream, on the Anthropic surface (the contract layer's route mark),
//     and checks status, body, error.type, error.code, message and stream
//     form; the refusal rows check stop_reason / stop_details;
//   - TestXSciOpenAISharedContractRows drives the §2 rows §10.1 says apply
//     unchanged and compares them with ceContract;
//   - TestXSciOpenAIClientErrorContractMatchesDoc requires §10.2 to equal
//     ceOpenAIContract cell for cell and §10.3 to explain every row.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/model"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	middleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Forms and cells §10.1 adds to §1.
const (
	oceClassRefusal      = "r"
	oceBodyRefusal       = "refusal"
	oceStreamRefusal     = "refusal stream"
	oceStreamAfterOutput = "JSON; frame after output"
	oceHTTPEvent         = "= event"
	oceRefusalText       = "(refusal text)"
	oceRetiredMessage    = `Model "{model}" targets GPT-5.5, which retired from Codex with ChatGPT sign-in on October 14, 2026. Select an available replacement such as GPT-6.1 Sol or GPT-6 Luna, or configure an API-key upstream that supports GPT-5.5.`
	oceBioMessage        = "This content was flagged for possible biological risk. If you believe this is an error, please try again or contact us."
	oceModel             = "gpt-6.1"
	oceUpstreamRequestID = "req_oai_contract"
)

// What one drive expects; "" fields default to the row's cells.
type oceWant struct {
	status     int
	form       string // "json", "frame", "refusal-stream", "refusal-json"
	errType    string
	code       string
	message    string
	category   string // refusal rows: stop_details.category ("" = null)
	retryAfter string // "" = absent, "any" = a positive integer
	calls      int    // upstream calls (0 = not checked)
	requestID  string // (a) rows: the upstream's request id
}

type oceDrive struct {
	name  string
	env   func(e *oceEnv)
	body  string // request body ("" = oceStreamBody)
	want  oceWant
	check func(t *testing.T, e *oceEnv, rec *httptest.ResponseRecorder)
}

type oceRow struct {
	ID         string
	Class      string
	HTTP       string
	Body       string
	Type       string
	Code       string
	Message    string
	Stream     string
	RetryAfter string
	drives     []oceDrive
}

const (
	oceStreamBody = `{"model":"` + oceModel + `","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"stream":true}`
	oceJSONBody   = `{"model":"` + oceModel + `","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"stream":false}`

	oceCreated   = `{"type":"response.created","response":{"id":"resp_oce","object":"response","model":"gpt-6.1","status":"in_progress","output":[]}}`
	oceText      = `{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"Partial answer"}`
	oceCompleted = `{"type":"response.completed","response":{"id":"resp_oce","object":"response","model":"gpt-6.1","status":"completed","output":[],"usage":{"input_tokens":5,"output_tokens":3,"total_tokens":8}}}`
	oceBioEvent  = `{"type":"error","code":"bio_policy","message":"` + oceBioMessage + `","param":null,"sequence_number":2}`
	oceBioHTTP   = `{"error":{"type":"invalid_request_error","code":"bio_policy","message":"` + oceBioMessage + `","param":null}}`
)

func oceSSE(events ...string) string {
	var b strings.Builder
	for _, e := range events {
		_, _ = b.WriteString("data: " + e + "\n\n")
	}
	return b.String()
}

// oceReply is one scripted upstream answer; replies are consumed in order and
// the last one repeats.
type oceReply struct {
	status  int
	body    string
	readErr error
}

type oceUpstream struct {
	service.HTTPUpstream
	mu      sync.Mutex
	replies []oceReply
	calls   int
	models  []string // the model of each upstream request
	efforts []string // the reasoning.effort of each upstream request
}

func (u *oceUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	var sent []byte
	if req != nil && req.Body != nil {
		sent, _ = io.ReadAll(req.Body)
		_ = req.Body.Close()
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.calls++
	u.models = append(u.models, gjson.GetBytes(sent, "model").String())
	u.efforts = append(u.efforts, gjson.GetBytes(sent, "reasoning.effort").String())
	if len(u.replies) == 0 {
		return nil, errors.New("contract upstream: no reply scripted")
	}
	r := u.replies[0]
	if len(u.replies) > 1 {
		u.replies = u.replies[1:]
	}
	h := http.Header{"X-Request-Id": []string{oceUpstreamRequestID}}
	if r.status < 400 {
		h.Set("Content-Type", "text/event-stream")
	} else {
		h.Set("Content-Type", "application/json")
	}
	var body io.ReadCloser = io.NopCloser(strings.NewReader(r.body))
	if r.readErr != nil {
		body = io.NopCloser(io.MultiReader(strings.NewReader(r.body), ceErrReader{r.readErr}))
	}
	return &http.Response{StatusCode: r.status, Header: h, Body: body}, nil
}

func (u *oceUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, concurrency)
}

// oceAccountRepo adds the persistent candidate list (no-account verdicts,
// the recovery estimate) to the scheduler repo of the OpenAI handler tests.
type oceAccountRepo struct {
	*grokCredentialHandlerRepo
}

func (r *oceAccountRepo) ListModelAvailabilityCandidates(_ context.Context, _ *int64, platforms []string, _ bool) ([]service.Account, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []service.Account
	for _, a := range r.accounts {
		for _, p := range platforms {
			if a.Platform == p && a.Status == service.StatusActive && a.Schedulable {
				out = append(out, a)
			}
		}
	}
	return out, nil
}

type oceEnv struct {
	accounts    []service.Account
	upstream    *oceUpstream
	group       *service.Group
	rules       []*model.ErrorPassthroughRule
	userSlotErr error
	// composite runs the request through a composite group (P198 T2 Q3)
	// with the composite-route resolution of routes/gateway.go.
	composite bool
	// resolvedTargets records the platform each composite resolution chose.
	resolvedTargets []string
}

func newOCEEnv() *oceEnv {
	return &oceEnv{
		accounts: []service.Account{oceAPIKeyAccount(9801)},
		upstream: &oceUpstream{},
		group:    &service.Group{ID: 9800, Hydrated: true, Platform: service.PlatformOpenAI, Status: service.StatusActive, AllowMessagesDispatch: true},
	}
}

func (e *oceEnv) reply(replies ...oceReply) {
	e.upstream.replies = append(e.upstream.replies, replies...)
}

func oceAPIKeyAccount(id int64) service.Account {
	return service.Account{
		ID: id, Name: "openai-apikey", Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
		Status: service.StatusActive, Schedulable: true, Concurrency: 2, Priority: int(id - 9800),
		Credentials: map[string]any{"api_key": "sk-test", "base_url": "http://upstream.example"},
	}
}

func oceSeat(id int64) service.Account {
	return service.Account{
		ID: id, Name: "chatgpt-seat", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
		Status: service.StatusActive, Schedulable: true, Concurrency: 2, Priority: int(id - 9800),
		Credentials: map[string]any{"access_token": "t", "chatgpt_account_id": "acc"},
	}
}

func oceTwoAccounts(e *oceEnv) {
	e.accounts = []service.Account{oceAPIKeyAccount(9801), oceAPIKeyAccount(9802)}
}

// do sends one /v1/messages request ("" = oceStreamBody).
func (e *oceEnv) do(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	if body == "" {
		body = oceStreamBody
	}
	return e.send(t, body)
}

// send sends one /v1/messages request with exactly body.
func (e *oceEnv) send(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{RunMode: config.RunModeSimple}
	cfg.Gateway.MaxAccountSwitches = 3
	cfg.Security.URLAllowlist.AllowInsecureHTTP = true
	billingCache := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billingCache.Stop)
	repo := &oceAccountRepo{&grokCredentialHandlerRepo{accounts: e.accounts, missingOnGet: map[int64]bool{}}}
	gateway := service.NewOpenAIGatewayService(
		repo, nil, nil, nil, nil, nil, nil, cfg, nil, nil,
		service.NewBillingService(cfg, nil), nil, billingCache, e.upstream,
		&service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil,
	)
	userSlotErr := e.userSlotErr
	cache := &concurrencyCacheMock{
		acquireUserSlotFn: func(context.Context, int64, int, string) (bool, error) {
			return userSlotErr == nil, userSlotErr
		},
		acquireAccountSlotFn: func(context.Context, int64, int, string) (bool, error) { return true, nil },
	}
	passthrough := service.NewErrorPassthroughService(&errorPassthroughRepoStub{rules: e.rules}, nil)
	h := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(cache), billingCache, &service.APIKeyService{}, nil, passthrough, nil, nil, cfg)
	groupID := e.group.ID
	apiKey := &service.APIKey{
		ID: 9810, GroupID: &groupID, Group: e.group,
		User: &service.User{ID: 9811, Status: service.StatusActive},
	}
	router := gin.New()
	router.Use(XSciClientErrorContract())
	router.Use(func(c *gin.Context) {
		c.Set(string(middleware.ContextKeyAPIKey), apiKey)
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: apiKey.User.ID, Concurrency: 1})
		c.Next()
	})
	if e.composite {
		e.group.Platform = service.PlatformComposite
		resolver := service.NewCompositeRouteResolver(nil)
		resolver.SetPlatformMembership(func(_ context.Context, _ int64, platforms []string) (bool, error) {
			for _, a := range e.accounts {
				for _, p := range platforms {
					if a.Platform == p {
						return true, nil
					}
				}
			}
			return false, nil
		})
		router.Use(ceCompositeTarget(resolver, func(platform string) { e.resolvedTargets = append(e.resolvedTargets, platform) }))
	}
	router.POST("/v1/messages", h.Messages)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)
	return rec
}

// ceOpenAIContract is §10.2 of the contract document, row for row.
var ceOpenAIContract = []oceRow{
	{
		ID: "E-OAI-POLICY-REFUSAL", Class: oceClassRefusal, HTTP: "200", Body: oceBodyRefusal, Type: ceDash, Code: ceDash,
		Message: ceUpstreamText, Stream: oceStreamRefusal, RetryAfter: ceNo,
		drives: []oceDrive{
			{name: "bio_policy error event before output, two accounts: no failover",
				env: func(e *oceEnv) {
					oceTwoAccounts(e)
					e.reply(oceReply{status: 200, body: oceSSE(oceCreated, oceBioEvent)})
				},
				want: oceWant{status: 200, form: "refusal-stream", message: oceBioMessage, category: "bio", calls: 1}},
			{name: "bio_policy after output started",
				env: func(e *oceEnv) {
					e.reply(oceReply{status: 200, body: oceSSE(oceCreated, oceText, `{"type":"response.failed","response":{"id":"resp_oce","status":"failed","output":[],"error":{"code":"bio_policy","message":"`+oceBioMessage+`"}}}`)})
				},
				want: oceWant{status: 200, form: "refusal-stream", message: oceBioMessage, category: "bio"},
				check: func(t *testing.T, _ *oceEnv, rec *httptest.ResponseRecorder) {
					require.Contains(t, rec.Body.String(), `"text":"Partial answer"`, "output before the block stays")
				}},
			{name: "stream:false, nested error code, two accounts",
				env: func(e *oceEnv) {
					oceTwoAccounts(e)
					e.reply(oceReply{status: 200, body: oceSSE(oceCreated, `{"type":"error","error":{"type":"invalid_request_error","code":"bio_policy","message":"`+oceBioMessage+`"}}`)})
				},
				body: oceJSONBody,
				want: oceWant{status: 200, form: "refusal-json", message: oceBioMessage, category: "bio", calls: 1}},
			{name: "HTTP 400 bio_policy",
				env:  func(e *oceEnv) { oceTwoAccounts(e); e.reply(oceReply{status: 400, body: oceBioHTTP}) },
				want: oceWant{status: 200, form: "refusal-stream", message: oceBioMessage, category: "bio", calls: 1}},
			{name: "cyber_policy, stream:false",
				env: func(e *oceEnv) {
					e.reply(oceReply{status: 200, body: oceSSE(oceCreated, `{"type":"response.failed","response":{"id":"resp_oce","status":"failed","output":[],"error":{"code":"cyber_policy","message":"flagged for cyber policy"}}}`)})
				},
				body: oceJSONBody,
				want: oceWant{status: 200, form: "refusal-json", message: "flagged for cyber policy", category: "cyber", calls: 1}},
		},
	},
	{
		ID: "E-OAI-REFUSAL", Class: oceClassRefusal, HTTP: "200", Body: oceBodyRefusal, Type: ceDash, Code: ceDash,
		Message: oceRefusalText, Stream: oceStreamRefusal, RetryAfter: ceNo,
		drives: []oceDrive{
			{name: "refusal content part",
				env: func(e *oceEnv) {
					e.reply(oceReply{status: 200, body: oceSSE(oceCreated, `{"type":"response.refusal.delta","output_index":0,"content_index":0,"delta":"I can't help with that."}`, oceCompleted)})
				},
				want: oceWant{status: 200, form: "refusal-stream", message: "I can't help with that."}},
			{name: "content_filter, stream:false",
				env: func(e *oceEnv) {
					e.reply(oceReply{status: 200, body: oceSSE(oceCreated, oceText, `{"type":"response.incomplete","response":{"id":"resp_oce","status":"incomplete","incomplete_details":{"reason":"content_filter"},"output":[]}}`)})
				},
				body: oceJSONBody,
				want: oceWant{status: 200, form: "refusal-json"}},
		},
	},
	{
		ID: "E-OAI-DISPATCH-OFF", Class: ceClassGateway, HTTP: "403", Body: ceBodyEnvelope, Type: "permission_error", Code: "gateway_error",
		Message: "This group does not allow /v1/messages dispatch", Stream: ceStreamJSON, RetryAfter: ceNo,
		drives: []oceDrive{{name: "dispatch off",
			env:  func(e *oceEnv) { e.group.AllowMessagesDispatch = false },
			want: oceWant{status: 403, form: "json"}}},
	},
	{
		ID: "E-OAI-MODEL-RETIRED", Class: ceClassGateway, HTTP: "404", Body: ceBodyEnvelope, Type: "not_found_error", Code: "model_unsupported",
		Message: oceRetiredMessage, Stream: ceStreamJSONFrame, RetryAfter: ceNo,
		drives: []oceDrive{{name: "gpt-5.5 on a ChatGPT seat",
			env:  func(e *oceEnv) { e.accounts = []service.Account{oceSeat(9801)} },
			body: strings.ReplaceAll(oceStreamBody, oceModel, "gpt-5.5"),
			want: oceWant{status: 404, form: "json", message: strings.ReplaceAll(oceRetiredMessage, "{model}", "gpt-5.5")}}},
	},
	{
		ID: "E-OAI-REQ-MODEL-RULE", Class: ceClassGateway, HTTP: "400", Body: ceBodyEnvelope, Type: "invalid_request_error", Code: "model_parameters_unsupported",
		Message: "{model rule}", Stream: ceStreamJSON, RetryAfter: ceNo,
		drives: []oceDrive{{name: "gpt-6.2-sol with effort minimal",
			body: `{"model":"gpt-6.2-sol","max_tokens":64,"output_config":{"effort":"minimal"},"messages":[{"role":"user","content":"hi"}],"stream":true}`,
			want: oceWant{status: 400, form: "json", message: `gpt-6.2-sol does not support reasoning effort "minimal"; use low, medium, high, xhigh or max`, calls: -1}}},
	},
	{
		ID: "E-OAI-POOL-EXHAUSTED", Class: ceClassGateway, HTTP: "503", Body: ceBodyEnvelope, Type: "api_error", Code: "no_available_accounts",
		Message: "Service temporarily unavailable", Stream: ceStreamJSONFrame, RetryAfter: ceWhenKnown,
		drives: []oceDrive{{name: "the only account is rate-limited",
			env: func(e *oceEnv) {
				acc := oceAPIKeyAccount(9801)
				reset := time.Now().Add(10 * time.Minute)
				acc.RateLimitResetAt = &reset
				e.accounts = []service.Account{acc}
			},
			want: oceWant{status: 503, form: "json", retryAfter: "any", calls: -1},
			check: func(t *testing.T, _ *oceEnv, rec *httptest.ResponseRecorder) {
				secs, err := strconv.Atoi(rec.Header().Get("Retry-After"))
				require.NoError(t, err)
				require.InDelta(t, 600, secs, 2, "the account's rate-limit reset")
			}}},
	},
	{
		ID: "E-OAI-UP-4XX", Class: ceClassUpstream, HTTP: ceHTTPUpstream, Body: ceBodyUpstreamEnv, Type: ceTypeOfStatus, Code: ceDash,
		Message: ceUpstreamText, Stream: ceStreamJSONFrame, RetryAfter: ceNo,
		drives: []oceDrive{{name: "upstream 400, two accounts",
			env: func(e *oceEnv) {
				oceTwoAccounts(e)
				e.reply(oceReply{status: 400, body: `{"error":{"type":"invalid_request_error","code":"invalid_value","param":"tools[0]","message":"Invalid value for 'tools[0].type'."}}`})
			},
			want: oceWant{status: 400, form: "json", errType: "invalid_request_error", message: "Invalid value for 'tools[0].type'.", calls: 1, requestID: oceUpstreamRequestID}}},
	},
	{
		ID: "E-OAI-UP-ACCOUNT", Class: ceClassGateway, HTTP: "502", Body: ceBodyEnvelope, Type: "api_error", Code: "upstream_account_error",
		Message: "Upstream account unavailable, please contact administrator", Stream: ceStreamJSONFrame, RetryAfter: ceNo,
		drives: []oceDrive{{name: "401 on every account",
			env: func(e *oceEnv) {
				oceTwoAccounts(e)
				e.reply(oceReply{status: 401, body: `{"error":{"type":"invalid_request_error","code":"invalid_api_key","message":"Incorrect API key provided"}}`})
			},
			want: oceWant{status: 502, form: "json", calls: 2}}},
	},
	{
		ID: "E-OAI-UP-429", Class: ceClassGateway, HTTP: "429", Body: ceBodyEnvelope, Type: "rate_limit_error", Code: "upstream_rate_limited",
		Message: "Upstream rate limit exceeded, please retry later", Stream: ceStreamJSONFrame, RetryAfter: ceWhenKnown,
		drives: []oceDrive{{name: "429 on every account",
			env: func(e *oceEnv) {
				oceTwoAccounts(e)
				e.reply(oceReply{status: 429, body: `{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"Rate limit reached"}}`})
			},
			want: oceWant{status: 429, form: "json", retryAfter: "any", calls: 2}}},
	},
	{
		ID: "E-OAI-UP-529", Class: ceClassGateway, HTTP: "529", Body: ceBodyEnvelope, Type: "overloaded_error", Code: "upstream_overloaded",
		Message: "Upstream service overloaded, please retry later", Stream: ceStreamJSONFrame, RetryAfter: ceNo,
		drives: []oceDrive{{name: "capacity shedding before output",
			env: func(e *oceEnv) {
				e.reply(oceReply{status: 200, body: oceSSE(`{"type":"error","error":{"type":"server_error","code":"server_is_overloaded","message":"Our servers are currently overloaded. Please try again later."}}`)})
			},
			want: oceWant{status: 529, form: "json"}}},
	},
	{
		ID: "E-OAI-UP-5XX", Class: ceClassGateway, HTTP: "502", Body: ceBodyEnvelope, Type: "api_error", Code: "upstream_unavailable",
		Message: "Upstream service temporarily unavailable", Stream: ceStreamJSONFrame, RetryAfter: ceNo,
		drives: []oceDrive{
			{name: "500 on every account",
				env: func(e *oceEnv) {
					oceTwoAccounts(e)
					e.reply(oceReply{status: 500, body: `{"error":{"type":"server_error","message":"The server had an error"}}`})
				},
				want: oceWant{status: 502, form: "json", calls: 2}},
			{name: "stream:false, the upstream stream broke",
				env: func(e *oceEnv) {
					e.reply(oceReply{status: 200, body: oceSSE(oceCreated), readErr: io.ErrUnexpectedEOF})
				},
				body: oceJSONBody,
				want: oceWant{status: 502, form: "json"}},
		},
	},
	{
		ID: "E-OAI-UP-REQUEST-FAILED", Class: ceClassGateway, HTTP: "502", Body: ceBodyEnvelope, Type: "api_error", Code: "upstream_request_failed",
		Message: "Upstream request failed", Stream: ceStreamJSONFrame, RetryAfter: ceNo,
		drives: []oceDrive{{name: "no credential",
			env: func(e *oceEnv) {
				acc := oceAPIKeyAccount(9801)
				acc.Credentials = map[string]any{"base_url": "http://upstream.example"}
				e.accounts = []service.Account{acc}
			},
			want: oceWant{status: 502, form: "json", calls: -1}}},
	},
	{
		ID: "E-OAI-PASSTHROUGH-RULE", Class: ceClassGateway, HTTP: ceHTTPRule, Body: ceBodyEnvelope, Type: ceTypeOfStatus, Code: "error_passthrough_rule",
		Message: ceRuleMessage, Stream: ceStreamJSONFrame, RetryAfter: ceNo,
		drives: []oceDrive{{name: "openai rule on a 400",
			env: func(e *oceEnv) {
				code, msg := http.StatusUnprocessableEntity, "Request rejected by policy"
				e.rules = []*model.ErrorPassthroughRule{{
					ID: 1, Name: "openai 400", Enabled: true, Priority: 1, ErrorCodes: []int{400}, MatchMode: model.MatchModeAny,
					Platforms: []string{model.PlatformOpenAI}, ResponseCode: &code, CustomMessage: &msg,
				}}
				e.reply(oceReply{status: 400, body: `{"error":{"type":"invalid_request_error","message":"bad tool"}}`})
			},
			want: oceWant{status: 422, form: "json", errType: "invalid_request_error", message: "Request rejected by policy"}}},
	},
	{
		ID: "E-OAI-STREAM-UPSTREAM-ERROR", Class: ceClassUpstream, HTTP: oceHTTPEvent, Body: ceBodyUpstreamEnv, Type: ceTypeOfStatus, Code: ceDash,
		Message: ceUpstreamText, Stream: oceStreamAfterOutput, RetryAfter: ceNo,
		drives: []oceDrive{
			{name: "context window overflow before output, two accounts",
				env: func(e *oceEnv) {
					oceTwoAccounts(e)
					e.reply(oceReply{status: 200, body: oceSSE(oceCreated, `{"type":"response.failed","response":{"id":"resp_oce","status":"failed","output":[],"error":{"code":"context_length_exceeded","message":"Your input exceeds the context window of this model. Please adjust your input and try again."}}}`)})
				},
				want: oceWant{status: 400, form: "json", errType: "invalid_request_error", message: "Your input exceeds the context window of this model. Please adjust your input and try again.", calls: 1, requestID: oceUpstreamRequestID}},
			{name: "server_error after output started",
				env: func(e *oceEnv) {
					e.reply(oceReply{status: 200, body: oceSSE(oceCreated, oceText, `{"type":"response.failed","response":{"id":"resp_oce","status":"failed","output":[],"error":{"code":"server_error","message":"An error occurred while processing your request."}}}`)})
				},
				want: oceWant{status: 200, form: "frame", errType: "api_error", message: "An error occurred while processing your request.", requestID: oceUpstreamRequestID}},
		},
	},
	{
		ID: "E-OAI-STREAM-INCOMPLETE", Class: ceClassGateway, HTTP: "200", Body: ceBodyEnvelope, Type: "api_error", Code: "upstream_stream_incomplete",
		Message: "Upstream stream ended unexpectedly", Stream: ceStreamFrame, RetryAfter: ceNo,
		drives: []oceDrive{{name: "read error after output",
			env: func(e *oceEnv) {
				e.reply(oceReply{status: 200, body: oceSSE(oceCreated, oceText), readErr: io.ErrUnexpectedEOF})
			},
			want: oceWant{status: 200, form: "frame"},
			check: func(t *testing.T, _ *oceEnv, rec *httptest.ResponseRecorder) {
				require.Contains(t, rec.Body.String(), `"text":"Partial answer"`)
			}}},
	},
}

// oceLastFrame is the data of the last `event: error` frame.
func oceLastFrame(t *testing.T, body string) string {
	t.Helper()
	idx := strings.LastIndex(body, "event: error\ndata: ")
	require.GreaterOrEqual(t, idx, 0, "no error frame in %q", body)
	require.Equal(t, 1, strings.Count(body, "event: error\n"), "exactly one error frame: %q", body)
	data := body[idx+len("event: error\ndata: "):]
	data = strings.SplitN(data, "\n", 2)[0]
	require.True(t, gjson.Valid(data), data)
	return data
}

func oceCheck(t *testing.T, row oceRow, d oceDrive, e *oceEnv, rec *httptest.ResponseRecorder) {
	t.Helper()
	w := d.want
	body := rec.Body.String()
	require.Equal(t, w.status, rec.Code, "status; body: %s", body)
	switch {
	case w.calls > 0:
		require.Equal(t, w.calls, e.upstream.calls, "upstream calls; body: %s", body)
	case w.calls < 0:
		require.Zero(t, e.upstream.calls, "nothing goes upstream; body: %s", body)
	}

	if row.Class == oceClassRefusal {
		var stopReason, category, explanation gjson.Result
		switch w.form {
		case "refusal-stream":
			require.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"))
			require.NotContains(t, body, "event: error")
			require.Equal(t, 1, strings.Count(body, "event: message_start"), body)
			require.True(t, strings.HasSuffix(strings.TrimRight(body, "\n"), `data: {"type":"message_stop"}`), body)
			var delta string
			for _, block := range strings.Split(body, "\n\n") {
				if strings.HasPrefix(block, "event: message_delta\ndata: ") {
					delta = strings.TrimPrefix(block, "event: message_delta\ndata: ")
				}
			}
			stopReason, category, explanation = gjson.Get(delta, "delta.stop_reason"), gjson.Get(delta, "delta.stop_details.category"), gjson.Get(delta, "delta.stop_details.explanation")
			require.Equal(t, "refusal", gjson.Get(delta, "delta.stop_details.type").String(), delta)
		case "refusal-json":
			require.Equal(t, "message", gjson.Get(body, "type").String(), body)
			stopReason, category, explanation = gjson.Get(body, "stop_reason"), gjson.Get(body, "stop_details.category"), gjson.Get(body, "stop_details.explanation")
			require.Equal(t, "refusal", gjson.Get(body, "stop_details.type").String(), body)
		default:
			t.Fatalf("refusal rows use a refusal form, got %q", w.form)
		}
		require.Equal(t, "refusal", stopReason.String(), body)
		if w.category == "" {
			require.Equal(t, gjson.Null, category.Type, body)
		} else {
			require.Equal(t, w.category, category.String(), body)
		}
		if w.message == "" {
			require.Equal(t, gjson.Null, explanation.Type, body)
		} else {
			require.Equal(t, w.message, explanation.String(), body)
		}
		return
	}

	var data string
	switch w.form {
	case "json":
		require.True(t, strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json"), "content type %q; body %s", rec.Header().Get("Content-Type"), body)
		data = body
	case "frame":
		data = oceLastFrame(t, body)
	default:
		t.Fatalf("error rows use json or frame, got %q", w.form)
	}
	require.Equal(t, "error", gjson.Get(data, "type").String(), data)
	errType := w.errType
	if errType == "" {
		errType = row.Type
	}
	require.Equal(t, errType, gjson.Get(data, "error.type").String(), data)
	if row.Class == ceClassUpstream {
		require.False(t, gjson.Get(data, "error.code").Exists(), "(a) rows carry no code: %s", data)
	} else {
		code := w.code
		if code == "" {
			code = row.Code
		}
		require.Equal(t, code, gjson.Get(data, "error.code").String(), data)
		// (b) rows use the standard type of their status (frames: of the row's HTTP).
		if w.form == "json" {
			require.Equal(t, service.XSciStandardErrorType(w.status), gjson.Get(data, "error.type").String(), data)
		}
	}
	message := w.message
	if message == "" {
		message = row.Message
	}
	require.Equal(t, message, gjson.Get(data, "error.message").String(), data)
	if w.requestID != "" {
		require.Equal(t, w.requestID, gjson.Get(data, "request_id").String(), data)
	}
	switch w.retryAfter {
	case "":
		require.Empty(t, rec.Header().Get("Retry-After"))
	case "any":
		require.NotEmpty(t, rec.Header().Get("Retry-After"), "Retry-After; body %s", body)
	}
}

func TestXSciOpenAIClientErrorContract(t *testing.T) {
	oceRunContract(t, false)
}

// TestXSciOpenAIClientErrorContractCompositeGroup drives every §10.2 row again
// with the key's group a composite group whose GPT model resolves to its
// OpenAI accounts (P198 T2 Q3: one composite key per environment).
func TestXSciOpenAIClientErrorContractCompositeGroup(t *testing.T) {
	oceRunContract(t, true)
}

func oceRunContract(t *testing.T, composite bool) {
	for _, row := range ceOpenAIContract {
		require.NotEmpty(t, row.drives, "row %s has no drive", row.ID)
		for _, d := range row.drives {
			t.Run(row.ID+"/"+d.name, func(t *testing.T) {
				e := newOCEEnv()
				e.composite = composite
				if d.env != nil {
					d.env(e)
				}
				rec := e.do(t, d.body)
				oceCheck(t, row, d, e, rec)
				if d.check != nil {
					d.check(t, e, rec)
				}
				if composite {
					require.NotEmpty(t, e.resolvedTargets, "the request went through the composite resolution")
					for _, target := range e.resolvedTargets {
						require.Equal(t, service.PlatformOpenAI, target)
					}
				}
			})
		}
	}
}

// TestXSciOpenAISharedContractRows drives on an OpenAI group the §2 rows that
// §10.1 says answer unchanged, and compares with ceContract.
func TestXSciOpenAISharedContractRows(t *testing.T) {
	byID := map[string]ceRow{}
	for _, row := range ceContract {
		byID[row.ID] = row
	}
	drives := []struct {
		id      string
		env     func(e *oceEnv)
		body    *string
		message string
		retry   bool
	}{
		{id: "E-REQ-BODY-EMPTY", body: oceStr("")},
		{id: "E-REQ-BODY-INVALID", body: oceStr(`{"model":`)},
		{id: "E-REQ-MODEL-MISSING", body: oceStr(`{"max_tokens":8,"messages":[]}`)},
		{id: "E-LIMIT-SLOT-ERROR", env: func(e *oceEnv) { e.userSlotErr = errors.New("redis down") }},
		{id: "E-POOL-MODEL-UNSUPPORTED", message: ceModelNotFoundSonet, body: oceStr(strings.ReplaceAll(oceStreamBody, oceModel, ceModel)), env: func(e *oceEnv) {
			acc := oceAPIKeyAccount(9801)
			acc.Credentials["model_mapping"] = map[string]any{"gpt-6.1": "gpt-6.1"}
			e.accounts = []service.Account{acc}
		}},
	}
	for _, d := range drives {
		t.Run(d.id, func(t *testing.T) {
			row, ok := byID[d.id]
			require.True(t, ok, "%s is a §2 row", d.id)
			e := newOCEEnv()
			if d.env != nil {
				d.env(e)
			}
			body := oceStreamBody
			if d.body != nil {
				body = *d.body
			}
			oceCheckShared(t, row, e.send(t, body), d.message, d.retry)
		})
	}
}

func oceStr(s string) *string { return &s }

func oceCheckShared(t *testing.T, row ceRow, rec *httptest.ResponseRecorder, message string, retry bool) {
	t.Helper()
	body := rec.Body.String()
	require.Equal(t, row.HTTP, strconv.Itoa(rec.Code), "status; body %s", body)
	require.Equal(t, row.Type, gjson.Get(body, "error.type").String(), body)
	require.Equal(t, row.Code, gjson.Get(body, "error.code").String(), body)
	if message == "" {
		message = row.Message
	}
	require.Equal(t, message, gjson.Get(body, "error.message").String(), body)
	if retry {
		require.NotEmpty(t, rec.Header().Get("Retry-After"), "Retry-After from the OpenAI accounts; body %s", body)
	}
}

func TestXSciOpenAIClientErrorContractMatchesDoc(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(ceRepoRoot(t), ceDocPath))
	require.NoError(t, err)
	doc := string(raw)

	table := ceDocTable(t, doc, "### 10.2")
	var docIDs, goIDs []string
	byID := map[string][]string{}
	for _, cells := range table {
		require.Len(t, cells, 9, "contract row %v", cells)
		docIDs = append(docIDs, cells[0])
		byID[cells[0]] = cells
	}
	for _, row := range ceOpenAIContract {
		goIDs = append(goIDs, row.ID)
		cells, ok := byID[row.ID]
		if !ok {
			continue
		}
		want := []string{row.ID, row.Class, row.HTTP, row.Body, row.Type, row.Code, row.Message, row.Stream, row.RetryAfter}
		require.Equal(t, want, cells, "doc row %s differs from ceOpenAIContract", row.ID)
	}
	require.Equal(t, goIDs, docIDs, "doc §10.2 rows and ceOpenAIContract rows (same ids, same order)")

	var semIDs []string
	for _, cells := range ceDocTable(t, doc, "### 10.3") {
		semIDs = append(semIDs, cells[0])
	}
	sortedGo := append([]string(nil), goIDs...)
	sort.Strings(sortedGo)
	sort.Strings(semIDs)
	require.Equal(t, sortedGo, semIDs, "doc §10.3 explains every row of §10.2")
}

// ---- native first (P198 T2 Q3, the user's rule) ----

func oceNativeFirstGroup(platform string) *service.Group {
	return &service.Group{
		ID: 9800, Hydrated: true, Platform: platform, Status: service.StatusActive, AllowMessagesDispatch: true,
		MessagesDispatchModelConfig: service.OpenAIMessagesDispatchModelConfig{OpusMappedModel: "gpt-6.1"},
	}
}

// A composite group with no Claude accounts serves a Claude model on its
// OpenAI accounts, mapped by the group's Messages dispatch mapping.
func TestXSciNativeFirst_CompositeWithoutClaudeAccountsMapsClaudeToGPT(t *testing.T) {
	e := newOCEEnv()
	e.composite = true
	e.group = oceNativeFirstGroup(service.PlatformComposite)
	e.reply(oceReply{status: 200, body: oceSSE(oceCreated, oceText, oceCompleted)})

	rec := e.do(t, strings.ReplaceAll(oceStreamBody, oceModel, "claude-opus-5"))

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), `"text":"Partial answer"`)
	require.Equal(t, []string{service.PlatformOpenAI}, e.resolvedTargets)
	require.Equal(t, []string{"gpt-6.1"}, e.upstream.models, "the Claude model went upstream as the group's mapped GPT model")
	require.Contains(t, rec.Body.String(), `"model":"claude-opus-5"`, "the client sees the model it asked for")
}

// A pure openai group (the codex group) keeps today's behaviour: the same
// mapping, no composite resolution involved.
func TestXSciNativeFirst_OpenAIGroupUnchanged(t *testing.T) {
	e := newOCEEnv()
	e.group = oceNativeFirstGroup(service.PlatformOpenAI)
	e.reply(oceReply{status: 200, body: oceSSE(oceCreated, oceText, oceCompleted)})

	rec := e.do(t, strings.ReplaceAll(oceStreamBody, oceModel, "claude-opus-5"))

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Empty(t, e.resolvedTargets)
	require.Equal(t, []string{"gpt-6.1"}, e.upstream.models)
}
