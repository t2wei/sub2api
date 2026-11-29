package service

// [OXSCI] P198 T8 (T8 Q6): fallback composite routes, native first in both
// directions.

import (
	"context"
	"errors"
	"testing"
	"time"

	gocache "github.com/patrickmn/go-cache"
	"github.com/stretchr/testify/require"
)

// xsciPlatformMembershipStub answers membership from the platforms the group
// has accounts of, and records each lookup.
type xsciPlatformMembershipStub struct {
	has    map[string]bool
	err    error
	lookup [][]string
}

func (m *xsciPlatformMembershipStub) fn(_ context.Context, _ int64, platforms []string) (bool, error) {
	m.lookup = append(m.lookup, platforms)
	if m.err != nil {
		return false, m.err
	}
	for _, p := range platforms {
		if m.has[p] {
			return true, nil
		}
	}
	return false, nil
}

func xsciFallbackResolver(m *xsciPlatformMembershipStub, routes ...CompositeModelRoute) *CompositeRouteResolver {
	r := NewCompositeRouteResolver(xsciRouteRepo{routes: routes})
	r.SetPlatformMembership(m.fn)
	return r
}

// The two routes of T8 Q6.
var (
	xsciGPTToClaudeFallback = CompositeModelRoute{
		ID: 11, GroupID: 77, PublicModel: "gpt-6.1-sol", MatchType: CompositeRouteMatchExact,
		TargetPlatform: PlatformAnthropic, UpstreamModel: "claude-opus-5-5",
		Endpoint: CompositeRouteEndpointAny, Priority: 100, Enabled: true, Fallback: true,
	}
	xsciClaudeToGPTFallback = CompositeModelRoute{
		ID: 12, GroupID: 77, PublicModel: "claude-opus-", MatchType: CompositeRouteMatchPrefix,
		TargetPlatform: PlatformOpenAI, UpstreamModel: "gpt-6.1-sol",
		Endpoint: CompositeRouteEndpointAny, Priority: 100, Enabled: true, Fallback: true,
	}
)

var xsciAllRouteEndpoints = []string{
	CompositeRouteEndpointMessages,
	CompositeRouteEndpointCountTokens,
	CompositeRouteEndpointResponses,
	CompositeRouteEndpointChatCompletions,
}

func TestXSciFallbackRoute_GPTToClaude(t *testing.T) {
	ctx := context.Background()
	for _, endpoint := range xsciAllRouteEndpoints {
		t.Run(endpoint, func(t *testing.T) {
			// No OpenAI account in the group: the fallback route applies.
			m := &xsciPlatformMembershipStub{has: map[string]bool{PlatformAnthropic: true}}
			d, err := xsciFallbackResolver(m, xsciGPTToClaudeFallback, xsciClaudeToGPTFallback).XSciResolveForGroup(ctx, xsciCompositeGroup(true), "gpt-6.1-sol", endpoint)
			require.NoError(t, err)
			require.True(t, d.Matched)
			require.Equal(t, CompositeRouteSourceExplicit, d.Source)
			require.Equal(t, PlatformAnthropic, d.TargetPlatform)
			require.Equal(t, "claude-opus-5-5", d.UpstreamModel)
			require.NotNil(t, d.Route)
			require.True(t, d.Route.Fallback)
			require.Equal(t, [][]string{{PlatformOpenAI}}, m.lookup, "the model's own platform is openai")

			// An OpenAI account in the group: the fallback route is skipped.
			m = &xsciPlatformMembershipStub{has: map[string]bool{PlatformAnthropic: true, PlatformOpenAI: true}}
			d, err = xsciFallbackResolver(m, xsciGPTToClaudeFallback, xsciClaudeToGPTFallback).XSciResolveForGroup(ctx, xsciCompositeGroup(true), "gpt-6.1-sol", endpoint)
			require.NoError(t, err)
			require.True(t, d.Matched)
			require.Equal(t, CompositeRouteSourceDetector, d.Source)
			require.Equal(t, PlatformOpenAI, d.TargetPlatform)
			require.Equal(t, "gpt-6.1-sol", d.UpstreamModel)
		})
	}
}

func TestXSciFallbackRoute_ClaudeToGPT(t *testing.T) {
	ctx := context.Background()
	for _, endpoint := range xsciAllRouteEndpoints {
		t.Run(endpoint, func(t *testing.T) {
			// No Claude account in the group: the fallback route applies, ahead
			// of the Messages dispatch mapping.
			m := &xsciPlatformMembershipStub{has: map[string]bool{PlatformOpenAI: true}}
			d, err := xsciFallbackResolver(m, xsciGPTToClaudeFallback, xsciClaudeToGPTFallback).XSciResolveForGroup(ctx, xsciCompositeGroup(true), "claude-opus-5-5", endpoint)
			require.NoError(t, err)
			require.True(t, d.Matched)
			require.Equal(t, CompositeRouteSourceExplicit, d.Source)
			require.Equal(t, PlatformOpenAI, d.TargetPlatform)
			require.Equal(t, "gpt-6.1-sol", d.UpstreamModel)
			require.Equal(t, [][]string{xsciNativeClaudePlatforms}, m.lookup, "the model's own platform is anthropic (and mixed Antigravity)")

			// Claude accounts in the group: skipped; the model stays native.
			m = &xsciPlatformMembershipStub{has: map[string]bool{PlatformAnthropic: true, PlatformOpenAI: true}}
			d, err = xsciFallbackResolver(m, xsciGPTToClaudeFallback, xsciClaudeToGPTFallback).XSciResolveForGroup(ctx, xsciCompositeGroup(true), "claude-opus-5-5", endpoint)
			require.NoError(t, err)
			require.True(t, d.Matched)
			require.Equal(t, PlatformAnthropic, d.TargetPlatform)
			require.Equal(t, "claude-opus-5-5", d.UpstreamModel)
			require.NotEqual(t, CompositeRouteSourceMessagesDispatch, d.Source)
		})
	}
}

// Without a fallback route, a Claude model in a group without Claude accounts
// still takes the Messages dispatch mapping (T4), and a GPT model in a group
// without OpenAI accounts resolves to openai as before (and fails there).
func TestXSciFallbackRoute_AbsentKeepsTodaysBehaviour(t *testing.T) {
	ctx := context.Background()
	onlyGPT := &xsciPlatformMembershipStub{has: map[string]bool{PlatformOpenAI: true}}
	d, err := xsciFallbackResolver(onlyGPT).XSciResolveForGroup(ctx, xsciCompositeGroup(true), "claude-opus-5", CompositeRouteEndpointMessages)
	require.NoError(t, err)
	require.Equal(t, CompositeRouteSourceMessagesDispatch, d.Source)
	require.Equal(t, PlatformOpenAI, d.TargetPlatform)

	onlyClaude := &xsciPlatformMembershipStub{has: map[string]bool{PlatformAnthropic: true}}
	d, err = xsciFallbackResolver(onlyClaude).XSciResolveForGroup(ctx, xsciCompositeGroup(true), "gpt-6.1-sol", CompositeRouteEndpointMessages)
	require.NoError(t, err)
	require.Equal(t, CompositeRouteSourceDetector, d.Source)
	require.Equal(t, PlatformOpenAI, d.TargetPlatform, "no fallback route: the GPT model is not sent to Claude")
}

// A route not marked fallback wins as before, whatever accounts the group
// has; membership is not even looked up.
func TestXSciFallbackRoute_UnmarkedRoutesStillAlwaysWin(t *testing.T) {
	route := xsciGPTToClaudeFallback
	route.Fallback = false
	m := &xsciPlatformMembershipStub{has: map[string]bool{PlatformOpenAI: true, PlatformAnthropic: true}}
	d, err := xsciFallbackResolver(m, route).XSciResolveForGroup(context.Background(), xsciCompositeGroup(true), "gpt-6.1-sol", CompositeRouteEndpointMessages)
	require.NoError(t, err)
	require.Equal(t, CompositeRouteSourceExplicit, d.Source)
	require.Equal(t, PlatformAnthropic, d.TargetPlatform)
	require.Equal(t, "claude-opus-5-5", d.UpstreamModel)
	require.Empty(t, m.lookup)
}

// A skipped fallback route gives way to the next matching route that is not
// a fallback, before account ownership and the detector.
func TestXSciFallbackRoute_SkippedFallsThroughToNextRoute(t *testing.T) {
	plain := CompositeModelRoute{
		ID: 13, GroupID: 77, PublicModel: "gpt-6", MatchType: CompositeRouteMatchPrefix,
		TargetPlatform: PlatformOpenAI, UpstreamModel: "gpt-6.1",
		Endpoint: CompositeRouteEndpointAny, Priority: 100, Enabled: true,
	}
	otherFallback := CompositeModelRoute{
		ID: 14, GroupID: 77, PublicModel: "gpt-6.1", MatchType: CompositeRouteMatchPrefix,
		TargetPlatform: PlatformGemini, UpstreamModel: "gemini-3-pro",
		Endpoint: CompositeRouteEndpointAny, Priority: 1, Enabled: true, Fallback: true,
	}
	m := &xsciPlatformMembershipStub{has: map[string]bool{PlatformOpenAI: true}}
	d, err := xsciFallbackResolver(m, xsciGPTToClaudeFallback, otherFallback, plain).Resolve(context.Background(), 77, "gpt-6.1-sol", CompositeRouteEndpointResponses)
	require.NoError(t, err)
	require.Equal(t, CompositeRouteSourceExplicit, d.Source)
	require.Equal(t, int64(13), d.Route.ID, "every fallback is skipped, the plain prefix route applies")
	require.Equal(t, "gpt-6.1", d.UpstreamModel)
	require.Len(t, m.lookup, 1, "one lookup per resolution")

	ownership := xsciFallbackResolver(&xsciPlatformMembershipStub{has: map[string]bool{PlatformOpenAI: true}}, xsciGPTToClaudeFallback)
	ownership.SetModelOwnershipResolver(func(context.Context, int64, string) (CompositeModelOwnership, error) {
		return CompositeModelOwnership{Matched: true, TargetPlatform: PlatformOpenAI}, nil
	})
	d, err = ownership.Resolve(context.Background(), 77, "gpt-6.1-sol", CompositeRouteEndpointResponses)
	require.NoError(t, err)
	require.Equal(t, CompositeRouteSourceAccount, d.Source, "then account ownership")
}

// Membership, not availability: an own-platform account in error, disabled
// or switched off by hand still counts, so the fallback route stays off.
func TestXSciFallbackRoute_BrokenNativeAccountsStillCount(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		account Account
		model   string
		route   CompositeModelRoute
	}{
		{"OpenAI account in error", Account{ID: 1, Platform: PlatformOpenAI, Status: StatusError, Schedulable: true}, "gpt-6.1-sol", xsciGPTToClaudeFallback},
		{"OpenAI account disabled", Account{ID: 1, Platform: PlatformOpenAI, Status: StatusDisabled}, "gpt-6.1-sol", xsciGPTToClaudeFallback},
		{"OpenAI account switched off", Account{ID: 1, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: false}, "gpt-6.1-sol", xsciGPTToClaudeFallback},
		{"Claude account in error", Account{ID: 1, Platform: PlatformAnthropic, Status: StatusError, Schedulable: true}, "claude-opus-5-5", xsciClaudeToGPTFallback},
		{"Claude account disabled", Account{ID: 1, Platform: PlatformAnthropic, Status: StatusDisabled}, "claude-opus-5-5", xsciClaudeToGPTFallback},
		{"Bedrock account switched off", Account{ID: 1, Platform: PlatformAnthropic, Type: AccountTypeBedrock, Status: StatusActive, Schedulable: false}, "claude-opus-5-5", xsciClaudeToGPTFallback},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolver := NewCompositeRouteResolver(xsciRouteRepo{routes: []CompositeModelRoute{tc.route}})
			svc := &GatewayService{accountRepo: &xsciMembershipRepo{accounts: []Account{tc.account}}, compositeResolver: resolver}
			resolver.SetPlatformMembership(svc.xsciCompositeHasPlatformAccounts)
			d, ok, err := svc.XSciResolveCompositeRoute(ctx, xsciCompositeGroup(true), tc.model, CompositeRouteEndpointMessages)
			require.NoError(t, err)
			require.True(t, ok)
			require.NotEqual(t, CompositeRouteSourceExplicit, d.Source, "the fallback route is off")
			require.Equal(t, tc.account.Platform, d.TargetPlatform, "the model stays on its own platform")
		})
	}

	// Antigravity counts for a Claude model only in mixed scheduling.
	for _, mixed := range []bool{false, true} {
		account := Account{ID: 1, Platform: PlatformAntigravity, Status: StatusActive, Schedulable: true}
		if mixed {
			account.Extra = map[string]any{"mixed_scheduling": true}
		}
		resolver := NewCompositeRouteResolver(xsciRouteRepo{routes: []CompositeModelRoute{xsciClaudeToGPTFallback}})
		svc := &GatewayService{accountRepo: &xsciMembershipRepo{accounts: []Account{account}}, compositeResolver: resolver}
		resolver.SetPlatformMembership(svc.xsciCompositeHasPlatformAccounts)
		d, _, err := svc.XSciResolveCompositeRoute(ctx, xsciCompositeGroup(true), "claude-opus-5-5", CompositeRouteEndpointMessages)
		require.NoError(t, err)
		require.Equal(t, !mixed, d.Source == CompositeRouteSourceExplicit, "mixed=%v", mixed)
	}
}

// The two directions look up different platforms; with the membership cache
// on they must not read each other's answer.
func TestXSciFallbackRoute_DirectionsDoNotShareTheMembershipCache(t *testing.T) {
	resolver := NewCompositeRouteResolver(xsciRouteRepo{routes: []CompositeModelRoute{xsciGPTToClaudeFallback, xsciClaudeToGPTFallback}})
	repo := &xsciMembershipRepo{accounts: []Account{{ID: 1, Platform: PlatformAnthropic, Status: StatusActive, Schedulable: true}}}
	svc := &GatewayService{accountRepo: repo, compositeResolver: resolver, modelsListCache: gocache.New(time.Minute, time.Minute), modelsListCacheTTL: time.Minute}
	resolver.SetPlatformMembership(svc.xsciCompositeHasPlatformAccounts)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		d, _, err := svc.XSciResolveCompositeRoute(ctx, xsciCompositeGroup(true), "claude-opus-5-5", CompositeRouteEndpointMessages)
		require.NoError(t, err)
		require.Equal(t, PlatformAnthropic, d.TargetPlatform)
		d, _, err = svc.XSciResolveCompositeRoute(ctx, xsciCompositeGroup(true), "gpt-6.1-sol", CompositeRouteEndpointMessages)
		require.NoError(t, err)
		require.Equal(t, PlatformAnthropic, d.TargetPlatform)
		require.Equal(t, "claude-opus-5-5", d.UpstreamModel)
	}
	callsAfterWarmup := repo.calls
	_, _, _ = svc.XSciResolveCompositeRoute(ctx, xsciCompositeGroup(true), "gpt-6.1-sol", CompositeRouteEndpointMessages)
	require.Equal(t, callsAfterWarmup, repo.calls, "cached")

	svc.InvalidateAvailableModelsCache(nil, "")
	_, _, _ = svc.XSciResolveCompositeRoute(ctx, xsciCompositeGroup(true), "gpt-6.1-sol", CompositeRouteEndpointMessages)
	require.Greater(t, repo.calls, callsAfterWarmup, "invalidated with the ownership cache")
}

// A model whose own platform cannot be told has nothing native to prefer: its
// fallback routes apply without a lookup.
func TestXSciFallbackRoute_UnknownModelAlwaysTakesIt(t *testing.T) {
	route := CompositeModelRoute{
		ID: 15, GroupID: 77, PublicModel: "house-model", MatchType: CompositeRouteMatchExact,
		TargetPlatform: PlatformOpenAI, UpstreamModel: "gpt-6.1-sol",
		Endpoint: CompositeRouteEndpointAny, Enabled: true, Fallback: true,
	}
	m := &xsciPlatformMembershipStub{has: map[string]bool{PlatformOpenAI: true, PlatformAnthropic: true}}
	d, err := xsciFallbackResolver(m, route).Resolve(context.Background(), 77, "house-model", CompositeRouteEndpointMessages)
	require.NoError(t, err)
	require.Equal(t, CompositeRouteSourceExplicit, d.Source)
	require.Equal(t, "gpt-6.1-sol", d.UpstreamModel)
	require.Empty(t, m.lookup)
}

// A failed or missing membership lookup keeps the model native.
func TestXSciFallbackRoute_LookupFailureKeepsNative(t *testing.T) {
	m := &xsciPlatformMembershipStub{err: errors.New("db down")}
	d, err := xsciFallbackResolver(m, xsciGPTToClaudeFallback).Resolve(context.Background(), 77, "gpt-6.1-sol", CompositeRouteEndpointMessages)
	require.NoError(t, err)
	require.Equal(t, PlatformOpenAI, d.TargetPlatform)
	require.Equal(t, CompositeRouteSourceDetector, d.Source)

	noLookup := NewCompositeRouteResolver(xsciRouteRepo{routes: []CompositeModelRoute{xsciGPTToClaudeFallback}})
	d, err = noLookup.Resolve(context.Background(), 77, "gpt-6.1-sol", CompositeRouteEndpointMessages)
	require.NoError(t, err)
	require.Equal(t, PlatformOpenAI, d.TargetPlatform)
}

// Pure openai and anthropic groups (the codex group included) never resolve
// composite routes, fallback or not.
func TestXSciFallbackRoute_PureGroupsUnchanged(t *testing.T) {
	resolver := NewCompositeRouteResolver(xsciRouteRepo{routes: []CompositeModelRoute{xsciGPTToClaudeFallback, xsciClaudeToGPTFallback}})
	svc := &GatewayService{accountRepo: &xsciMembershipRepo{}, compositeResolver: resolver}
	resolver.SetPlatformMembership(svc.xsciCompositeHasPlatformAccounts)
	for _, group := range []*Group{
		{ID: 1, Platform: PlatformOpenAI, AllowMessagesDispatch: true},
		{ID: 2, Platform: PlatformAnthropic},
	} {
		_, ok, err := svc.XSciResolveCompositeRoute(context.Background(), group, "gpt-6.1-sol", CompositeRouteEndpointResponses)
		require.NoError(t, err)
		require.False(t, ok, group.Platform)
	}
}

func TestXSciNativePlatforms(t *testing.T) {
	for model, want := range map[string][]string{
		"claude-opus-5-5":  {PlatformAnthropic, PlatformAntigravity},
		"gpt-6.1-sol":      {PlatformOpenAI},
		"gemini-3-pro":     {PlatformGemini, PlatformAntigravity},
		"deepseek-v4":      {PlatformDeepseek},
		"anthropic/claude": {PlatformAnthropic, PlatformAntigravity},
	} {
		got, ok := xsciNativePlatforms(model)
		require.True(t, ok, model)
		require.Equal(t, want, got, model)
	}
	_, ok := xsciNativePlatforms("house-model")
	require.False(t, ok)
}
