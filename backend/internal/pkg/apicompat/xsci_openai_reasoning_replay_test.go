package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// [OXSCI] P198 T9 (A1)

func xsciReasoningReplayRequest(model string, signatures ...string) *AnthropicRequest {
	blocks := make([]AnthropicContentBlock, 0, len(signatures)+2)
	for _, sig := range signatures {
		blocks = append(blocks, AnthropicContentBlock{Type: "thinking", Thinking: "plan", Signature: sig})
	}
	blocks = append(blocks,
		AnthropicContentBlock{Type: "text", Text: "Reading it."},
		AnthropicContentBlock{Type: "tool_use", ID: "call_1", Name: "Read", Input: json.RawMessage(`{"file_path":"a.go"}`)},
	)
	assistant, _ := json.Marshal(blocks)
	return &AnthropicRequest{
		Model:     model,
		MaxTokens: 1024,
		Messages: []AnthropicMessage{
			{Role: "user", Content: json.RawMessage(`"read a.go"`)},
			{Role: "assistant", Content: assistant},
			{Role: "user", Content: json.RawMessage(`[{"type":"tool_result","tool_use_id":"call_1","content":"package a"}]`)},
		},
	}
}

func xsciConvertItems(t *testing.T, req *AnthropicRequest, replay bool) []map[string]any {
	t.Helper()
	resp, err := AnthropicToResponsesWithOptions(req, AnthropicToResponsesOptions{
		MinOutputTokens:       DefaultMinMaxOutputTokens,
		ReplayOpenAIReasoning: replay,
	})
	require.NoError(t, err)
	require.Contains(t, resp.Include, "reasoning.encrypted_content")
	var items []map[string]any
	require.NoError(t, json.Unmarshal(resp.Input, &items))
	return items
}

func TestXSciReplayOpenAIReasoningSendsGPTSignatureBack(t *testing.T) {
	items := xsciConvertItems(t, xsciReasoningReplayRequest("gpt-6.2-sol", " gAAAAB-gpt-reasoning\n"), true)
	// user, reasoning, assistant text, function_call, function_call_output
	require.Len(t, items, 5)
	require.Equal(t, "reasoning", items[1]["type"])
	require.Equal(t, "gAAAAB-gpt-reasoning", items[1]["encrypted_content"])
	require.Equal(t, []any{}, items[1]["summary"])
	require.NotContains(t, items[1], "id")
	require.Equal(t, "assistant", items[2]["role"])
	require.Equal(t, "function_call", items[3]["type"])
}

func TestXSciReplayOpenAIReasoningOffStillSkipsGPTSignature(t *testing.T) {
	// Grok and every other target: the upstream rule stays.
	items := xsciConvertItems(t, xsciReasoningReplayRequest("grok-4.5", "gAAAAB-gpt-reasoning"), false)
	require.Len(t, items, 4)
	for _, item := range items {
		require.NotEqual(t, "reasoning", item["type"])
	}
}

func TestXSciReplayOpenAIReasoningKeepsOtherSignatures(t *testing.T) {
	// A signature that is not OpenAI ciphertext is handled as before in both
	// modes: replayed as encrypted_content, no summary added.
	for _, replay := range []bool{false, true} {
		items := xsciConvertItems(t, xsciReasoningReplayRequest("gpt-6.2-sol", "EqQBCkgIClaude-signature", "", "gAAAAB-gpt-reasoning"), replay)
		var reasoning []map[string]any
		for _, item := range items {
			if item["type"] == "reasoning" {
				reasoning = append(reasoning, item)
			}
		}
		if replay {
			require.Len(t, reasoning, 2)
			require.Equal(t, "EqQBCkgIClaude-signature", reasoning[0]["encrypted_content"])
			require.NotContains(t, reasoning[0], "summary")
			require.Equal(t, "gAAAAB-gpt-reasoning", reasoning[1]["encrypted_content"])
			require.Equal(t, []any{}, reasoning[1]["summary"])
		} else {
			require.Len(t, reasoning, 1)
			require.Equal(t, "EqQBCkgIClaude-signature", reasoning[0]["encrypted_content"])
			require.NotContains(t, reasoning[0], "summary")
		}
	}
}

func TestXSciReplayOpenAIReasoningSummarySurvivesInputRoundTrip(t *testing.T) {
	// Service code re-decodes the input into ResponsesInputItem (todo guard,
	// token estimate); the summary OpenAI requires must survive that.
	resp, err := AnthropicToResponsesWithOptions(xsciReasoningReplayRequest("gpt-6.2-sol", "gAAAAB-gpt-reasoning"), AnthropicToResponsesOptions{ReplayOpenAIReasoning: true})
	require.NoError(t, err)
	var items []ResponsesInputItem
	require.NoError(t, json.Unmarshal(resp.Input, &items))
	out, err := json.Marshal(items)
	require.NoError(t, err)
	var decoded []map[string]any
	require.NoError(t, json.Unmarshal(out, &decoded))
	require.Equal(t, []any{}, decoded[1]["summary"])
	require.Equal(t, "gAAAAB-gpt-reasoning", decoded[1]["encrypted_content"])
}

func TestXSciIsOpenAIEncryptedReasoning(t *testing.T) {
	require.True(t, IsOpenAIEncryptedReasoning("gAAAAB123"))
	require.True(t, IsOpenAIEncryptedReasoning("  gAAAAB123"))
	require.False(t, IsOpenAIEncryptedReasoning("EqQBCkgI"))
	require.False(t, IsOpenAIEncryptedReasoning(""))
}
