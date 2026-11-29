//go:build unit

package handler

// [OXSCI] P198 T8 (T8 Q6): the availability probe of a composite group
// resolves ?model= with the fallback routes as a request does, so oma-core's
// capacity gate sees what the request will get.

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

type xsciCompositeRouteRepo struct {
	service.CompositeModelRouteRepository
	routes []service.CompositeModelRoute
}

func (r xsciCompositeRouteRepo) ListByGroup(context.Context, int64, bool) ([]service.CompositeModelRoute, error) {
	return r.routes, nil
}

// The two routes of T8 Q6.
var xsciFallbackRoutes = []service.CompositeModelRoute{
	{
		ID: 1, GroupID: xsciCompositeGroupID, PublicModel: "gpt-6.1-sol", MatchType: service.CompositeRouteMatchExact,
		TargetPlatform: service.PlatformAnthropic, UpstreamModel: "claude-opus-5-5",
		Endpoint: service.CompositeRouteEndpointAny, Priority: 100, Enabled: true, Fallback: true,
	},
	{
		ID: 2, GroupID: xsciCompositeGroupID, PublicModel: "claude-opus-", MatchType: service.CompositeRouteMatchPrefix,
		TargetPlatform: service.PlatformOpenAI, UpstreamModel: "gpt-6.1-sol",
		Endpoint: service.CompositeRouteEndpointAny, Priority: 100, Enabled: true, Fallback: true,
	},
}

func TestXSciCompositeAvailability_GPTModelFallsBackToClaudeOnlyWithoutOpenAIAccounts(t *testing.T) {
	// Only Claude accounts: the GPT model is served by them.
	_, body := xsciCompositeAvailabilityWithRoutes(t, xsciFallbackRoutes, "gpt-6.1-sol", xsciCompositeClaude(9480))
	require.Equal(t, map[string]any{"available": true}, body)

	claude := xsciCompositeClaude(9480)
	claude.RateLimitResetAt = availabilityTimePtr(time.Now().Add(20 * time.Minute))
	_, body = xsciCompositeAvailabilityWithRoutes(t, xsciFallbackRoutes, "gpt-6.1-sol", claude)
	require.Equal(t, "no_available_accounts", body["code"])
	require.InDelta(t, 1200, body["retry_after_s"], 2, "the Claude account that serves the fallback")

	// A throttled seat of its own: answered as such, not by the Claude account.
	seat := xsciCompositeSeat(9481)
	seat.RateLimitResetAt = availabilityTimePtr(time.Now().Add(15 * time.Minute))
	_, body = xsciCompositeAvailabilityWithRoutes(t, xsciFallbackRoutes, "gpt-6.1-sol", xsciCompositeClaude(9480), seat)
	require.Equal(t, "no_available_accounts", body["code"])
	require.InDelta(t, 900, body["retry_after_s"], 2, "the seat, native first")

	// A disabled seat still counts as the model's own platform.
	disabled := xsciCompositeSeat(9481)
	disabled.Status = service.StatusDisabled
	_, body = xsciCompositeAvailabilityWithRoutes(t, xsciFallbackRoutes, "gpt-6.1-sol", xsciCompositeClaude(9480), disabled)
	require.Equal(t, map[string]any{"available": false, "code": "no_available_accounts"}, body, "no silent switch to Claude")
}

func TestXSciCompositeAvailability_ClaudeModelFallsBackToGPTOnlyWithoutClaudeAccounts(t *testing.T) {
	_, body := xsciCompositeAvailabilityWithRoutes(t, xsciFallbackRoutes, "claude-opus-5-5", xsciCompositeSeat(9481))
	require.Equal(t, map[string]any{"available": true}, body)

	// Claude accounts, throttled: answered as such, the seat is not used.
	claude := xsciCompositeClaude(9480)
	claude.RateLimitResetAt = availabilityTimePtr(time.Now().Add(20 * time.Minute))
	_, body = xsciCompositeAvailabilityWithRoutes(t, xsciFallbackRoutes, "claude-opus-5-5", claude, xsciCompositeSeat(9481))
	require.Equal(t, "no_available_accounts", body["code"])
	require.InDelta(t, 1200, body["retry_after_s"], 2)
}

// Without a fallback route a GPT model in a group with only Claude accounts
// is answered as today: no account of its own platform serves it.
func TestXSciCompositeAvailability_GPTModelWithoutFallbackRoute(t *testing.T) {
	_, withRoute := xsciCompositeAvailabilityWithRoutes(t, xsciFallbackRoutes, "gpt-6.1-sol", xsciCompositeClaude(9480))
	require.Equal(t, true, withRoute["available"])

	_, body := xsciCompositeAvailability(t, "gpt-6.1-sol", xsciCompositeClaude(9480))
	require.Equal(t, map[string]any{"available": false, "code": "no_available_accounts"}, body, "as before T8")
}
