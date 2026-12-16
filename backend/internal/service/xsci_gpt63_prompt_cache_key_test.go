package service

// [OXSCI] P218 T38: /v1/messages traffic mapped to gpt-6.3-astra must carry
// the same prompt-cache identity as gpt-6.2-astra. Before upstream #9376 the
// compat injector did not know the 6.3 family, so 6.3 turns went upstream with
// no prompt_cache_key and no session id, and read almost nothing from cache.

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestXSciMessagesGPT63CarriesPromptCacheIdentityLikeGPT62(t *testing.T) {
	gin.SetMode(gin.TestMode)

	accounts := map[string]*Account{
		"apikey": {
			ID: 3801, Name: "openai-apikey", Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Concurrency: 1,
			Credentials: map[string]any{"api_key": "sk-test", "base_url": "https://api.openai.com/v1"},
		},
		"oauth": {
			ID: 3802, Name: "openai-oauth", Platform: PlatformOpenAI, Type: AccountTypeOAuth, Concurrency: 1,
			Credentials: map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
		},
	}
	bodies := [][]byte{
		[]byte(`{"model":"claude-sonnet-4-5","max_tokens":16,"system":"You are helpful.","messages":[{"role":"user","content":"Inspect the repository"}],"stream":false}`),
		[]byte(`{"model":"claude-sonnet-4-5","max_tokens":16,"system":"You are helpful.","messages":[{"role":"user","content":"Inspect the repository"},{"role":"assistant","content":"Done."},{"role":"user","content":"Run the tests"}],"stream":false}`),
	}

	for _, model := range []string{"gpt-6.3-astra", "gpt-6.2-astra"} {
		for kind, account := range accounts {
			model, kind, account := model, kind, account
			t.Run(model+"/"+kind, func(t *testing.T) {
				require.True(t, shouldAutoInjectPromptCacheKeyForCompat(model))

				upstream := &httpUpstreamRecorder{responses: []*http.Response{
					openAICompatSSECompletedResponse("resp_xsci_first", model),
					openAICompatSSECompletedResponse("resp_xsci_second", model),
				}}
				svc := &OpenAIGatewayService{
					httpUpstream: upstream,
					cfg:          &config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{Enabled: false}}},
				}
				for _, body := range bodies {
					c, _ := gin.CreateTestContext(httptest.NewRecorder())
					c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
					c.Request.Header.Set("Content-Type", "application/json")
					result, err := svc.ForwardAsAnthropic(context.Background(), c, account, body, "", model)
					require.NoError(t, err)
					require.NotNil(t, result)
				}

				require.Len(t, upstream.bodies, 2)
				require.Len(t, upstream.requests, 2)
				require.Equal(t, model, gjson.GetBytes(upstream.bodies[0], "model").String())

				// Both turns go out under one session id, so the upstream routes
				// the second turn to the cache the first one wrote.
				first, second := upstream.requests[0].Header.Get("session_id"), upstream.requests[1].Header.Get("session_id")
				require.NotEmpty(t, first)
				require.Equal(t, first, second)

				if account.Type == AccountTypeAPIKey {
					// API-key upstreams also read the key from the body.
					firstKey := gjson.GetBytes(upstream.bodies[0], "prompt_cache_key").String()
					require.NotEmpty(t, firstKey)
					require.Equal(t, firstKey, gjson.GetBytes(upstream.bodies[1], "prompt_cache_key").String())
				}
			})
		}
	}
}
