//go:build unit

package handler

// [OXSCI] P198 T4: GET /v1/sub2api/availability on an OpenAI-gateway group
// answers like an Anthropic group (oma-core's llm_pool_gate reads the same
// {available, code, retry_after_s}).

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	middleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const xsciOAIAvailGroupID = int64(9450)

// xsciOAIAvailRepo serves the OpenAI scheduler's account list (active and
// switched on; selection itself reads the transient state) and the
// persistent candidate list of the recovery estimate.
type xsciOAIAvailRepo struct {
	service.AccountRepository
	accounts []*service.Account
}

func (r *xsciOAIAvailRepo) listed(platform string) []service.Account {
	var out []service.Account
	for _, a := range r.accounts {
		if a.Platform == platform && a.Status == service.StatusActive && a.Schedulable {
			out = append(out, *a)
		}
	}
	return out
}

func (r *xsciOAIAvailRepo) ListSchedulableByPlatform(_ context.Context, platform string) ([]service.Account, error) {
	return r.listed(platform), nil
}

func (r *xsciOAIAvailRepo) ListSchedulableByGroupIDAndPlatform(_ context.Context, _ int64, platform string) ([]service.Account, error) {
	return r.listed(platform), nil
}

func (r *xsciOAIAvailRepo) ListModelAvailabilityCandidates(_ context.Context, _ *int64, platforms []string, _ bool) ([]service.Account, error) {
	var out []service.Account
	for _, p := range platforms {
		out = append(out, r.listed(p)...)
	}
	return out, nil
}

func (r *xsciOAIAvailRepo) GetByID(_ context.Context, id int64) (*service.Account, error) {
	for _, a := range r.accounts {
		if a.ID == id {
			return a, nil
		}
	}
	return nil, service.ErrAccountNotFound
}

func xsciOAISeat(id int64) *service.Account {
	return &service.Account{
		ID: id, Name: "chatgpt-seat", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
		Status: service.StatusActive, Schedulable: true, Concurrency: 5,
		Credentials:   map[string]any{"access_token": "t", "chatgpt_account_id": "acc"},
		AccountGroups: []service.AccountGroup{{AccountID: id, GroupID: xsciOAIAvailGroupID}},
	}
}

func xsciOAIAvailability(t *testing.T, dispatch bool, model string, accounts ...*service.Account) map[string]any {
	t.Helper()
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{RunMode: config.RunModeSimple}
	svc := service.NewOpenAIGatewayService(&xsciOAIAvailRepo{accounts: accounts}, nil, nil, nil, nil, nil, nil, cfg, nil, nil,
		nil, nil, nil, nil, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
	h := &GatewayHandler{openAIGatewayService: svc, cfg: cfg}
	groupID := xsciOAIAvailGroupID
	group := &service.Group{ID: groupID, Hydrated: true, Platform: service.PlatformOpenAI, Status: service.StatusActive, AllowMessagesDispatch: dispatch}
	apiKey := &service.APIKey{ID: 9451, UserID: 9452, GroupID: &groupID, Group: group, Status: service.StatusActive, User: &service.User{ID: 9452, Concurrency: 10}}

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	path := "/v1/sub2api/availability"
	if model != "" {
		path += "?model=" + model
	}
	c.Request = httptest.NewRequest(http.MethodGet, path, nil).WithContext(context.WithValue(context.Background(), ctxkey.Group, group))
	c.Set(string(middleware.ContextKeyAPIKey), apiKey)
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: apiKey.UserID, Concurrency: 10})

	h.KeyAvailability(c)

	if !dispatch {
		require.Equal(t, http.StatusNotFound, recorder.Code, recorder.Body.String())
		return nil
	}
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.Equal(t, "no-store", recorder.Header().Get("Cache-Control"))
	return decodeAvailability(t, recorder)
}

func TestXSciOpenAIAvailability_AvailableSeat(t *testing.T) {
	require.Equal(t, map[string]any{"available": true}, xsciOAIAvailability(t, true, "gpt-6.1", xsciOAISeat(9460)))
}

func TestXSciOpenAIAvailability_RateLimitedSeatsCarryEarliestRecovery(t *testing.T) {
	now := time.Now()
	limited := xsciOAISeat(9460)
	limited.RateLimitResetAt = availabilityTimePtr(now.Add(30 * time.Minute))
	overloaded := xsciOAISeat(9461)
	overloaded.OverloadUntil = availabilityTimePtr(now.Add(10 * time.Minute))

	body := xsciOAIAvailability(t, true, "gpt-6.1", limited, overloaded)

	require.Equal(t, false, body["available"])
	require.Equal(t, "no_available_accounts", body["code"])
	require.InDelta(t, 600, body["retry_after_s"], 2)
}

func TestXSciOpenAIAvailability_SeatPausedOnUsageWindowComesBackAtReset(t *testing.T) {
	now := time.Now()
	seat := xsciOAISeat(9460)
	seat.Extra = map[string]any{
		"auto_pause_5h_threshold": 0.9,
		"auto_pause_7d_threshold": 0.95,
		"codex_5h_used_percent":   100.0,
		"codex_5h_reset_at":       now.Add(40 * time.Minute).UTC().Format(time.RFC3339),
		"codex_usage_updated_at":  now.UTC().Format(time.RFC3339),
	}

	body := xsciOAIAvailability(t, true, "gpt-6.1", seat)

	require.Equal(t, false, body["available"])
	require.Equal(t, "no_available_accounts", body["code"])
	require.InDelta(t, 2400, body["retry_after_s"], 2, "the 5 h window's reset, not the 5 s busy default")
}

func TestXSciOpenAIAvailability_DisabledSeatHasNoRetryAfter(t *testing.T) {
	seat := xsciOAISeat(9460)
	seat.Schedulable = false
	require.Equal(t, map[string]any{"available": false, "code": "no_available_accounts"}, xsciOAIAvailability(t, true, "gpt-6.1", seat))
}

func TestXSciOpenAIAvailability_ModelNoSeatServes(t *testing.T) {
	seat := xsciOAISeat(9460)
	seat.Credentials["model_mapping"] = map[string]any{"gpt-5.4": "gpt-5.4"}
	require.Equal(t, map[string]any{"available": false, "code": "model_unsupported"}, xsciOAIAvailability(t, true, "gpt-9", seat))
}

func TestXSciOpenAIAvailability_GroupWithoutMessagesDispatchIs404(t *testing.T) {
	xsciOAIAvailability(t, false, "gpt-6.1", xsciOAISeat(9460))
}

// GPT-5.5 retired from ChatGPT sign-in (upstream v0.2.26): a /v1/messages
// request for it on a seat is model_unsupported, and so is the probe.
func TestXSciOpenAIAvailability_RetiredModelOnSeatIsUnsupported(t *testing.T) {
	require.Equal(t, map[string]any{"available": false, "code": "model_unsupported"}, xsciOAIAvailability(t, true, "gpt-5.5", xsciOAISeat(9460)))
}

// ---- composite groups (P198 T2 Q3: one key per environment) ----

const xsciCompositeGroupID = int64(9470)

// xsciCompositeAvailRepo serves both gateways' account lookups for one
// composite group, filtered by platform as the database does.
type xsciCompositeAvailRepo struct {
	service.AccountRepository
	accounts []*service.Account
}

func (r *xsciCompositeAvailRepo) byPlatforms(platforms []string, transientToo bool) []service.Account {
	var out []service.Account
	for _, a := range r.accounts {
		if a.Status != service.StatusActive || !a.Schedulable {
			continue
		}
		for _, p := range platforms {
			if a.Platform == p {
				out = append(out, *a)
			}
		}
	}
	return out
}

func (r *xsciCompositeAvailRepo) ListModelAvailabilityCandidates(_ context.Context, _ *int64, platforms []string, _ bool) ([]service.Account, error) {
	return r.byPlatforms(platforms, true), nil
}

// ListAllWithFilters is the native-first membership lookup: bound accounts of
// one platform, whatever their status.
func (r *xsciCompositeAvailRepo) ListAllWithFilters(_ context.Context, platform, _, _, _ string, _ int64, _ string) ([]service.Account, error) {
	var out []service.Account
	for _, a := range r.accounts {
		if a.Platform == platform {
			out = append(out, *a)
		}
	}
	return out, nil
}

func (r *xsciCompositeAvailRepo) ListSchedulableByPlatform(_ context.Context, platform string) ([]service.Account, error) {
	return r.byPlatforms([]string{platform}, false), nil
}

func (r *xsciCompositeAvailRepo) ListSchedulableByGroupIDAndPlatform(_ context.Context, _ int64, platform string) ([]service.Account, error) {
	return r.byPlatforms([]string{platform}, false), nil
}

func (r *xsciCompositeAvailRepo) GetByID(_ context.Context, id int64) (*service.Account, error) {
	for _, a := range r.accounts {
		if a.ID == id {
			return a, nil
		}
	}
	return nil, service.ErrAccountNotFound
}

// xsciPlatformScopedSchedulerCache scopes the snapshot to the bucket's
// platform, as the real buckets are (loadAccountsFromDB: in mixed mode plus
// Antigravity in mixed scheduling); groupScopedSchedulerCache scopes to the
// group only, so a probe without a model would see the other side's accounts.
type xsciPlatformScopedSchedulerCache struct {
	*groupScopedSchedulerCache
}

func (c *xsciPlatformScopedSchedulerCache) GetSnapshot(ctx context.Context, bucket service.SchedulerBucket) ([]*service.Account, bool, error) {
	members, hit, err := c.groupScopedSchedulerCache.GetSnapshot(ctx, bucket)
	if err != nil || !hit {
		return members, hit, err
	}
	var out []*service.Account
	for _, a := range members {
		if a.Platform == bucket.Platform ||
			(bucket.Mode == service.SchedulerModeMixed && a.Platform == service.PlatformAntigravity && a.IsMixedSchedulingEnabled()) {
			out = append(out, a)
		}
	}
	return out, true, nil
}

func xsciCompositeClaude(id int64) *service.Account {
	return &service.Account{
		ID: id, Platform: service.PlatformAnthropic, Type: service.AccountTypeAPIKey,
		Status: service.StatusActive, Schedulable: true, Concurrency: 1,
		AccountGroups: []service.AccountGroup{{AccountID: id, GroupID: xsciCompositeGroupID}},
	}
}

func xsciCompositeSeat(id int64) *service.Account {
	a := xsciOAISeat(id)
	a.AccountGroups = []service.AccountGroup{{AccountID: id, GroupID: xsciCompositeGroupID}}
	return a
}

func xsciCompositeAvailability(t *testing.T, model string, accounts ...*service.Account) (int, map[string]any) {
	t.Helper()
	return xsciCompositeAvailabilityWithRoutes(t, nil, model, accounts...)
}

// xsciCompositeAvailabilityWithRoutes is xsciCompositeAvailability for a
// group with composite routes (P198 T8: fallback routes).
func xsciCompositeAvailabilityWithRoutes(t *testing.T, routes []service.CompositeModelRoute, model string, accounts ...*service.Account) (int, map[string]any) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{RunMode: config.RunModeSimple}
	repo := &xsciCompositeAvailRepo{accounts: accounts}
	group := &service.Group{
		ID: xsciCompositeGroupID, Hydrated: true, Platform: service.PlatformComposite, Status: service.StatusActive,
		AllowMessagesDispatch:       true,
		MessagesDispatchModelConfig: service.OpenAIMessagesDispatchModelConfig{OpusMappedModel: "gpt-6.1"},
	}
	var routeRepo service.CompositeModelRouteRepository
	if len(routes) > 0 {
		routeRepo = xsciCompositeRouteRepo{routes: routes}
	}
	resolver := service.NewCompositeRouteResolver(routeRepo)
	schedulerCache := &xsciPlatformScopedSchedulerCache{&groupScopedSchedulerCache{fakeSchedulerCache: &fakeSchedulerCache{accounts: accounts}}}
	gatewayService := service.NewGatewayService(
		repo, &groupMapRepo{fakeGroupRepo: &fakeGroupRepo{}, groups: map[int64]*service.Group{group.ID: group}},
		nil, nil, nil, nil, nil, nil, cfg,
		service.NewSchedulerSnapshotService(schedulerCache, nil, nil, nil, nil),
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, resolver, nil, nil,
	)
	openAIService := service.NewOpenAIGatewayService(repo, nil, nil, nil, nil, nil, nil, cfg, nil, nil,
		nil, nil, nil, nil, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
	h := &GatewayHandler{gatewayService: gatewayService, openAIGatewayService: openAIService, cfg: cfg}
	groupID := group.ID
	apiKey := &service.APIKey{ID: 9471, UserID: 9472, GroupID: &groupID, Group: group, Status: service.StatusActive, User: &service.User{ID: 9472, Concurrency: 10}}

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	path := "/v1/sub2api/availability"
	if model != "" {
		path += "?model=" + model
	}
	c.Request = httptest.NewRequest(http.MethodGet, path, nil).WithContext(context.WithValue(context.Background(), ctxkey.Group, group))
	c.Set(string(middleware.ContextKeyAPIKey), apiKey)
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: apiKey.UserID, Concurrency: 10})

	h.KeyAvailability(c)
	if recorder.Code != http.StatusOK {
		return recorder.Code, nil
	}
	return recorder.Code, decodeAvailability(t, recorder)
}

func TestXSciCompositeAvailability_ClaudeModelOnClaudeAccounts(t *testing.T) {
	_, body := xsciCompositeAvailability(t, "claude-opus-5", xsciCompositeClaude(9480), xsciCompositeSeat(9481))
	require.Equal(t, map[string]any{"available": true}, body)
}

// Native first: a throttled Claude pool is answered as such, never by the GPT
// seat next to it.
func TestXSciCompositeAvailability_ThrottledClaudeIsNotSwitchedToGPT(t *testing.T) {
	claude := xsciCompositeClaude(9480)
	claude.RateLimitResetAt = availabilityTimePtr(time.Now().Add(20 * time.Minute))
	_, body := xsciCompositeAvailability(t, "claude-opus-5", claude, xsciCompositeSeat(9481))
	require.Equal(t, false, body["available"])
	require.Equal(t, "no_available_accounts", body["code"])
	require.InDelta(t, 1200, body["retry_after_s"], 2, "the Claude account's reset, not the seat")
}

func TestXSciCompositeAvailability_ClaudeModelWithoutClaudeAccountsIsMappedToGPT(t *testing.T) {
	_, body := xsciCompositeAvailability(t, "claude-opus-5", xsciCompositeSeat(9481))
	require.Equal(t, map[string]any{"available": true}, body)

	seat := xsciCompositeSeat(9481)
	seat.RateLimitResetAt = availabilityTimePtr(time.Now().Add(15 * time.Minute))
	_, body = xsciCompositeAvailability(t, "claude-opus-5", seat)
	require.Equal(t, "no_available_accounts", body["code"])
	require.InDelta(t, 900, body["retry_after_s"], 2, "the seat that serves the mapped model")
}

func TestXSciCompositeAvailability_GPTModel(t *testing.T) {
	_, body := xsciCompositeAvailability(t, "gpt-6.1", xsciCompositeClaude(9480), xsciCompositeSeat(9481))
	require.Equal(t, map[string]any{"available": true}, body)
}

// A probe without a model: xsci_composite_no_model_availability_test.go
// (P198 T10; a 400 until then).
func TestXSciCompositeAvailability_UnknownModel(t *testing.T) {
	_, body := xsciCompositeAvailability(t, "mystery-model", xsciCompositeClaude(9480))
	require.Equal(t, map[string]any{"available": false, "code": "model_unsupported"}, body)
}
