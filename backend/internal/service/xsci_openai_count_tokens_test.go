package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// [OXSCI] P206 T7: Bedrock answers POST /openai/v1/responses/input_tokens, an
// operation it does not have, with a 200 that carries no input_tokens.
func TestXSciCountTokensUpstreamWithoutInputTokensEstimatesLocally(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	body := []byte(`{"model":"gpt-6.2-sol","system":"You are helpful.","messages":[{"role":"user","content":"hello there, count these tokens"}],"tools":[{"name":"lookup","input_schema":{"type":"object"}}]}`)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"Output":{"__type":"com.amazon.coral.service#UnknownOperationException"},"Version":"1.0"}`)),
	}}
	svc := &OpenAIGatewayService{
		cfg:          &config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{Enabled: false}}},
		httpUpstream: upstream,
	}
	account := xsciTestBedrockAccount()
	account.Credentials["model_mapping"] = map[string]any{"gpt-6.2-sol": "global.openai.gpt-6.2-sol"}

	err := svc.ForwardCountTokensAsAnthropic(context.Background(), c, account, body, "")
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Greater(t, gjson.GetBytes(rec.Body.Bytes(), "input_tokens").Int(), int64(1))
	require.NotNil(t, upstream.lastReq)
	require.Equal(t, "https://bedrock-runtime.ap-southeast-1.amazonaws.com/openai/v1/responses/input_tokens", upstream.lastReq.URL.String())
	require.Equal(t, "global.openai.gpt-6.2-sol", gjson.GetBytes(upstream.lastBody, "model").String())
}
