package apicompat

import (
	"encoding/json"
	"strings"
)

// [OXSCI] P198 T9 (A1): GPT's reasoning across turns on the Messages
// translation.
//
// An OpenAI answer's reasoning item comes back to the Claude client as a
// thinking block whose signature is the item's encrypted_content, an OpenAI
// ciphertext that starts with "gAAAA". Upstream sub2api drops those signatures
// on the next request (the rule was written for Grok, which cannot decrypt
// them), so GPT started every turn of a tool loop without its earlier
// reasoning. When the target is an OpenAI account (a ChatGPT seat or an API
// key), the translation now sends them back the way Codex does: a reasoning
// item with encrypted_content and an empty summary, no id (store is false).
// Other targets still skip them, and signatures that are not OpenAI ciphertext
// keep the upstream handling.

const openAIEncryptedReasoningPrefix = "gAAAA"

// IsOpenAIEncryptedReasoning reports whether a thinking signature is an
// OpenAI encrypted reasoning blob.
func IsOpenAIEncryptedReasoning(signature string) bool {
	return strings.HasPrefix(strings.TrimSpace(signature), openAIEncryptedReasoningPrefix)
}

// openAIReasoningReplayItem returns the reasoning input item for an OpenAI
// signature when replay is on; ok is false for anything else.
func openAIReasoningReplayItem(signature string, replay bool) (ResponsesInputItem, bool) {
	signature = strings.TrimSpace(signature)
	if !replay || !IsOpenAIEncryptedReasoning(signature) {
		return ResponsesInputItem{}, false
	}
	return ResponsesInputItem{
		Type:             "reasoning",
		Summary:          json.RawMessage(`[]`),
		EncryptedContent: signature,
	}, true
}
