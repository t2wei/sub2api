package service

import (
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
)

// [OXSCI] P198 T9 (candidate 1, option B): a Claude model that the group's
// Messages dispatch mapping sends to a GPT model.
//
// The caller asked for Claude semantics and the gateway chose the GPT model,
// so the gateway adapts the parameter (the user's rule, P198 T2 #34: adapt in
// the token service). Claude Code sends thinking {type: "disabled"} on its
// side queries and when thinking is turned off; the translation makes that
// reasoning effort none, which GPT-6.2 Sol / Astra and GPT-6.1 Sol reject
// (GPT-6.1 Terra rejects minimal). For such a request the effort is raised to
// the lowest level the model takes (low). A request that names the GPT model
// itself keeps the 400 model_parameters_unsupported (E-OAI-REQ-MODEL-RULE,
// P198 T4 #73). Models that take none (GPT-6 Luna) are unchanged.

// openAIReasoningEffortLadder is the effort scale from lowest to highest.
var openAIReasoningEffortLadder = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

// xsciDispatchMappedClaudeModel reports whether the request names a Claude
// model and goes upstream as the group's Messages dispatch mapping
// (Group.ResolveMessagesDispatchModel, handed in as dispatchMappedModel): the
// account's own model_mapping does not match it, as in
// resolveOpenAIForwardModel.
func xsciDispatchMappedClaudeModel(account *Account, requestedModel, dispatchMappedModel string) bool {
	if strings.TrimSpace(dispatchMappedModel) == "" ||
		!strings.HasPrefix(strings.ToLower(strings.TrimSpace(requestedModel)), "claude") {
		return false
	}
	if account != nil {
		if _, matched := account.ResolveMappedModel(requestedModel); matched {
			return false
		}
	}
	return true
}

// xsciRaiseRejectedReasoningEffort returns effort when model takes it, else the
// lowest higher level it takes (none or minimal → low on GPT-6.2). An effort
// outside the scale is returned unchanged.
func xsciRaiseRejectedReasoningEffort(model, effort string) string {
	if openai.ValidateGPT61ReasoningEffort(model, effort) == nil {
		return effort
	}
	current := strings.ToLower(strings.TrimSpace(effort))
	for i, level := range openAIReasoningEffortLadder {
		if level != current {
			continue
		}
		for _, higher := range openAIReasoningEffortLadder[i+1:] {
			if openai.ValidateGPT61ReasoningEffort(model, higher) == nil {
				return higher
			}
		}
		break
	}
	return effort
}
