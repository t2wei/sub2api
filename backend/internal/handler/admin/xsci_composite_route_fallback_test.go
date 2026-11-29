//go:build unit

package admin

// [OXSCI] P198 T8: the admin API reads and writes a composite route's
// fallback mark; omitted means false (PUT replaces the route).

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestXSciCompositeRouteRequest_Fallback(t *testing.T) {
	for body, want := range map[string]bool{
		`{"public_model":"gpt-6.1-sol","target_platform":"anthropic","upstream_model":"claude-opus-5-5","fallback":true}`:  true,
		`{"public_model":"gpt-6.1-sol","target_platform":"anthropic","upstream_model":"claude-opus-5-5","fallback":false}`: false,
		`{"public_model":"gpt-6.1-sol","target_platform":"anthropic","upstream_model":"claude-opus-5-5"}`:                  false,
	} {
		var req CompositeRouteRequest
		require.NoError(t, bindGroupPlatformJSON(t, &req, body))
		require.Equal(t, want, compositeRouteRequestToInput(req, true).Fallback, body)
	}
}
