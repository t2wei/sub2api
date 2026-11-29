package apicompat

// [OXSCI] P198 T4: OpenAI declines on the Messages translation.
//
// Claude says "I decline" with stop_reason "refusal" and puts its reason in
// stop_details ({"type":"refusal","category":…,"explanation":…}). OpenAI says
// it three ways, all mapped here to that one shape so a Claude client (the
// Claude CLI, oma-core's stop_reason criterion) reads a GPT decline exactly
// like a Claude one:
//
//   - a refusal content part in the message (response.refusal.delta / .done
//     while streaming): its text becomes stop_details.explanation, never a
//     text block;
//   - a response that ended incomplete with incomplete_details.reason
//     "content_filter";
//   - a policy block (bio_policy, cyber_policy, …) the gateway turns into a
//     refusal (service/xsci_openai_policy_refusal.go): AnthropicRefusalResponse
//     and ResponsesAnthropicRefusalEvents build the answer.
//
// A model that says in its text that it will not help is not a refusal, as
// with Claude: only the signals above count.

import (
	"crypto/rand"
	"encoding/hex"
	"strings"
)

// AnthropicStopReasonRefusal is Claude's stop_reason for a declined request.
const AnthropicStopReasonRefusal = "refusal"

// AnthropicRefusalStopDetails is the stop_details of a refusal; an empty
// category or explanation is null, as Claude sends it when it has none.
func AnthropicRefusalStopDetails(category, explanation string) *AnthropicStopDetails {
	details := &AnthropicStopDetails{Type: AnthropicStopReasonRefusal}
	if category = strings.TrimSpace(category); category != "" {
		details.Category = &category
	}
	if explanation = strings.TrimSpace(explanation); explanation != "" {
		details.Explanation = &explanation
	}
	return details
}

// responsesRefusalOf reports whether a finished Responses answer declined the
// request (a refusal content part, or incomplete because of content_filter),
// with the refusal text of its parts.
func responsesRefusalOf(resp *ResponsesResponse) (bool, string) {
	if resp == nil {
		return false, ""
	}
	refused := resp.Status == "incomplete" && resp.IncompleteDetails != nil &&
		resp.IncompleteDetails.Reason == "content_filter"
	var text strings.Builder
	for _, item := range resp.Output {
		if item.Type != "message" {
			continue
		}
		for _, part := range item.Content {
			if part.Type != "refusal" {
				continue
			}
			refused = true
			appendRefusalText(&text, part.Refusal)
		}
	}
	return refused, text.String()
}

func appendRefusalText(b *strings.Builder, text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	if b.Len() > 0 {
		_, _ = b.WriteString("\n")
	}
	_, _ = b.WriteString(text)
}

// noteRefusalPart records a refusal content part seen while streaming. A
// part's whole text (done / output_item.done) replaces what the deltas built.
func (state *ResponsesEventToAnthropicState) noteRefusalPart(text string, whole bool) {
	state.refusalSeen = true
	if whole {
		if strings.TrimSpace(text) != "" {
			state.refusalText.Reset()
			_, _ = state.refusalText.WriteString(text)
		}
		return
	}
	_, _ = state.refusalText.WriteString(text)
}

// noteRefusalItem records the refusal parts of a finished message item.
func (state *ResponsesEventToAnthropicState) noteRefusalItem(item *ResponsesOutput) {
	if item == nil || item.Type != "message" {
		return
	}
	var text strings.Builder
	found := false
	for _, part := range item.Content {
		if part.Type == "refusal" {
			found = true
			appendRefusalText(&text, part.Refusal)
		}
	}
	if found {
		state.noteRefusalPart(text.String(), true)
	}
}

// Refused reports whether the translated stream declined the request so far
// (a refusal part was seen).
func (state *ResponsesEventToAnthropicState) Refused() bool {
	return state != nil && state.refusalSeen
}

func (state *ResponsesEventToAnthropicState) refusalExplanation() string {
	return strings.TrimSpace(state.refusalText.String())
}

// resToAnthHandleRefusal handles the refusal events of the Responses stream:
// they are kept for stop_details and never become content.
func resToAnthHandleRefusal(evt *ResponsesStreamEvent, state *ResponsesEventToAnthropicState) []AnthropicStreamEvent {
	switch evt.Type {
	case "response.refusal.delta":
		state.noteRefusalPart(evt.Delta, false)
	case "response.refusal.done":
		state.noteRefusalPart(evt.Refusal, true)
	case "response.content_part.added", "response.content_part.done":
		if evt.Part != nil && evt.Part.Type == "refusal" {
			state.noteRefusalPart(evt.Part.Refusal, evt.Type == "response.content_part.done")
		}
	}
	return nil
}

// ResponsesAnthropicRefusalEvents ends a translated stream as a refusal:
// message_start first when none was sent, the open content block closed, then
// message_delta (stop_reason "refusal", stop_details) and message_stop. usage
// is the upstream's, when it reported any. Nothing once the message stopped.
func ResponsesAnthropicRefusalEvents(state *ResponsesEventToAnthropicState, category, explanation string, usage *ResponsesUsage) []AnthropicStreamEvent {
	if state == nil || state.MessageStopSent {
		return nil
	}
	var events []AnthropicStreamEvent
	if !state.MessageStartSent {
		if state.ResponseID == "" {
			state.ResponseID = newAnthropicMessageID()
		}
		events = append(events, resToAnthHandleCreated(&ResponsesStreamEvent{Type: "response.created"}, state)...)
	}
	events = append(events, closeCurrentBlock(state)...)
	if usage != nil {
		u := anthropicUsageFromResponsesUsage(usage)
		state.InputTokens = u.InputTokens
		state.OutputTokens = u.OutputTokens
		state.CacheReadInputTokens = u.CacheReadInputTokens
		state.CacheCreationInputTokens = u.CacheCreationInputTokens
	}
	events = append(events,
		AnthropicStreamEvent{
			Type: "message_delta",
			Delta: &AnthropicDelta{
				StopReason:  AnthropicStopReasonRefusal,
				StopDetails: AnthropicRefusalStopDetails(category, explanation),
			},
			Usage: &AnthropicUsage{
				InputTokens:                     state.InputTokens,
				OutputTokens:                    state.OutputTokens,
				CacheReadInputTokens:            state.CacheReadInputTokens,
				CacheCreationInputTokens:        state.CacheCreationInputTokens,
				CacheCreationInputTokensPresent: true,
				CacheReadInputTokensPresent:     true,
			},
		},
		AnthropicStreamEvent{Type: "message_stop"},
	)
	state.MessageStopSent = true
	return events
}

// AnthropicRefusalResponse is the non-streaming answer of a refusal: what the
// upstream produced before it declined (resp may be nil), stop_reason
// "refusal" and stop_details.
func AnthropicRefusalResponse(resp *ResponsesResponse, model, category, explanation string) *AnthropicResponse {
	if resp == nil {
		resp = &ResponsesResponse{}
	}
	out := ResponsesToAnthropic(resp, model)
	if out.ID == "" {
		out.ID = newAnthropicMessageID()
	}
	out.StopReason = AnthropicStopReasonPtr(AnthropicStopReasonRefusal)
	out.StopDetails = AnthropicRefusalStopDetails(category, explanation)
	return out
}

func newAnthropicMessageID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "msg_refusal"
	}
	return "msg_" + hex.EncodeToString(b[:])
}
