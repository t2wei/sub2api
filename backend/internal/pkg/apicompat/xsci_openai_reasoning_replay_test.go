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

func xsciConvertItems(t *testing.T, req *AnthropicRequest, replay OpenAIReasoningIssuer) []map[string]any {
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
	items := xsciConvertItems(t, xsciReasoningReplayRequest("gpt-6.2-sol", " gAAAAB-gpt-reasoning\n"), OpenAIReasoningIssuerOpenAI)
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
	items := xsciConvertItems(t, xsciReasoningReplayRequest("grok-4.5", "gAAAAB-gpt-reasoning", xsciBedrockTestSignature), OpenAIReasoningIssuerNone)
	require.Len(t, items, 4)
	for _, item := range items {
		require.NotEqual(t, "reasoning", item["type"])
	}
}

func TestXSciReplayOpenAIReasoningNoTargetKeepsOtherSignatures(t *testing.T) {
	// Not an OpenAI account (Grok...): a signature that is not GPT reasoning
	// keeps the upstream handling, replayed as encrypted_content without a
	// summary; GPT's blobs from either issuer are skipped.
	items := xsciConvertItems(t, xsciReasoningReplayRequest("grok-4.5", "EqQBCkgIClaude-signature", "", "gAAAAB-gpt-reasoning", xsciBedrockTestSignature), OpenAIReasoningIssuerNone)
	reasoning := xsciReasoningItems(items)
	require.Len(t, reasoning, 1)
	require.Equal(t, "EqQBCkgIClaude-signature", reasoning[0]["encrypted_content"])
	require.NotContains(t, reasoning[0], "summary")
}

// [OXSCI] P206 T7: an OpenAI account gets back only the reasoning its issuer
// wrote, always with a summary. Bedrock answers a reasoning item without one
// with 400 "Invalid 'input': value did not match any expected variant", and
// neither OpenAI nor Bedrock can read the other's blobs or a Claude signature.

const xsciBedrockTestSignature = "rsn_eyJhbGciOiJFUzI1NiJ9.bedrock-gpt-reasoning.sig"

func xsciReasoningItems(items []map[string]any) []map[string]any {
	var reasoning []map[string]any
	for _, item := range items {
		if item["type"] == "reasoning" {
			reasoning = append(reasoning, item)
		}
	}
	return reasoning
}

func TestXSciReplayOpenAIReasoningOnlyTheTargetIssuers(t *testing.T) {
	signatures := []string{"EqQBCkgIClaude-signature", "", "gAAAAB-gpt-reasoning", xsciBedrockTestSignature, "ccswitch-openai-reasoning-v1:{}"}
	for _, tc := range []struct {
		target OpenAIReasoningIssuer
		want   string
	}{
		{OpenAIReasoningIssuerOpenAI, "gAAAAB-gpt-reasoning"},
		{OpenAIReasoningIssuerBedrock, xsciBedrockTestSignature},
	} {
		t.Run(string(tc.target), func(t *testing.T) {
			items := xsciConvertItems(t, xsciReasoningReplayRequest("gpt-6.2-sol", signatures...), tc.target)
			reasoning := xsciReasoningItems(items)
			require.Len(t, reasoning, 1)
			require.Equal(t, tc.want, reasoning[0]["encrypted_content"])
			require.Equal(t, []any{}, reasoning[0]["summary"])
			require.NotContains(t, reasoning[0], "id")
			for _, item := range items {
				if item["type"] == "reasoning" {
					require.Contains(t, item, "summary", "an OpenAI account never gets a reasoning item without a summary")
				}
			}
		})
	}
}

func TestXSciReplayOpenAIReasoningSummarySurvivesInputRoundTrip(t *testing.T) {
	// Service code re-decodes the input into ResponsesInputItem (todo guard,
	// token estimate); the summary OpenAI requires must survive that.
	resp, err := AnthropicToResponsesWithOptions(xsciReasoningReplayRequest("gpt-6.2-sol", "gAAAAB-gpt-reasoning"), AnthropicToResponsesOptions{ReplayOpenAIReasoning: OpenAIReasoningIssuerOpenAI})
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
	require.True(t, IsOpenAIEncryptedReasoning(xsciBedrockTestSignature))
	require.False(t, IsOpenAIEncryptedReasoning("EqQBCkgI"))
	require.False(t, IsOpenAIEncryptedReasoning(""))
	require.Equal(t, OpenAIReasoningIssuerOpenAI, OpenAIReasoningIssuerOf(" gAAAAB123"))
	require.Equal(t, OpenAIReasoningIssuerBedrock, OpenAIReasoningIssuerOf(xsciBedrockTestSignature))
	require.Equal(t, OpenAIReasoningIssuerNone, OpenAIReasoningIssuerOf("EqQBCkgI"))
}
