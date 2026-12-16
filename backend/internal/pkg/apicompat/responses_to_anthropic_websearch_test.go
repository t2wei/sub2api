package apicompat

import (
	"encoding/json"
	"fmt"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A web search turn as OpenAI streams it when the request includes
// web_search_call.action.sources: reasoning, the search with its sources, then
// the answer whose inline citation is a url_citation annotation.
const (
	wsReleasesURL  = "https://github.com/Wei-Shaw/sub2api/releases"
	wsChangelogURL = "https://example.com/changelog"
	wsCitedURL     = wsReleasesURL + "?utm_source=openai"
	wsCitedTitle   = "Releases · Wei-Shaw/sub2api"
	wsTextHead     = "Release — v0.2.26 is out "
	wsTextCitation = "([github.com](" + wsCitedURL + "))"
	wsTextTail     = "."
)

var wsText = wsTextHead + wsTextCitation + wsTextTail

func wsCitationSpan() (int, int) {
	start := utf8.RuneCountInString(wsTextHead)
	return start, start + utf8.RuneCountInString(wsTextCitation)
}

func wsAnnotationJSON() string {
	start, end := wsCitationSpan()
	return fmt.Sprintf(`{"type":"url_citation","start_index":%d,"end_index":%d,"url":%q,"title":%q}`, start, end, wsCitedURL, wsCitedTitle)
}

const wsSearchItemJSON = `{"id":"ws_1","type":"web_search_call","status":"completed","action":{"type":"search","query":"sub2api release notes","queries":["sub2api release notes"],"sources":[` +
	`{"type":"url","url":"` + wsReleasesURL + `"},{"type":"url","url":"` + wsChangelogURL + `"},{"type":"api","name":"oai-news"}]}}`

func wsMessageItemJSON() string {
	return fmt.Sprintf(`{"id":"msg_1","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":%q,"annotations":[%s]}]}`, wsText, wsAnnotationJSON())
}

// wsStreamEvents is the recorded stream; terminalOutput is the output array of
// response.completed (the ChatGPT backend may send it empty).
func wsStreamEvents(t *testing.T, terminalOutput string) []*ResponsesStreamEvent {
	t.Helper()
	lines := []string{
		`{"type":"response.created","sequence_number":0,"response":{"id":"resp_ws","object":"response","status":"in_progress","model":"gpt-5.5","output":[]}}`,
		`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"id":"rs_1","type":"reasoning","summary":[]}}`,
		`{"type":"response.output_item.done","sequence_number":2,"output_index":0,"item":{"id":"rs_1","type":"reasoning","summary":[],"encrypted_content":"enc"}}`,
		`{"type":"response.output_item.added","sequence_number":3,"output_index":1,"item":{"id":"ws_1","type":"web_search_call","status":"in_progress","action":{"type":"search"}}}`,
		`{"type":"response.web_search_call.in_progress","sequence_number":4,"output_index":1,"item_id":"ws_1"}`,
		`{"type":"response.web_search_call.searching","sequence_number":5,"output_index":1,"item_id":"ws_1"}`,
		`{"type":"response.web_search_call.completed","sequence_number":6,"output_index":1,"item_id":"ws_1"}`,
		`{"type":"response.output_item.done","sequence_number":7,"output_index":1,"item":` + wsSearchItemJSON + `}`,
		`{"type":"response.output_item.added","sequence_number":8,"output_index":2,"item":{"id":"msg_1","type":"message","status":"in_progress","role":"assistant","content":[]}}`,
		`{"type":"response.content_part.added","sequence_number":9,"item_id":"msg_1","output_index":2,"content_index":0,"part":{"type":"output_text","text":"","annotations":[]}}`,
		fmt.Sprintf(`{"type":"response.output_text.delta","sequence_number":10,"item_id":"msg_1","output_index":2,"content_index":0,"delta":%q}`, wsTextHead),
		fmt.Sprintf(`{"type":"response.output_text.delta","sequence_number":11,"item_id":"msg_1","output_index":2,"content_index":0,"delta":%q}`, wsTextCitation),
		`{"type":"response.output_text.annotation.added","sequence_number":12,"item_id":"msg_1","output_index":2,"content_index":0,"annotation_index":0,"annotation":` + wsAnnotationJSON() + `}`,
		fmt.Sprintf(`{"type":"response.output_text.delta","sequence_number":13,"item_id":"msg_1","output_index":2,"content_index":0,"delta":%q}`, wsTextTail),
		fmt.Sprintf(`{"type":"response.output_text.done","sequence_number":14,"item_id":"msg_1","output_index":2,"content_index":0,"text":%q}`, wsText),
		`{"type":"response.output_item.done","sequence_number":15,"output_index":2,"item":` + wsMessageItemJSON() + `}`,
		`{"type":"response.completed","sequence_number":16,"response":{"id":"resp_ws","object":"response","status":"completed","model":"gpt-5.5","output":` + terminalOutput + `,"usage":{"input_tokens":20,"output_tokens":9,"total_tokens":29}}}`,
	}
	events := make([]*ResponsesStreamEvent, 0, len(lines))
	for _, line := range lines {
		var event ResponsesStreamEvent
		require.NoError(t, json.Unmarshal([]byte(line), &event), line)
		events = append(events, &event)
	}
	return events
}

func wsFullTerminalOutput() string {
	return `[{"id":"rs_1","type":"reasoning","summary":[],"encrypted_content":"enc"},` + wsSearchItemJSON + `,` + wsMessageItemJSON() + `]`
}

func wsExpectedCitation(t *testing.T) string {
	t.Helper()
	encoded, err := json.Marshal(AnthropicWebSearchCitation{
		Type: "web_search_result_location", URL: wsCitedURL, Title: wsCitedTitle, CitedText: wsTextCitation,
	})
	require.NoError(t, err)
	return string(encoded)
}

func TestResponsesToAnthropic_WebSearchSourcesListedWithCitationTitles(t *testing.T) {
	var response ResponsesResponse
	require.NoError(t, json.Unmarshal([]byte(`{"id":"resp_ws","status":"completed","output":`+wsFullTerminalOutput()+`}`), &response))

	converted := ResponsesToAnthropic(&response, "claude-sonnet-5-5")
	require.Len(t, converted.Content, 4)
	call, result, text := converted.Content[1], converted.Content[2], converted.Content[3]
	assert.Equal(t, "server_tool_use", call.Type)
	assert.JSONEq(t, `{"query":"sub2api release notes"}`, string(call.Input))
	assert.Equal(t, "web_search_tool_result", result.Type)
	assert.Equal(t, call.ID, result.ToolUseID)
	// The cited page takes its citation's title; an uncited source has none to
	// take and is titled by its URL. The api source names no page.
	assert.JSONEq(t, `[
		{"type":"web_search_result","url":"`+wsReleasesURL+`","title":"`+wsCitedTitle+`"},
		{"type":"web_search_result","url":"`+wsChangelogURL+`","title":"`+wsChangelogURL+`"}
	]`, string(result.Content))
	assert.Equal(t, "text", text.Type)
	assert.Equal(t, wsText, text.Text)
	assert.JSONEq(t, `[`+wsExpectedCitation(t)+`]`, string(text.Citations))
}

func TestResponsesToAnthropic_WebSearchOpenPageListsThePage(t *testing.T) {
	var response ResponsesResponse
	require.NoError(t, json.Unmarshal([]byte(`{"id":"resp_ws","status":"completed","output":[
		{"id":"ws_2","type":"web_search_call","status":"completed","action":{"type":"open_page","url":"`+wsChangelogURL+`"}},
		{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"Read it."}]}
	]}`), &response))

	converted := ResponsesToAnthropic(&response, "claude-sonnet-5-5")
	require.Len(t, converted.Content, 3)
	assert.JSONEq(t, `[{"type":"web_search_result","url":"`+wsChangelogURL+`","title":"`+wsChangelogURL+`"}]`, string(converted.Content[1].Content))
	assert.Empty(t, converted.Content[2].Citations)
	encoded, err := json.Marshal(converted.Content[2])
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "citations")
}

// A find (find_in_page) lists the page it searched; upstream reads only
// open_page.
func TestResponsesToAnthropic_WebSearchFindListsThePage(t *testing.T) {
	for _, action := range []string{"find", "find_in_page"} {
		t.Run(action, func(t *testing.T) {
			var response ResponsesResponse
			require.NoError(t, json.Unmarshal([]byte(`{"id":"resp_ws","status":"completed","output":[
				{"id":"ws_4","type":"web_search_call","status":"completed","action":{"type":"`+action+`","url":"`+wsChangelogURL+`","pattern":"v0.2.26"}}
			]}`), &response))

			converted := ResponsesToAnthropic(&response, "claude-sonnet-5-5")
			require.Len(t, converted.Content, 2)
			assert.JSONEq(t, `[{"type":"web_search_result","url":"`+wsChangelogURL+`","title":"`+wsChangelogURL+`"}]`, string(converted.Content[1].Content))
		})
	}
}

// Values of an unexpected shape cost only themselves, never the event.
func TestResponsesToAnthropic_WebSearchMalformedSourcesAndSpans(t *testing.T) {
	var response ResponsesResponse
	require.NoError(t, json.Unmarshal([]byte(`{"id":"resp_ws","status":"completed","output":[
		{"id":"ws_3","type":"web_search_call","status":"completed","action":{"type":"search","query":"q","url":{"x":1},"sources":["https://a.example",{"type":"url","url":"`+wsChangelogURL+`"},7]}},
		{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"short","annotations":[
			{"type":"url_citation","start_index":"2","end_index":4,"url":"`+wsChangelogURL+`","title":"Changelog"},
			{"type":"url_citation","start_index":3,"end_index":99,"url":"`+wsReleasesURL+`"}
		]}]}
	]}`), &response))

	converted := ResponsesToAnthropic(&response, "claude-sonnet-5-5")
	require.Len(t, converted.Content, 3)
	assert.JSONEq(t, `[{"type":"web_search_result","url":"`+wsChangelogURL+`","title":"Changelog"}]`, string(converted.Content[1].Content))
	assert.JSONEq(t, `[
		{"type":"web_search_result_location","url":"`+wsChangelogURL+`","title":"Changelog","encrypted_index":"","cited_text":""},
		{"type":"web_search_result_location","url":"`+wsReleasesURL+`","title":"`+wsReleasesURL+`","encrypted_index":"","cited_text":""}
	]`, string(converted.Content[2].Citations))
}

func TestResponsesEventToAnthropicEvents_WebSearchSourcesAndCitationsStream(t *testing.T) {
	state := NewResponsesEventToAnthropicState()
	var events []AnthropicStreamEvent
	for _, event := range wsStreamEvents(t, wsFullTerminalOutput()) {
		events = append(events, ResponsesEventToAnthropicEvents(event, state)...)
	}
	requireAnthropicBlockLifecycle(t, events)
	assert.Equal(t, wsText, collectAnthropicText(events))

	var result *AnthropicContentBlock
	var citations []string
	textBlock, citationBlock, citationAfterText := -1, -1, false
	for _, event := range events {
		switch {
		case event.Type == "content_block_start" && event.ContentBlock.Type == "web_search_tool_result":
			result = event.ContentBlock
		case event.Type == "content_block_start" && event.ContentBlock.Type == "text":
			textBlock = *event.Index
		case event.Type == "content_block_delta" && event.Delta.Type == "citations_delta":
			citations = append(citations, string(event.Delta.Citation))
			citationBlock = *event.Index
		case event.Type == "content_block_delta" && event.Delta.Type == "text_delta" && citationBlock >= 0:
			citationAfterText = true
		}
	}
	require.NotNil(t, result)
	// While streaming, the search finishes before the answer and its
	// citations exist, so every source is titled by its URL.
	assert.JSONEq(t, `[
		{"type":"web_search_result","url":"`+wsReleasesURL+`","title":"`+wsReleasesURL+`"},
		{"type":"web_search_result","url":"`+wsChangelogURL+`","title":"`+wsChangelogURL+`"}
	]`, string(result.Content))
	require.Len(t, citations, 1)
	assert.JSONEq(t, wsExpectedCitation(t), citations[0])
	assert.Equal(t, textBlock, citationBlock, "the citation belongs to the text block it annotates")
	assert.True(t, citationAfterText, "the text after the citation stays in the same block")
}

func TestResponsesEventToAnthropicEvents_CitationWithoutOpenTextBlockIsDropped(t *testing.T) {
	var annotation ResponsesStreamEvent
	require.NoError(t, json.Unmarshal([]byte(`{"type":"response.output_text.annotation.added","output_index":0,"content_index":0,"annotation":`+wsAnnotationJSON()+`}`), &annotation))

	events := feedResponsesEvents(
		responsesCreated(),
		&annotation,
		&ResponsesStreamEvent{Type: "response.completed", Response: &ResponsesResponse{Status: "completed"}},
	)
	requireAnthropicBlockLifecycle(t, events)
	for _, event := range events {
		require.False(t, event.Delta != nil && event.Delta.Type == "citations_delta", "citation outside a text block: %+v", event)
	}
}

// An annotation of an unexpected shape costs only itself, never the stream
// event that carries it (v0.2.29 made the event's annotation typed).
func TestResponsesStreamEvent_MalformedAnnotationKeepsTheEvent(t *testing.T) {
	var evt ResponsesStreamEvent
	require.NoError(t, json.Unmarshal([]byte(`{"type":"response.output_text.annotation.added","annotation_index":0,
		"annotation":{"type":"url_citation","url":"`+wsChangelogURL+`","title":["x"],"start_index":"0","end_index":4}}`), &evt))
	require.NotNil(t, evt.Annotation)
	assert.Equal(t, wsChangelogURL, evt.Annotation.URL)
	assert.Empty(t, evt.Annotation.Title)
	assert.Empty(t, textByCharSpan("short", *evt.Annotation))

	evt = ResponsesStreamEvent{}
	require.NoError(t, json.Unmarshal([]byte(`{"type":"response.output_text.annotation.added","annotation":"oops"}`), &evt))
	assert.Equal(t, "response.output_text.annotation.added", evt.Type)
}
