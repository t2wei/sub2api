package apicompat

import (
	"encoding/json"
	"net/url"
	"strings"
)

// webSearchResultBlocksFromCall lists the pages a completed web_search_call
// names: what upstream's webSearchCallResults reads (a search's
// action.sources, the page an open_page read), else the page a find action
// read. Titles are left to fillWebSearchResultTitles, which falls back to the
// URL as upstream does.
func webSearchResultBlocksFromCall(item *ResponsesOutput) []map[string]string {
	var entries []webSearchResult
	_ = json.Unmarshal(webSearchCallResults(item), &entries)
	results := make([]map[string]string, 0, len(entries))
	for _, entry := range entries {
		results = append(results, map[string]string{"type": entry.Type, "url": entry.URL})
	}
	if len(results) == 0 && item.Action != nil && (item.Action.Type == "find" || item.Action.Type == "find_in_page") {
		var pageURL string
		if json.Unmarshal(item.Action.URL, &pageURL) == nil && strings.TrimSpace(pageURL) != "" {
			results = append(results, map[string]string{"type": "web_search_result", "url": strings.TrimSpace(pageURL)})
		}
	}
	return results
}

// webSearchCitationTitles maps the URLs cited in a response's text to their
// titles. Responses sources carry no title; the citations of the same pages do.
func webSearchCitationTitles(resp *ResponsesResponse) map[string]string {
	if resp == nil {
		return nil
	}
	titles := map[string]string{}
	for _, item := range resp.Output {
		if item.Type != "message" {
			continue
		}
		for _, part := range item.Content {
			for _, annotation := range part.Annotations {
				title := strings.TrimSpace(annotation.Title)
				key := webSearchURLKey(annotation.URL)
				if title == "" || key == "" {
					continue
				}
				if _, ok := titles[key]; !ok {
					titles[key] = title
				}
			}
		}
	}
	return titles
}

// fillWebSearchResultTitles gives every result a title, which the Anthropic
// block requires: the title of a citation of the same page, else the URL.
func fillWebSearchResultTitles(results []map[string]string, titles map[string]string) {
	for _, result := range results {
		if strings.TrimSpace(result["title"]) != "" {
			continue
		}
		if title := titles[webSearchURLKey(result["url"])]; title != "" {
			result["title"] = title
			continue
		}
		result["title"] = result["url"]
	}
}

// webSearchURLKey normalises a URL for matching a source to its citation:
// OpenAI appends utm_source=openai to cited URLs.
func webSearchURLKey(raw string) string {
	raw = strings.TrimSpace(raw)
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return raw
	}
	query := parsed.Query()
	if query.Get("utm_source") == "openai" {
		query.Del("utm_source")
	}
	parsed.RawQuery = query.Encode()
	parsed.Fragment = ""
	parsed.RawFragment = ""
	parsed.Host = strings.ToLower(parsed.Host)
	parsed.Path = strings.TrimSuffix(parsed.Path, "/")
	parsed.RawPath = ""
	return parsed.String()
}

// anthropicCitationsFromAnnotations converts the url_citation annotations of
// an output_text part into the citations of the Anthropic text block that
// carries it, or nil when there are none.
func anthropicCitationsFromAnnotations(text string, annotations []ResponsesAnnotation) json.RawMessage {
	var citations []AnthropicWebSearchCitation
	for _, annotation := range annotations {
		if citation, ok := webSearchCitationFromAnnotation(text, annotation); ok {
			citations = append(citations, citation)
		}
	}
	if len(citations) == 0 {
		return nil
	}
	encoded, err := json.Marshal(citations)
	if err != nil {
		return nil
	}
	return encoded
}

// webSearchCitationFromAnnotation maps one url_citation to a
// web_search_result_location. cited_text is the span the annotation marks in
// text; there is no encrypted index to carry, so it stays empty.
func webSearchCitationFromAnnotation(text string, annotation ResponsesAnnotation) (AnthropicWebSearchCitation, bool) {
	if annotation.Type != "" && annotation.Type != "url_citation" {
		return AnthropicWebSearchCitation{}, false
	}
	pageURL := strings.TrimSpace(annotation.URL)
	if pageURL == "" {
		return AnthropicWebSearchCitation{}, false
	}
	title := strings.TrimSpace(annotation.Title)
	if title == "" {
		title = pageURL
	}
	return AnthropicWebSearchCitation{
		Type:      "web_search_result_location",
		URL:       pageURL,
		Title:     title,
		CitedText: textByCharSpan(text, annotation.StartIndex, annotation.EndIndex),
	}, true
}

// textByCharSpan returns text[start:end] counted in characters, or "" when the
// span is missing or does not fit the text.
func textByCharSpan(text string, startRaw, endRaw json.RawMessage) string {
	start, okStart := annotationIndex(startRaw)
	end, okEnd := annotationIndex(endRaw)
	if !okStart || !okEnd || start >= end {
		return ""
	}
	startByte, endByte := -1, -1
	char := 0
	for i := range text {
		if char == start {
			startByte = i
		}
		if char == end {
			endByte = i
			break
		}
		char++
	}
	if endByte < 0 && char == end {
		endByte = len(text)
	}
	if startByte < 0 || endByte < 0 {
		return ""
	}
	return text[startByte:endByte]
}

func annotationIndex(raw json.RawMessage) (int, bool) {
	var index int
	if len(raw) == 0 || json.Unmarshal(raw, &index) != nil || index < 0 {
		return 0, false
	}
	return index, true
}

// resToAnthHandleAnnotationAdded forwards a url_citation of the text being
// streamed as a citations_delta on the open text block. A citation arriving
// when no text block is open has nowhere to go and is dropped.
func resToAnthHandleAnnotationAdded(evt *ResponsesStreamEvent, state *ResponsesEventToAnthropicState) []AnthropicStreamEvent {
	if state.MessageStopSent || !state.ContentBlockOpen || state.CurrentBlockType != "text" || len(evt.Annotation) == 0 {
		return nil
	}
	var annotation ResponsesAnnotation
	if json.Unmarshal(evt.Annotation, &annotation) != nil {
		return nil
	}
	var text string
	if delivered, ok := state.textByPart[resToAnthTextPartOf(evt)]; ok {
		text = delivered.String()
	}
	citation, ok := webSearchCitationFromAnnotation(text, annotation)
	if !ok {
		return nil
	}
	encoded, err := json.Marshal(citation)
	if err != nil {
		return nil
	}
	idx := state.ContentBlockIndex
	return []AnthropicStreamEvent{{
		Type:  "content_block_delta",
		Index: &idx,
		Delta: &AnthropicDelta{
			Type:     "citations_delta",
			Citation: encoded,
		},
	}}
}
