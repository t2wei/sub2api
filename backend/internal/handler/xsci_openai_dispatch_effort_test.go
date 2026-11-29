//go:build unit

package handler

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// [OXSCI] P198 T9 (candidate 1, option B): a Claude model that the group's
// Messages dispatch mapping sends to GPT-6.2 with thinking disabled (Claude
// Code's side queries) gets effort low instead of a 400; a request that names
// the GPT model keeps E-OAI-REQ-MODEL-RULE.

func oceThinkingDisabledBody(model string) string {
	return `{"model":"` + model + `","max_tokens":64,"thinking":{"type":"disabled"},"messages":[{"role":"user","content":"hi"}],"stream":true}`
}

func TestXSciDispatchMappedClaudeThinkingDisabled(t *testing.T) {
	for _, composite := range []bool{false, true} {
		for _, tc := range []struct{ requested, model, effort string }{
			{"claude-opus-4-6", "gpt-6.2-astra", "low"},
			{"claude-sonnet-4-5-20250929", "gpt-6.2-sol", "low"},
			{"claude-haiku-4-5-20251001", "gpt-6-luna", "none"},
		} {
			e := newOCEEnv()
			e.composite = composite // a composite group without Claude accounts
			e.reply(oceReply{status: 200, body: oceSSE(oceCreated, oceText, oceCompleted)})

			rec := e.do(t, oceThinkingDisabledBody(tc.requested))

			require.Equal(t, http.StatusOK, rec.Code, "composite=%v %s: %s", composite, tc.requested, rec.Body.String())
			require.Equal(t, []string{tc.model}, e.upstream.models, "the group's default family mapping")
			require.Equal(t, []string{tc.effort}, e.upstream.efforts, "composite=%v %s", composite, tc.requested)
			require.Contains(t, rec.Body.String(), `"model":"`+tc.requested+`"`)
		}
	}
}

func TestXSciDirectGPT62ThinkingDisabledKeepsModelRule(t *testing.T) {
	e := newOCEEnv()
	e.reply(oceReply{status: 200, body: oceSSE(oceCreated, oceText, oceCompleted)})

	rec := e.do(t, oceThinkingDisabledBody("gpt-6.2-sol"))

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), `"code":"model_parameters_unsupported"`)
	require.Contains(t, rec.Body.String(), `gpt-6.2-sol does not support reasoning effort \"none\"`)
	require.Zero(t, e.upstream.calls, "rejected before sending")
}
