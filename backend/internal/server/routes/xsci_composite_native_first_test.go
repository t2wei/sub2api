package routes

// [OXSCI] P198 T4 (T2 Q3): the composite-route step routes a Claude model
// native first: to the group's Claude accounts when it has any, else — with
// Messages dispatch on — to its OpenAI accounts through the dispatch mapping.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/handler"
	servermiddleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func xsciNativeFirstPlatform(t *testing.T, path string, dispatch, hasClaude bool, model string) string {
	t.Helper()
	gin.SetMode(gin.TestMode)
	resolver := service.NewCompositeRouteResolver(nil)
	resolver.SetPlatformMembership(func(context.Context, int64, []string) (bool, error) { return hasClaude, nil })
	groupID := int64(42)
	group := &service.Group{
		ID: groupID, Platform: service.PlatformComposite, AllowMessagesDispatch: dispatch,
		MessagesDispatchModelConfig: service.OpenAIMessagesDispatchModelConfig{OpusMappedModel: "gpt-6.1"},
	}
	router := gin.New()
	router.Use(gin.HandlerFunc(servermiddleware.APIKeyAuthMiddleware(func(c *gin.Context) {
		c.Set(string(servermiddleware.ContextKeyAPIKey), &service.APIKey{GroupID: &groupID, Group: group})
		c.Next()
	})))
	router.Use(compositeTargetPlatformMiddleware(resolver))
	var platform string
	router.POST(path, func(c *gin.Context) {
		platform = getGroupPlatform(c) // what the /v1/messages route dispatches on
		c.Status(http.StatusNoContent)
	})
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"`+model+`"}`))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(httptest.NewRecorder(), req)
	return platform
}

func TestXSciCompositeNativeFirst(t *testing.T) {
	cases := []struct {
		name      string
		path      string
		dispatch  bool
		hasClaude bool
		model     string
		want      string
	}{
		{"Claude accounts: Claude model stays native", "/v1/messages", true, true, "claude-opus-5", service.PlatformAnthropic},
		{"no Claude accounts, dispatch on: mapped to the OpenAI accounts", "/v1/messages", true, false, "claude-opus-5", service.PlatformOpenAI},
		{"same for count_tokens", "/v1/messages/count_tokens", true, false, "claude-opus-5", service.PlatformOpenAI},
		{"no Claude accounts, dispatch off: today's behaviour", "/v1/messages", false, false, "claude-opus-5", service.PlatformAnthropic},
		{"Responses endpoint is not the Messages translation", "/v1/responses", true, false, "claude-opus-5", service.PlatformAnthropic},
		{"GPT model unaffected", "/v1/messages", true, true, "gpt-6.1", service.PlatformOpenAI},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, xsciNativeFirstPlatform(t, tc.path, tc.dispatch, tc.hasClaude, tc.model))
		})
	}
}

// On /v1/messages the composite step's own rejections are contract gateway
// answers (P160 T9 envelope + error.code), not the bare OpenAI-style body.
func TestXSciCompositeRouteRejectionsFollowTheContract(t *testing.T) {
	gin.SetMode(gin.TestMode)
	resolver := service.NewCompositeRouteResolver(nil)
	resolver.SetModelOwnershipResolver(func(context.Context, int64, string) (service.CompositeModelOwnership, error) {
		return service.CompositeModelOwnership{Ambiguous: true, OpenAIGatewayOAuthClaimed: true}, nil
	})
	router := gin.New()
	router.Use(handler.XSciClientErrorContract())
	router.Use(gin.HandlerFunc(servermiddleware.APIKeyAuthMiddleware(func(c *gin.Context) {
		groupID := int64(8)
		c.Set(string(servermiddleware.ContextKeyAPIKey), &service.APIKey{
			GroupID: &groupID,
			Group:   &service.Group{ID: groupID, Platform: service.PlatformComposite},
		})
		c.Next()
	})))
	router.Use(compositeTargetPlatformMiddleware(resolver))
	router.POST("/v1/messages", func(c *gin.Context) { c.Status(http.StatusNoContent) })

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"gpt-6-astra"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusBadRequest, w.Code)
	body := w.Body.String()
	require.Equal(t, "error", gjson.Get(body, "type").String(), body)
	require.Equal(t, "invalid_request_error", gjson.Get(body, "error.type").String(), body)
	require.Equal(t, "gateway_error", gjson.Get(body, "error.code").String(), body)
	require.Contains(t, gjson.Get(body, "error.message").String(), "explicit composite route")
}

// A model that resolves to no platform is answered on /v1/messages as the
// contract says (§11), also since v0.2.29 rejects it in the composite step.
func TestXSciCompositeUnresolvedModelFollowsTheContract(t *testing.T) {
	gin.SetMode(gin.TestMode)
	resolver := service.NewCompositeRouteResolver(nil)
	router := gin.New()
	router.Use(handler.XSciClientErrorContract())
	router.Use(gin.HandlerFunc(servermiddleware.APIKeyAuthMiddleware(func(c *gin.Context) {
		groupID := int64(8)
		c.Set(string(servermiddleware.ContextKeyAPIKey), &service.APIKey{
			GroupID: &groupID,
			Group:   &service.Group{ID: groupID, Platform: service.PlatformComposite},
		})
		c.Next()
	})))
	router.Use(compositeTargetPlatformMiddleware(resolver))
	reached := false
	router.POST("/v1/messages", func(c *gin.Context) { reached = true; c.Status(http.StatusNoContent) })

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"mystery-model-1"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	require.False(t, reached)
	require.Equal(t, http.StatusBadRequest, w.Code)
	body := w.Body.String()
	require.Equal(t, "error", gjson.Get(body, "type").String(), body)
	require.Equal(t, "invalid_request_error", gjson.Get(body, "error.type").String(), body)
	require.Equal(t, "gateway_error", gjson.Get(body, "error.code").String(), body)
	require.Equal(t, "Model is not supported by composite groups", gjson.Get(body, "error.message").String(), body)
}
