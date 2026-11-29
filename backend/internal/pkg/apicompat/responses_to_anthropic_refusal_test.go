package apicompat

// [OXSCI] P198 T4: OpenAI refusals become Claude's stop_reason "refusal".

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func parseResponsesEvents(t *testing.T, lines ...string) []*ResponsesStreamEvent {
	t.Helper()
	out := make([]*ResponsesStreamEvent, 0, len(lines))
	for _, line := range lines {
		var evt ResponsesStreamEvent
		require.NoError(t, json.Unmarshal([]byte(line), &evt), line)
		out = append(out, &evt)
	}
	return out
}

// lastMessageDelta is the message_delta of a translated stream (the last one).
func lastMessageDelta(t *testing.T, events []AnthropicStreamEvent) *AnthropicDelta {
	t.Helper()
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type == "message_delta" {
			require.NotNil(t, events[i].Delta)
			return events[i].Delta
		}
	}
	t.Fatalf("no message_delta in %d events", len(events))
	return nil
}

func streamText(events []AnthropicStreamEvent) string {
	var b strings.Builder
	for _, e := range events {
		if e.Type == "content_block_delta" && e.Delta != nil {
			_, _ = b.WriteString(e.Delta.Text)
		}
	}
	return b.String()
}

const oaiRefusalText = "I'm sorry, but I can't help with that."

func TestResponsesToAnthropic_RefusalPartIsStopReasonRefusal(t *testing.T) {
	var resp ResponsesResponse
	require.NoError(t, json.Unmarshal([]byte(`{"id":"resp_r","status":"completed","output":[
		{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"`+oaiRefusalText+`"}]}],
		"usage":{"input_tokens":12,"output_tokens":9}}`), &resp))

	out := ResponsesToAnthropic(&resp, "gpt-5.5")

	require.Equal(t, "refusal", AnthropicStopReasonString(out.StopReason))
	require.NotNil(t, out.StopDetails)
	require.Equal(t, "refusal", out.StopDetails.Type)
	require.Nil(t, out.StopDetails.Category)
	require.Equal(t, oaiRefusalText, *out.StopDetails.Explanation)
	for _, block := range out.Content {
		require.NotContains(t, block.Text, "can't help", "the refusal text is stop_details, not content")
	}
	raw, err := json.Marshal(out)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"stop_details":{"type":"refusal","category":null,"explanation":"`+oaiRefusalText+`"}`)
}

func TestResponsesToAnthropic_ContentFilterIsStopReasonRefusal(t *testing.T) {
	var resp ResponsesResponse
	require.NoError(t, json.Unmarshal([]byte(`{"id":"resp_cf","status":"incomplete","incomplete_details":{"reason":"content_filter"},
		"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Partial answer"}]}]}`), &resp))

	out := ResponsesToAnthropic(&resp, "gpt-5.5")

	require.Equal(t, "refusal", AnthropicStopReasonString(out.StopReason))
	require.Equal(t, "refusal", out.StopDetails.Type)
	require.Nil(t, out.StopDetails.Explanation)
	require.Equal(t, "Partial answer", out.Content[0].Text, "what was produced before the filter stays")
}

func TestResponsesToAnthropic_ModelProseDecliningIsNotARefusal(t *testing.T) {
	var resp ResponsesResponse
	require.NoError(t, json.Unmarshal([]byte(`{"id":"resp_p","status":"completed","output":[
		{"type":"message","role":"assistant","content":[{"type":"output_text","text":"`+oaiRefusalText+`"}]}]}`), &resp))

	out := ResponsesToAnthropic(&resp, "gpt-5.5")

	require.Equal(t, "end_turn", AnthropicStopReasonString(out.StopReason))
	require.Nil(t, out.StopDetails)
	raw, err := json.Marshal(out)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "stop_details", "only refusals carry stop_details")
}

func TestResponsesToAnthropic_MaxOutputTokensStaysMaxTokens(t *testing.T) {
	out := ResponsesToAnthropic(&ResponsesResponse{Status: "incomplete", IncompleteDetails: &ResponsesIncompleteDetails{Reason: "max_output_tokens"}}, "gpt-5.5")
	require.Equal(t, "max_tokens", AnthropicStopReasonString(out.StopReason))
	require.Nil(t, out.StopDetails)
}

func TestResponsesEventToAnthropic_StreamedRefusal(t *testing.T) {
	events := feedResponsesEvents(parseResponsesEvents(t,
		`{"type":"response.created","response":{"id":"resp_s","model":"gpt-5.5","status":"in_progress","output":[]}}`,
		`{"type":"response.output_item.added","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[]}}`,
		`{"type":"response.content_part.added","output_index":0,"content_index":0,"part":{"type":"refusal","refusal":""}}`,
		`{"type":"response.refusal.delta","output_index":0,"content_index":0,"delta":"I'm sorry, "}`,
		`{"type":"response.refusal.delta","output_index":0,"content_index":0,"delta":"but I can't help with that."}`,
		`{"type":"response.refusal.done","output_index":0,"content_index":0,"refusal":"`+oaiRefusalText+`"}`,
		`{"type":"response.content_part.done","output_index":0,"content_index":0,"part":{"type":"refusal","refusal":"`+oaiRefusalText+`"}}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"refusal","refusal":"`+oaiRefusalText+`"}]}}`,
		`{"type":"response.completed","response":{"id":"resp_s","status":"completed","output":[],"usage":{"input_tokens":20,"output_tokens":11}}}`,
	)...)

	delta := lastMessageDelta(t, events)
	require.Equal(t, "refusal", delta.StopReason)
	require.Equal(t, oaiRefusalText, *delta.StopDetails.Explanation)
	require.Empty(t, streamText(events), "refusal text never becomes content")
	require.Equal(t, "message_stop", events[len(events)-1].Type)

	sse, err := ResponsesAnthropicEventToSSE(events[len(events)-2])
	require.NoError(t, err)
	require.Contains(t, sse, `"stop_reason":"refusal","stop_details":{"type":"refusal","category":null,"explanation":"`+oaiRefusalText+`"}`)
}

func TestResponsesEventToAnthropic_StreamedRefusalAfterTextKeepsText(t *testing.T) {
	events := feedResponsesEvents(parseResponsesEvents(t,
		`{"type":"response.created","response":{"id":"resp_s2","model":"gpt-5.5","status":"in_progress","output":[]}}`,
		`{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"Here is the start"}`,
		`{"type":"response.refusal.delta","output_index":0,"content_index":1,"delta":"No more."}`,
		`{"type":"response.completed","response":{"id":"resp_s2","status":"completed","output":[]}}`,
	)...)

	require.Equal(t, "Here is the start", streamText(events))
	delta := lastMessageDelta(t, events)
	require.Equal(t, "refusal", delta.StopReason)
	require.Equal(t, "No more.", *delta.StopDetails.Explanation)
}

func TestResponsesEventToAnthropic_StreamedContentFilter(t *testing.T) {
	events := feedResponsesEvents(parseResponsesEvents(t,
		`{"type":"response.created","response":{"id":"resp_cf","model":"gpt-5.5","status":"in_progress","output":[]}}`,
		`{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"Partial"}`,
		`{"type":"response.incomplete","response":{"id":"resp_cf","status":"incomplete","incomplete_details":{"reason":"content_filter"},"output":[]}}`,
	)...)

	delta := lastMessageDelta(t, events)
	require.Equal(t, "refusal", delta.StopReason)
	require.NotNil(t, delta.StopDetails)
	require.Nil(t, delta.StopDetails.Explanation)
}

func TestResponsesEventToAnthropic_PlainCompletionHasNoStopDetails(t *testing.T) {
	events := feedResponsesEvents(parseResponsesEvents(t,
		`{"type":"response.created","response":{"id":"resp_ok","model":"gpt-5.5","status":"in_progress","output":[]}}`,
		`{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"`+oaiRefusalText+`"}`,
		`{"type":"response.completed","response":{"id":"resp_ok","status":"completed","output":[]}}`,
	)...)

	delta := lastMessageDelta(t, events)
	require.Equal(t, "end_turn", delta.StopReason)
	require.Nil(t, delta.StopDetails)
	sse, err := ResponsesAnthropicEventToSSE(events[len(events)-2])
	require.NoError(t, err)
	require.NotContains(t, sse, "stop_details")
}

func TestFinalizeResponsesAnthropicStream_RefusalSeen(t *testing.T) {
	state := NewResponsesEventToAnthropicState()
	for _, evt := range parseResponsesEvents(t,
		`{"type":"response.created","response":{"id":"resp_f","model":"gpt-5.5","status":"in_progress","output":[]}}`,
		`{"type":"response.refusal.delta","output_index":0,"content_index":0,"delta":"No."}`,
	) {
		ResponsesEventToAnthropicEvents(evt, state)
	}
	require.True(t, state.Refused())
	delta := lastMessageDelta(t, FinalizeResponsesAnthropicStream(state))
	require.Equal(t, "refusal", delta.StopReason)
	require.Equal(t, "No.", *delta.StopDetails.Explanation)
}

func TestResponsesAnthropicRefusalEvents_BeforeAnyOutput(t *testing.T) {
	state := NewResponsesEventToAnthropicState()
	state.Model = "gpt-5.5"

	events := ResponsesAnthropicRefusalEvents(state, "bio", "This content was flagged for possible biological risk.", nil)

	require.Len(t, events, 3)
	require.Equal(t, "message_start", events[0].Type)
	require.NotEmpty(t, events[0].Message.ID)
	require.Equal(t, "gpt-5.5", events[0].Message.Model)
	require.Equal(t, "message_delta", events[1].Type)
	require.Equal(t, "refusal", events[1].Delta.StopReason)
	require.Equal(t, "bio", *events[1].Delta.StopDetails.Category)
	require.Equal(t, "message_stop", events[2].Type)
	require.Nil(t, ResponsesAnthropicRefusalEvents(state, "bio", "again", nil), "nothing after message_stop")
}

func TestResponsesAnthropicRefusalEvents_MidStreamClosesOpenBlock(t *testing.T) {
	state := NewResponsesEventToAnthropicState()
	for _, evt := range parseResponsesEvents(t,
		`{"type":"response.created","response":{"id":"resp_m","model":"gpt-5.5","status":"in_progress","output":[]}}`,
		`{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"Step one"}`,
	) {
		ResponsesEventToAnthropicEvents(evt, state)
	}

	events := ResponsesAnthropicRefusalEvents(state, "cyber", "blocked", &ResponsesUsage{InputTokens: 30, OutputTokens: 4})

	require.Equal(t, []string{"content_block_stop", "message_delta", "message_stop"}, []string{events[0].Type, events[1].Type, events[2].Type})
	require.Equal(t, "cyber", *events[1].Delta.StopDetails.Category)
	require.Equal(t, 4, events[1].Usage.OutputTokens)
}

func TestAnthropicRefusalResponse(t *testing.T) {
	out := AnthropicRefusalResponse(nil, "gpt-5.5", "bio", "flagged")
	require.NotEmpty(t, out.ID)
	require.Equal(t, "refusal", AnthropicStopReasonString(out.StopReason))
	require.Equal(t, "bio", *out.StopDetails.Category)
	require.Equal(t, "flagged", *out.StopDetails.Explanation)
	require.Equal(t, "gpt-5.5", out.Model)
}
