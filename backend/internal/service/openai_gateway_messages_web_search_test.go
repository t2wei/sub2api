//go:build unit

package service

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const messagesWebSearchRequest = `{"model":"gpt-5.5","max_tokens":64,"stream":%s,
 "tools":[{"type":"web_search_20250305","name":"web_search"}],
 "messages":[{"role":"user","content":"what is new in sub2api?"}]}`

// A web search turn as OpenAI streams it with web_search_call.action.sources
// included; response.completed carries an empty output, as the ChatGPT backend
// may send it.
const messagesWebSearchSSE = `data: {"type":"response.created","response":{"id":"resp_ws","object":"response","status":"in_progress","model":"gpt-5.5","output":[]}}

data: {"type":"response.output_item.added","output_index":0,"item":{"id":"ws_1","type":"web_search_call","status":"in_progress","action":{"type":"search"}}}

data: {"type":"response.web_search_call.searching","output_index":0,"item_id":"ws_1"}

data: {"type":"response.output_item.done","output_index":0,"item":{"id":"ws_1","type":"web_search_call","status":"completed","action":{"type":"search","query":"sub2api release notes","sources":[{"type":"url","url":"https://github.com/Wei-Shaw/sub2api/releases"},{"type":"url","url":"https://example.com/changelog"}]}}}

data: {"type":"response.output_item.added","output_index":1,"item":{"id":"msg_1","type":"message","status":"in_progress","role":"assistant","content":[]}}

data: {"type":"response.output_text.delta","item_id":"msg_1","output_index":1,"content_index":0,"delta":"v0.2.26 is out "}

data: {"type":"response.output_text.delta","item_id":"msg_1","output_index":1,"content_index":0,"delta":"([github.com](https://github.com/Wei-Shaw/sub2api/releases?utm_source=openai))."}

data: {"type":"response.output_text.annotation.added","item_id":"msg_1","output_index":1,"content_index":0,"annotation_index":0,"annotation":{"type":"url_citation","start_index":15,"end_index":93,"url":"https://github.com/Wei-Shaw/sub2api/releases?utm_source=openai","title":"Releases"}}

data: {"type":"response.output_text.done","item_id":"msg_1","output_index":1,"content_index":0,"text":"v0.2.26 is out ([github.com](https://github.com/Wei-Shaw/sub2api/releases?utm_source=openai))."}

data: {"type":"response.output_item.done","output_index":1,"item":{"id":"msg_1","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"v0.2.26 is out ([github.com](https://github.com/Wei-Shaw/sub2api/releases?utm_source=openai)).","annotations":[{"type":"url_citation","start_index":15,"end_index":93,"url":"https://github.com/Wei-Shaw/sub2api/releases?utm_source=openai","title":"Releases"}]}]}}

data: {"type":"response.completed","response":{"id":"resp_ws","object":"response","status":"completed","model":"gpt-5.5","output":[],"usage":{"input_tokens":20,"output_tokens":9,"total_tokens":29}}}

`

const messagesWebSearchCitedText = "([github.com](https://github.com/Wei-Shaw/sub2api/releases?utm_source=openai))"

// The streamed web_search_tool_result lists the sources, and the answer's
// citation arrives as a citations_delta on its text block.
func TestForwardAsAnthropic_WebSearchStreamListsSourcesAndCitations(t *testing.T) {
	_, rec := forwardMessagesWebSearch(t, rawChatCompletionsTestAccount(), strings.Replace(messagesWebSearchRequest, "%s", "true", 1), messagesWebSearchSSE)

	var result, citation gjson.Result
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		event := gjson.Parse(data)
		if event.Get("content_block.type").String() == "web_search_tool_result" {
			result = event.Get("content_block.content")
		}
		if event.Get("delta.type").String() == "citations_delta" {
			citation = event.Get("delta.citation")
		}
	}
	require.JSONEq(t, `[
		{"type":"web_search_result","url":"https://github.com/Wei-Shaw/sub2api/releases","title":"https://github.com/Wei-Shaw/sub2api/releases"},
		{"type":"web_search_result","url":"https://example.com/changelog","title":"https://example.com/changelog"}
	]`, result.Raw, "body: %s", rec.Body.String())
	require.Equal(t, "web_search_result_location", citation.Get("type").String(), "body: %s", rec.Body.String())
	require.Equal(t, "https://github.com/Wei-Shaw/sub2api/releases?utm_source=openai", citation.Get("url").String())
	require.Equal(t, "Releases", citation.Get("title").String())
	require.Equal(t, messagesWebSearchCitedText, citation.Get("cited_text").String())
}

// A non-streaming client gets the same, rebuilt from the stream when the
// terminal event carries no output, with the cited page titled.
func TestForwardAsAnthropic_WebSearchNonStreamingListsSourcesAndCitations(t *testing.T) {
	_, rec := forwardMessagesWebSearch(t, codexOAuthWebSearchTestAccount(), strings.Replace(messagesWebSearchRequest, "%s", "false", 1), messagesWebSearchSSE)

	body := rec.Body.String()
	require.Equal(t, "server_tool_use", gjson.Get(body, "content.0.type").String(), "body: %s", body)
	require.Equal(t, "web_search_tool_result", gjson.Get(body, "content.1.type").String(), "body: %s", body)
	require.JSONEq(t, `[
		{"type":"web_search_result","url":"https://github.com/Wei-Shaw/sub2api/releases","title":"Releases"},
		{"type":"web_search_result","url":"https://example.com/changelog","title":"https://example.com/changelog"}
	]`, gjson.Get(body, "content.1.content").Raw, "body: %s", body)
	require.Equal(t, "text", gjson.Get(body, "content.2.type").String())
	require.Equal(t, messagesWebSearchCitedText, gjson.Get(body, "content.2.citations.0.cited_text").String(), "body: %s", body)
	require.Equal(t, "Releases", gjson.Get(body, "content.2.citations.0.title").String())
}
