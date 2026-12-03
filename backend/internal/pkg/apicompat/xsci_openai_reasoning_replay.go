package apicompat

import (
	"encoding/json"
	"strings"
)

// [OXSCI] P198 T9 (A1): GPT's reasoning across turns on the Messages
// translation.
//
// An OpenAI answer's reasoning item comes back to the Claude client as a
// thinking block whose signature is the item's encrypted_content. Upstream
// sub2api drops OpenAI's signatures on the next request (the rule was written
// for Grok, which cannot decrypt them), so GPT started every turn of a tool
// loop without its earlier reasoning. When the target is an OpenAI account (a
// ChatGPT seat or an API key), the translation now sends them back the way
// Codex does: a reasoning item with encrypted_content and an empty summary, no
// id (store is false). Other targets still skip them.
//
// [OXSCI] P206 T7: who issued the blob matters. OpenAI (the API and ChatGPT)
// issues a Fernet token that starts with "gAAAA"; Amazon Bedrock issues its own
// AWS-signed token that starts with "rsn_". Each can only read its own, so an
// OpenAI account gets back only the reasoning its provider issued. A thinking
// signature from anyone else (another GPT provider, Claude, xAI) is skipped on
// an OpenAI account: it cannot be decrypted there, and a reasoning item
// without a summary is a malformed request to both OpenAI and Bedrock
// (Bedrock: 400 "Invalid 'input': value did not match any expected variant").

// OpenAIReasoningIssuer names who issued a GPT encrypted reasoning blob.
type OpenAIReasoningIssuer string

const (
	// OpenAIReasoningIssuerNone: not GPT reasoning; as a replay target, the
	// target is not an OpenAI account and takes no GPT reasoning back.
	OpenAIReasoningIssuerNone OpenAIReasoningIssuer = ""
	// OpenAIReasoningIssuerOpenAI: the OpenAI API or a ChatGPT seat.
	OpenAIReasoningIssuerOpenAI OpenAIReasoningIssuer = "openai"
	// OpenAIReasoningIssuerBedrock: GPT on Amazon Bedrock.
	OpenAIReasoningIssuerBedrock OpenAIReasoningIssuer = "bedrock"
)

const (
	openAIEncryptedReasoningPrefix  = "gAAAA"
	bedrockEncryptedReasoningPrefix = "rsn_"
)

// OpenAIReasoningIssuerOf reports who issued a thinking signature that is GPT
// encrypted reasoning; OpenAIReasoningIssuerNone for anything else.
func OpenAIReasoningIssuerOf(signature string) OpenAIReasoningIssuer {
	signature = strings.TrimSpace(signature)
	switch {
	case strings.HasPrefix(signature, openAIEncryptedReasoningPrefix):
		return OpenAIReasoningIssuerOpenAI
	case strings.HasPrefix(signature, bedrockEncryptedReasoningPrefix):
		return OpenAIReasoningIssuerBedrock
	}
	return OpenAIReasoningIssuerNone
}

// IsOpenAIEncryptedReasoning reports whether a thinking signature is a GPT
// encrypted reasoning blob, from OpenAI or from Bedrock.
func IsOpenAIEncryptedReasoning(signature string) bool {
	return OpenAIReasoningIssuerOf(signature) != OpenAIReasoningIssuerNone
}

// openAIReasoningReplayItem returns the reasoning input item for a signature
// that target issued; ok is false for anything else.
func openAIReasoningReplayItem(signature string, target OpenAIReasoningIssuer) (ResponsesInputItem, bool) {
	signature = strings.TrimSpace(signature)
	if target == OpenAIReasoningIssuerNone || OpenAIReasoningIssuerOf(signature) != target {
		return ResponsesInputItem{}, false
	}
	return ResponsesInputItem{
		Type:             "reasoning",
		Summary:          json.RawMessage(`[]`),
		EncryptedContent: signature,
	}, true
}
