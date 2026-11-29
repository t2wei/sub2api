package routes

// [OXSCI] P198 T8 (T8 Q6): the composite-route step applies a fallback route
// only while the group has no account of the model's own platform, on every
// endpoint, and then rewrites the request model as for any explicit route.

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	servermiddleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type xsciFallbackRouteRepo struct {
	service.CompositeModelRouteRepository
	routes []service.CompositeModelRoute
}

func (r xsciFallbackRouteRepo) ListByGroup(context.Context, int64, bool) ([]service.CompositeModelRoute, error) {
	return r.routes, nil
}

func xsciFallbackRoutePlatform(t *testing.T, path string, own map[string]bool, model string) (platform, sentModel string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	routes := []service.CompositeModelRoute{
		{ID: 1, PublicModel: "gpt-6.1-sol", MatchType: service.CompositeRouteMatchExact, TargetPlatform: service.PlatformAnthropic,
			UpstreamModel: "claude-opus-5-5", Endpoint: service.CompositeRouteEndpointAny, Enabled: true, Fallback: true},
		{ID: 2, PublicModel: "claude-opus-", MatchType: service.CompositeRouteMatchPrefix, TargetPlatform: service.PlatformOpenAI,
			UpstreamModel: "gpt-6.1-sol", Endpoint: service.CompositeRouteEndpointAny, Enabled: true, Fallback: true},
	}
	resolver := service.NewCompositeRouteResolver(xsciFallbackRouteRepo{routes: routes})
	resolver.SetPlatformMembership(func(_ context.Context, _ int64, platforms []string) (bool, error) {
		for _, p := range platforms {
			if own[p] {
				return true, nil
			}
		}
		return false, nil
	})
	groupID := int64(43)
	group := &service.Group{ID: groupID, Platform: service.PlatformComposite, AllowMessagesDispatch: true}
	router := gin.New()
	router.Use(gin.HandlerFunc(servermiddleware.APIKeyAuthMiddleware(func(c *gin.Context) {
		c.Set(string(servermiddleware.ContextKeyAPIKey), &service.APIKey{GroupID: &groupID, Group: group})
		c.Next()
	})))
	router.Use(compositeTargetPlatformMiddleware(resolver))
	router.POST(path, func(c *gin.Context) {
		platform = getGroupPlatform(c)
		body, _ := io.ReadAll(c.Request.Body)
		sentModel = gjson.GetBytes(body, "model").String()
		c.Status(http.StatusNoContent)
	})
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"`+model+`"}`))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(httptest.NewRecorder(), req)
	return platform, sentModel
}

func TestXSciCompositeFallbackRoute(t *testing.T) {
	onlyClaude := map[string]bool{service.PlatformAnthropic: true}
	onlyGPT := map[string]bool{service.PlatformOpenAI: true}
	both := map[string]bool{service.PlatformAnthropic: true, service.PlatformOpenAI: true}
	for _, path := range []string{"/v1/messages", "/v1/messages/count_tokens", "/v1/responses", "/v1/chat/completions"} {
		t.Run(path, func(t *testing.T) {
			platform, sent := xsciFallbackRoutePlatform(t, path, onlyClaude, "gpt-6.1-sol")
			require.Equal(t, service.PlatformAnthropic, platform, "GPT model, no OpenAI accounts: the fallback route")
			require.Equal(t, "claude-opus-5-5", sent)

			platform, sent = xsciFallbackRoutePlatform(t, path, both, "gpt-6.1-sol")
			require.Equal(t, service.PlatformOpenAI, platform, "GPT model, OpenAI accounts: native")
			require.Equal(t, "gpt-6.1-sol", sent)

			platform, sent = xsciFallbackRoutePlatform(t, path, onlyGPT, "claude-opus-5-5")
			require.Equal(t, service.PlatformOpenAI, platform, "Claude model, no Claude accounts: the fallback route")
			require.Equal(t, "gpt-6.1-sol", sent)

			platform, sent = xsciFallbackRoutePlatform(t, path, both, "claude-opus-5-5")
			require.Equal(t, service.PlatformAnthropic, platform, "Claude model, Claude accounts: native")
			require.Equal(t, "claude-opus-5-5", sent)
		})
	}
}
