package service

// [OXSCI] P198 T4 (T2 Q3): composite groups route Claude models native first.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type xsciMembershipStub struct {
	has   bool
	err   error
	calls int
}

func (m *xsciMembershipStub) lookup(_ context.Context, _ int64, platforms []string) (bool, error) {
	m.calls++
	return m.has, m.err
}

func xsciCompositeGroup(dispatch bool) *Group {
	return &Group{
		ID: 77, Platform: PlatformComposite, AllowMessagesDispatch: dispatch,
		MessagesDispatchModelConfig: OpenAIMessagesDispatchModelConfig{OpusMappedModel: "gpt-6.1"},
	}
}

func xsciResolver(m *xsciMembershipStub, routes ...CompositeModelRoute) *CompositeRouteResolver {
	r := NewCompositeRouteResolver(xsciRouteRepo{routes: routes})
	r.SetPlatformMembership(m.lookup)
	return r
}

type xsciRouteRepo struct {
	CompositeModelRouteRepository
	routes []CompositeModelRoute
}

func (r xsciRouteRepo) ListByGroup(context.Context, int64, bool) ([]CompositeModelRoute, error) {
	return r.routes, nil
}

func TestXSciNativeFirst_ClaudeAccountsKeepClaudeModelNative(t *testing.T) {
	m := &xsciMembershipStub{has: true}
	d, err := xsciResolver(m).XSciResolveForGroup(context.Background(), xsciCompositeGroup(true), "claude-opus-5", CompositeRouteEndpointMessages)
	require.NoError(t, err)
	require.True(t, d.Matched)
	require.Equal(t, PlatformAnthropic, d.TargetPlatform)
	require.Equal(t, CompositeRouteSourceDetector, d.Source)
	require.Equal(t, "claude-opus-5", d.UpstreamModel, "no mapping while the group has Claude accounts")
	require.Equal(t, 1, m.calls)
}

func TestXSciNativeFirst_NoClaudeAccountsMapsToGPT(t *testing.T) {
	for _, endpoint := range []string{CompositeRouteEndpointMessages, CompositeRouteEndpointCountTokens} {
		m := &xsciMembershipStub{has: false}
		group := xsciCompositeGroup(true)
		d, err := xsciResolver(m).XSciResolveForGroup(context.Background(), group, "claude-opus-5", endpoint)
		require.NoError(t, err)
		require.True(t, d.Matched)
		require.Equal(t, PlatformOpenAI, d.TargetPlatform, endpoint)
		require.Equal(t, CompositeRouteSourceMessagesDispatch, d.Source)
		require.Equal(t, "claude-opus-5", d.UpstreamModel, "the OpenAI handler maps it with the group's dispatch mapping")
		require.Equal(t, "gpt-6.1", group.ResolveMessagesDispatchModel(d.UpstreamModel))
	}
}

func TestXSciNativeFirst_LeavesEverythingElseAlone(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name     string
		group    *Group
		model    string
		endpoint string
		routes   []CompositeModelRoute
		err      error
		want     string
	}{
		{name: "dispatch off", group: xsciCompositeGroup(false), model: "claude-opus-5", endpoint: CompositeRouteEndpointMessages, want: PlatformAnthropic},
		{name: "GPT model", group: xsciCompositeGroup(true), model: "gpt-6.1", endpoint: CompositeRouteEndpointMessages, want: PlatformOpenAI},
		{name: "Responses endpoint", group: xsciCompositeGroup(true), model: "claude-opus-5", endpoint: CompositeRouteEndpointResponses, want: PlatformAnthropic},
		{name: "no mapping for the model", group: xsciCompositeGroup(true), model: "claude-3-x", endpoint: CompositeRouteEndpointMessages, want: PlatformAnthropic},
		{name: "explicit route wins", group: xsciCompositeGroup(true), model: "claude-opus-5", endpoint: CompositeRouteEndpointMessages,
			routes: []CompositeModelRoute{{ID: 1, GroupID: 77, PublicModel: "claude-opus-5", MatchType: CompositeRouteMatchExact, TargetPlatform: PlatformAnthropic, Endpoint: CompositeRouteEndpointAny, Enabled: true}},
			want:   PlatformAnthropic},
		{name: "membership lookup failed", group: xsciCompositeGroup(true), model: "claude-opus-5", endpoint: CompositeRouteEndpointMessages, err: errors.New("db down"), want: PlatformAnthropic},
		{name: "not a composite group", group: &Group{ID: 77, Platform: PlatformOpenAI, AllowMessagesDispatch: true}, model: "claude-opus-5", endpoint: CompositeRouteEndpointMessages, want: PlatformAnthropic},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := &xsciMembershipStub{has: false, err: tc.err}
			d, err := xsciResolver(m, tc.routes...).XSciResolveForGroup(ctx, tc.group, tc.model, tc.endpoint)
			require.NoError(t, err)
			require.True(t, d.Matched)
			require.Equal(t, tc.want, d.TargetPlatform)
			require.NotEqual(t, CompositeRouteSourceMessagesDispatch, d.Source)
		})
	}
}

// xsciMembershipRepo serves the accounts bound to a group by platform, with no
// status filter (ListAllWithFilters with status "").
type xsciMembershipRepo struct {
	AccountRepository
	accounts []Account
	calls    int
}

func (r *xsciMembershipRepo) ListAllWithFilters(_ context.Context, platform, _, status, _ string, _ int64, _ string) ([]Account, error) {
	r.calls++
	if status != "" {
		panic("membership must not filter by status")
	}
	var out []Account
	for _, a := range r.accounts {
		if a.Platform == platform {
			out = append(out, a)
		}
	}
	return out, nil
}

func TestXSciCompositeHasPlatformAccounts_IsMembershipNotAvailability(t *testing.T) {
	future := time.Now().Add(time.Hour)
	cases := []struct {
		name     string
		accounts []Account
		want     bool
	}{
		{"an active Claude account", []Account{{ID: 1, Platform: PlatformAnthropic, Status: StatusActive, Schedulable: true}}, true},
		{"a rate-limited, overloaded Claude account still counts", []Account{{ID: 1, Platform: PlatformAnthropic, Status: StatusActive, Schedulable: true, RateLimitResetAt: &future, OverloadUntil: &future, TempUnschedulableUntil: &future}}, true},
		{"a Bedrock account counts", []Account{{ID: 1, Platform: PlatformAnthropic, Type: AccountTypeBedrock, Status: StatusActive, Schedulable: true}}, true},
		{"Antigravity in mixed scheduling counts", []Account{{ID: 1, Platform: PlatformAntigravity, Status: StatusActive, Schedulable: true, Extra: map[string]any{"mixed_scheduling": true}}}, true},
		{"Antigravity alone does not", []Account{{ID: 1, Platform: PlatformAntigravity, Status: StatusActive, Schedulable: true}}, false},
		{"only OpenAI accounts", []Account{{ID: 1, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: true}}, false},
		{"a Claude account switched off by hand still counts", []Account{{ID: 1, Platform: PlatformAnthropic, Status: StatusActive, Schedulable: false}}, true},
		{"a Claude account in error still counts", []Account{{ID: 1, Platform: PlatformAnthropic, Status: StatusError, Schedulable: true}}, true},
		{"a disabled Claude account still counts", []Account{{ID: 1, Platform: PlatformAnthropic, Status: StatusDisabled}}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := &xsciMembershipRepo{accounts: tc.accounts}
			svc := &GatewayService{accountRepo: repo}
			has, err := svc.xsciCompositeHasPlatformAccounts(context.Background(), 77, xsciNativeClaudePlatforms)
			require.NoError(t, err)
			require.Equal(t, tc.want, has)
		})
	}
}

// P198 T10 #198: a probe without a model goes to the Claude side when Claude
// accounts are bound (membership, any status), else to the OpenAI side when
// OpenAI accounts are, else to the (empty) Claude side.
func TestXSciCompositeNoModelRoute_NativeFirst(t *testing.T) {
	seat := Account{ID: 2, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: true}
	cases := []struct {
		name     string
		accounts []Account
		want     string
	}{
		{"Claude and OpenAI accounts", []Account{{ID: 1, Platform: PlatformAnthropic, Status: StatusActive, Schedulable: true}, seat}, PlatformAnthropic},
		{"a Bedrock account", []Account{{ID: 1, Platform: PlatformAnthropic, Type: AccountTypeBedrock, Status: StatusActive, Schedulable: true}, seat}, PlatformAnthropic},
		{"a Claude account in error still holds the probe", []Account{{ID: 1, Platform: PlatformAnthropic, Status: StatusError}, seat}, PlatformAnthropic},
		{"Antigravity in mixed scheduling", []Account{{ID: 1, Platform: PlatformAntigravity, Status: StatusActive, Schedulable: true, Extra: map[string]any{"mixed_scheduling": true}}, seat}, PlatformAnthropic},
		{"Antigravity alone is not Claude", []Account{{ID: 1, Platform: PlatformAntigravity, Status: StatusActive, Schedulable: true}, seat}, PlatformOpenAI},
		{"only OpenAI accounts", []Account{seat}, PlatformOpenAI},
		{"an OpenAI account switched off by hand still counts", []Account{{ID: 2, Platform: PlatformOpenAI, Status: StatusDisabled}}, PlatformOpenAI},
		{"neither", nil, PlatformAnthropic},
		{"only accounts of another platform", []Account{{ID: 3, Platform: PlatformGemini, Status: StatusActive, Schedulable: true}}, PlatformAnthropic},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &GatewayService{accountRepo: &xsciMembershipRepo{accounts: tc.accounts}}
			d := svc.XSciCompositeNoModelRoute(context.Background(), xsciCompositeGroup(true))
			require.True(t, d.Matched)
			require.Equal(t, tc.want, d.TargetPlatform)
			require.Equal(t, int64(77), d.GroupID)
			require.Empty(t, d.UpstreamModel)
			require.Empty(t, d.PublicModel)
			require.Empty(t, d.Source)
		})
	}
}

type xsciFailingMembershipRepo struct{ AccountRepository }

func (xsciFailingMembershipRepo) ListAllWithFilters(context.Context, string, string, string, string, int64, string) ([]Account, error) {
	return nil, errors.New("db down")
}

// A failed lookup counts as having the accounts: the Claude side, as native
// first keeps the native route.
func TestXSciCompositeNoModelRoute_FailedLookupKeepsClaudeSide(t *testing.T) {
	svc := &GatewayService{accountRepo: xsciFailingMembershipRepo{}}
	d := svc.XSciCompositeNoModelRoute(context.Background(), xsciCompositeGroup(true))
	require.Equal(t, PlatformAnthropic, d.TargetPlatform)
}

func TestXSciResolveCompositeRoute(t *testing.T) {
	repo := &xsciMembershipRepo{accounts: []Account{{ID: 1, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: true}}}
	resolver := NewCompositeRouteResolver(nil)
	svc := &GatewayService{accountRepo: repo, compositeResolver: resolver}
	resolver.SetPlatformMembership(svc.xsciCompositeHasPlatformAccounts)

	d, ok, err := svc.XSciResolveCompositeRoute(context.Background(), xsciCompositeGroup(true), "claude-opus-5", CompositeRouteEndpointMessages)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, PlatformOpenAI, d.TargetPlatform)

	_, ok, _ = svc.XSciResolveCompositeRoute(context.Background(), &Group{ID: 1, Platform: PlatformAnthropic}, "claude-opus-5", CompositeRouteEndpointMessages)
	require.False(t, ok, "only composite groups resolve routes")

	d, _, err = svc.XSciResolveCompositeRoute(context.Background(), xsciCompositeGroup(true), "mystery-model", CompositeRouteEndpointMessages)
	require.NoError(t, err)
	require.False(t, d.Matched, "an unknown model resolves to no platform")
}
