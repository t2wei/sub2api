package service

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// [OXSCI] P198 T9 (candidate 1, option B)

func TestXSciRaiseRejectedReasoningEffort(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ model, effort, want string }{
		{"gpt-6.2-sol", "none", "low"},
		{"gpt-6.2-sol", "minimal", "low"},
		{"gpt-6.2-sol", "low", "low"},
		{"gpt-6.2-sol", "medium", "medium"},
		{"gpt-6.2-astra", "none", "low"},
		{"gpt-6.1-sol", "none", "low"},
		{"gpt-6.1-terra", "minimal", "low"},
		{"gpt-6.1-terra", "none", "none"},
		{"gpt-6-luna", "none", "none"},
		{"gpt-5.4", "none", "none"},
		{"gpt-6.2-sol", "bogus", "bogus"},
	} {
		require.Equal(t, tc.want, xsciRaiseRejectedReasoningEffort(tc.model, tc.effort), "%s %s", tc.model, tc.effort)
	}
}

func TestXSciDispatchMappedClaudeModel(t *testing.T) {
	t.Parallel()
	account := xsciTestAPIKeyAccount()
	require.True(t, xsciDispatchMappedClaudeModel(account, "claude-opus-4-6", "gpt-6.2-astra"))
	require.True(t, xsciDispatchMappedClaudeModel(nil, "Claude-Sonnet-4-5", "gpt-6.2-sol"))
	require.False(t, xsciDispatchMappedClaudeModel(account, "gpt-6.2-sol", "gpt-6.2-sol"), "a GPT model named directly")
	require.False(t, xsciDispatchMappedClaudeModel(account, "claude-opus-4-6", ""), "no dispatch mapping")

	mapped := xsciTestAPIKeyAccount()
	mapped.Credentials["model_mapping"] = map[string]any{"claude-opus-4-6": "gpt-6.2-astra"}
	require.False(t, xsciDispatchMappedClaudeModel(mapped, "claude-opus-4-6", "gpt-6.2-sol"), "the account's own mapping, not the dispatch mapping")
}

func xsciThinkingDisabledBody(model string) []byte {
	return []byte(`{"model":"` + model + `","max_tokens":64,"stream":false,"thinking":{"type":"disabled"},` +
		`"messages":[{"role":"user","content":"Write a 5-word title for this conversation."}]}`)
}

func TestXSciMessagesDispatchMappedClaudeRaisesRejectedEffort(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, requested, mapped, wantEffort string
	}{
		{"opus to gpt-6.2-astra", "claude-opus-4-6", "gpt-6.2-astra", "low"},
		{"sonnet to gpt-6.2-sol", "claude-sonnet-4-5-20250929", "gpt-6.2-sol", "low"},
		{"haiku to gpt-6-luna keeps none", "claude-haiku-4-5-20251001", "gpt-6-luna", "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, account := range []*Account{xsciTestAPIKeyAccount(), xsciTestSeatAccount()} {
				upstream := &httpUpstreamRecorder{resp: openAICompatSSECompletedResponse("resp_1", tc.mapped)}
				result, rec, err := xsciTestForwardAsAnthropic(t, xsciTestGatewayService(upstream), account, xsciThinkingDisabledBody(tc.requested), tc.mapped)
				require.NoError(t, err, account.Name)
				require.NotNil(t, result)
				require.Equal(t, 200, rec.Code)
				require.Len(t, upstream.bodies, 1)
				require.Equal(t, tc.mapped, gjson.GetBytes(upstream.bodies[0], "model").String(), account.Name)
				require.Equal(t, tc.wantEffort, gjson.GetBytes(upstream.bodies[0], "reasoning.effort").String(), account.Name)
				require.Equal(t, tc.wantEffort, *result.ReasoningEffort, "billed at the effort sent")
			}
		})
	}
}

func TestXSciMessagesDirectGPT62WithThinkingDisabledStillRejected(t *testing.T) {
	t.Parallel()
	// The caller named the GPT model itself: today's E-OAI-REQ-MODEL-RULE.
	upstream := &httpUpstreamRecorder{resp: openAICompatSSECompletedResponse("resp_never", "gpt-6.2-sol")}
	_, rec, err := xsciTestForwardAsAnthropic(t, xsciTestGatewayService(upstream), xsciTestAPIKeyAccount(), xsciThinkingDisabledBody("gpt-6.2-sol"), "")
	require.Error(t, err)
	require.Contains(t, err.Error(), `does not support reasoning effort "none"`)
	require.Equal(t, 400, rec.Code)
	require.Empty(t, upstream.requests, "rejected before sending")
}
