package service

// [OXSCI] Web search emulation on the OpenAI Responses path (/v1/responses).
//
// Some OpenAI-compatible upstreams serve the Responses API but not its hosted
// web_search tool (Amazon Bedrock answers "web search is not supported for
// this request" mid-stream). For an API-key account with web search emulation
// on (the same switch as the Anthropic emulation), the hosted tool is replaced
// by a function tool of the same name. When the model calls it, the gateway
// runs the search through the configured search API (Tavily / Exa / Brave),
// returns the results to the model as the function output and asks the
// upstream again, until the model answers. The client sees one response: the
// emulated function calls become web_search_call items, every round's other
// output items keep their order, and usage is the sum of the rounds.
//
// The rounds happen behind one upstream *http.Response: the first round's
// headers and status are the real ones (so an upstream error goes through the
// normal error handling and failover), and its body is a pipe the gateway
// fills with the stitched event stream (or, for a non-stream request, the
// combined JSON). The rest of Forward reads it like any upstream body.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/websearch"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	responsesWebSearchToolName = "web_search"
	// responsesWebSearchMaxRounds bounds the upstream calls behind one client
	// request. The last round is asked to answer without further tool calls.
	responsesWebSearchMaxRounds   = 6
	responsesWebSearchItemPrefix  = "ws_emu_"
	responsesWebSearchCallPrefix  = "call_wsemu_"
	responsesWebSearchResultTTL   = 6 * time.Hour
	responsesWebSearchCacheMax    = 4096
	ctxKeyResponsesWebSearchCalls = "oxsci_responses_websearch_emulated_calls"
)

// responsesWebSearchFunc runs one search; tests replace it.
var responsesWebSearchFunc = func(ctx context.Context, account *Account, query string) (*websearch.SearchResponse, error) {
	resp, _, err := doWebSearch(ctx, account, query)
	return resp, err
}

// responsesWebSearchEmulationApplies reports whether this /v1/responses
// request on this account is served with emulated web search.
func (s *OpenAIGatewayService) responsesWebSearchEmulationApplies(ctx context.Context, c *gin.Context, account *Account, body []byte) bool {
	if s == nil || account == nil || account.Platform != PlatformOpenAI || account.Type != AccountTypeAPIKey {
		return false
	}
	if !responsesBodyHasHostedWebSearchTool(body) {
		return false
	}
	var groupID *int64
	if c != nil {
		if id := getOpenAIGroupIDFromContext(c); id > 0 {
			groupID = &id
		}
	}
	return webSearchEmulationEnabledFor(ctx, s.settingService, s.channelService, account, groupID)
}

func responsesBodyHasHostedWebSearchTool(body []byte) bool {
	found := false
	gjson.GetBytes(body, "tools").ForEach(func(_, tool gjson.Result) bool {
		if isResponsesHostedWebSearchType(tool.Get("type").String()) {
			found = true
			return false
		}
		return true
	})
	return found
}

// isResponsesHostedWebSearchType matches web_search, web_search_preview and
// their dated variants (web_search_preview_2025_03_11, web_search_2025_08_26).
func isResponsesHostedWebSearchType(toolType string) bool {
	return strings.HasPrefix(strings.TrimSpace(toolType), "web_search")
}

// ResponsesWebSearchEmulatedCalls returns how many searches the gateway ran
// for this request (0 when emulation was not used).
func ResponsesWebSearchEmulatedCalls(c *gin.Context) int {
	if c == nil {
		return 0
	}
	if v, ok := c.Get(ctxKeyResponsesWebSearchCalls); ok {
		if n, ok := v.(int); ok {
			return n
		}
	}
	return 0
}

// ---------------------------------------------------------------------------
// Request rewrite
// ---------------------------------------------------------------------------

func responsesWebSearchFunctionTool() map[string]any {
	return map[string]any{
		"type": "function",
		"name": responsesWebSearchToolName,
		"description": "Search the web for current information. Use it when the answer depends on recent events, " +
			"releases, prices, documentation or other facts you are unsure of. Returns titles, URLs and snippets; " +
			"cite the URLs you rely on.",
		"parameters": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string", "description": "The search query."},
			},
			"required":             []any{"query"},
			"additionalProperties": false,
		},
		"strict": true,
	}
}

// prepareResponsesWebSearchRequest rewrites a decoded Responses request for
// emulation: the hosted web_search tool becomes the function tool, a
// tool_choice naming it follows, includes about hosted search results are
// dropped, and web_search_call items in the input become function call /
// output pairs. ok is false when the request has no hosted web_search tool or
// already defines a function of the same name.
func prepareResponsesWebSearchRequest(req map[string]any) (ok bool) {
	tools, _ := req["tools"].([]any)
	if len(tools) == 0 {
		return false
	}
	kept := make([]any, 0, len(tools)+1)
	hosted := false
	for _, raw := range tools {
		tool, isMap := raw.(map[string]any)
		if !isMap {
			kept = append(kept, raw)
			continue
		}
		toolType := strings.TrimSpace(firstNonEmptyString(tool["type"]))
		if isResponsesHostedWebSearchType(toolType) {
			hosted = true
			continue
		}
		if toolType == "function" && strings.TrimSpace(firstNonEmptyString(tool["name"])) == responsesWebSearchToolName {
			return false
		}
		kept = append(kept, raw)
	}
	if !hosted {
		return false
	}
	req["tools"] = append(kept, responsesWebSearchFunctionTool())

	if choice, isMap := req["tool_choice"].(map[string]any); isMap &&
		isResponsesHostedWebSearchType(firstNonEmptyString(choice["type"])) {
		req["tool_choice"] = map[string]any{"type": "function", "name": responsesWebSearchToolName}
	}
	if include, isList := req["include"].([]any); isList {
		filtered := make([]any, 0, len(include))
		for _, entry := range include {
			if s, isString := entry.(string); isString && strings.HasPrefix(s, "web_search_call") {
				continue
			}
			filtered = append(filtered, entry)
		}
		if len(filtered) == 0 {
			delete(req, "include")
		} else {
			req["include"] = filtered
		}
	}
	if input, isList := req["input"].([]any); isList {
		converted := make([]any, 0, len(input))
		for _, raw := range input {
			item, isMap := raw.(map[string]any)
			if isMap && strings.TrimSpace(firstNonEmptyString(item["type"])) == "web_search_call" {
				converted = append(converted, webSearchCallAsFunctionItems(item)...)
				continue
			}
			converted = append(converted, raw)
		}
		req["input"] = converted
	}
	return true
}

// webSearchCallAsFunctionItems turns a web_search_call from the history (ours
// or a real one from another upstream) into the function call / output pair an
// upstream without hosted search accepts. The output is the result text the
// gateway gave the model, while it is cached; otherwise the sources the call
// lists.
func webSearchCallAsFunctionItems(item map[string]any) []any {
	id := strings.TrimSpace(firstNonEmptyString(item["id"]))
	action, _ := item["action"].(map[string]any)
	query := webSearchActionQuery(action)
	args, _ := json.Marshal(map[string]string{"query": query})
	output, cached := responsesWebSearchResults.get(id)
	if !cached {
		output = webSearchActionSummary(query, action)
	}
	callID := responsesWebSearchCallIDFor(id)
	return []any{
		map[string]any{"type": "function_call", "call_id": callID, "name": responsesWebSearchToolName, "arguments": string(args)},
		map[string]any{"type": "function_call_output", "call_id": callID, "output": output},
	}
}

func webSearchActionQuery(action map[string]any) string {
	if action == nil {
		return ""
	}
	if q := strings.TrimSpace(firstNonEmptyString(action["query"])); q != "" {
		return q
	}
	if queries, ok := action["queries"].([]any); ok {
		for _, q := range queries {
			if s := strings.TrimSpace(firstNonEmptyString(q)); s != "" {
				return s
			}
		}
	}
	// open_page / find_in_page actions name a page instead of a query.
	return strings.TrimSpace(firstNonEmptyString(action["url"], action["pattern"]))
}

func webSearchActionSummary(query string, action map[string]any) string {
	var urls []string
	if action != nil {
		if sources, ok := action["sources"].([]any); ok {
			for _, raw := range sources {
				if src, ok := raw.(map[string]any); ok {
					if u := strings.TrimSpace(firstNonEmptyString(src["url"])); u != "" {
						urls = append(urls, u)
					}
				}
			}
		}
	}
	if len(urls) == 0 {
		return fmt.Sprintf("Web search for %q ran earlier in this conversation; its results are no longer available. Search again if you need them.", query)
	}
	return fmt.Sprintf("Web search for %q ran earlier in this conversation. Sources: %s", query, strings.Join(urls, ", "))
}

func responsesWebSearchCallIDFor(itemID string) string {
	id := strings.TrimPrefix(itemID, responsesWebSearchItemPrefix)
	if id == "" {
		id = strings.ReplaceAll(uuid.New().String(), "-", "")
	}
	return responsesWebSearchCallPrefix + id
}

func newResponsesWebSearchItemID() string {
	return responsesWebSearchItemPrefix + strings.ReplaceAll(uuid.New().String(), "-", "")
}

// ---------------------------------------------------------------------------
// Results: text for the model, items for the client, a short-lived cache for
// the next turn's history.
// ---------------------------------------------------------------------------

type responsesWebSearchResultCache struct {
	mu      sync.Mutex
	entries map[string]responsesWebSearchCacheEntry
}

type responsesWebSearchCacheEntry struct {
	text    string
	expires time.Time
}

var responsesWebSearchResults = &responsesWebSearchResultCache{entries: map[string]responsesWebSearchCacheEntry{}}

func (c *responsesWebSearchResultCache) put(id, text string) {
	if id == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if len(c.entries) >= responsesWebSearchCacheMax {
		for k, e := range c.entries {
			if now.After(e.expires) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= responsesWebSearchCacheMax {
			for k := range c.entries { // still full: drop an arbitrary entry
				delete(c.entries, k)
				break
			}
		}
	}
	c.entries[id] = responsesWebSearchCacheEntry{text: text, expires: now.Add(responsesWebSearchResultTTL)}
}

func (c *responsesWebSearchResultCache) get(id string) (string, bool) {
	if id == "" {
		return "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[id]
	if !ok || time.Now().After(e.expires) {
		return "", false
	}
	return e.text, true
}

func formatResponsesWebSearchResults(query string, resp *websearch.SearchResponse, err error) string {
	if err != nil {
		return fmt.Sprintf("Web search for %q failed: %v. Answer from what you know, and say the search was unavailable if it matters.", query, err)
	}
	if resp == nil || len(resp.Results) == 0 {
		return fmt.Sprintf("Web search for %q returned no results.", query)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Web search results for %q:\n", query)
	for i, r := range resp.Results {
		fmt.Fprintf(&b, "\n[%d] %s\nURL: %s\n", i+1, strings.TrimSpace(r.Title), strings.TrimSpace(r.URL))
		if r.PageAge != "" {
			fmt.Fprintf(&b, "Published: %s\n", r.PageAge)
		}
		if snippet := strings.TrimSpace(r.Snippet); snippet != "" {
			b.WriteString(snippet)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func responsesWebSearchCallItem(id, query, status string, resp *websearch.SearchResponse) map[string]any {
	action := map[string]any{"type": "search", "query": query}
	if status == "completed" {
		sources := make([]any, 0)
		if resp != nil {
			for _, r := range resp.Results {
				if u := strings.TrimSpace(r.URL); u != "" {
					sources = append(sources, map[string]any{"type": "url", "url": u})
				}
			}
		}
		action["sources"] = sources
	}
	return map[string]any{"id": id, "type": "web_search_call", "status": status, "action": action}
}

// ---------------------------------------------------------------------------
// Round bookkeeping shared by the stream and non-stream paths
// ---------------------------------------------------------------------------

type responsesWebSearchCall struct {
	callID string
	query  string
	item   map[string]any // the upstream function_call item, replayed as input
}

// responsesWebSearchEmulator runs the rounds behind one client request.
type responsesWebSearchEmulator struct {
	s        *OpenAIGatewayService
	c        *gin.Context
	account  *Account
	proxyURL string
	template *http.Request  // the first round's request: URL, headers, context
	request  map[string]any // the rewritten request; later rounds extend its input
	store    bool           // whether the upstream keeps responses (store is not false)

	baseInput []any // the client's input after the rewrite
	replay    []any // every round's output items, as input for the next round
	searches  int
	usage     map[string]any
	// emulatedSeen: the model called the emulated tool in some round, so the
	// client's terminal event is rebuilt from the stitched rounds.
	emulatedSeen bool
}

func newResponsesWebSearchEmulator(s *OpenAIGatewayService, c *gin.Context, account *Account, proxyURL string, template *http.Request, request map[string]any) *responsesWebSearchEmulator {
	em := &responsesWebSearchEmulator{s: s, c: c, account: account, proxyURL: proxyURL, template: template, request: request, store: true}
	if v, ok := request["store"].(bool); ok && !v {
		em.store = false
	}
	switch input := request["input"].(type) {
	case []any:
		em.baseInput = input
	case string:
		em.baseInput = []any{map[string]any{"role": "user", "content": input}}
	}
	return em
}

func isResponsesWebSearchFunctionCall(item map[string]any) bool {
	return item != nil &&
		strings.TrimSpace(firstNonEmptyString(item["type"])) == "function_call" &&
		strings.TrimSpace(firstNonEmptyString(item["name"])) == responsesWebSearchToolName
}

// isResponsesClientToolCall reports output items the client has to act on
// before the conversation can continue.
func isResponsesClientToolCall(item map[string]any) bool {
	switch strings.TrimSpace(firstNonEmptyString(item["type"])) {
	case "function_call", "custom_tool_call", "local_shell_call", "computer_call", "shell_call", "apply_patch_call", "mcp_approval_request", "tool_search_call":
		return !isResponsesWebSearchFunctionCall(item)
	}
	return false
}

func responsesWebSearchCallFromItem(item map[string]any) responsesWebSearchCall {
	call := responsesWebSearchCall{callID: strings.TrimSpace(firstNonEmptyString(item["call_id"])), item: item}
	var args struct {
		Query string `json:"query"`
	}
	if raw := firstNonEmptyString(item["arguments"]); raw != "" && json.Unmarshal([]byte(raw), &args) == nil {
		call.query = strings.TrimSpace(args.Query)
	}
	return call
}

// replayItem prepares an output item to be sent back as input. Output-only
// fields go; ids of items the upstream did not keep (store=false) go, except a
// reasoning item that carries its encrypted content. A reasoning item without
// it cannot be replayed when the upstream keeps nothing, so it is dropped.
func (em *responsesWebSearchEmulator) replayItem(item map[string]any) map[string]any {
	out := make(map[string]any, len(item))
	for k, v := range item {
		out[k] = v
	}
	delete(out, "status")
	itemType := strings.TrimSpace(firstNonEmptyString(item["type"]))
	if itemType == "reasoning" {
		if !em.store && firstNonEmptyString(item["encrypted_content"]) == "" {
			return nil
		}
		return out
	}
	if !em.store {
		delete(out, "id")
	}
	return out
}

// runSearches executes the round's emulated calls. onStart / onDone let the
// stream path show progress; both may be nil.
func (em *responsesWebSearchEmulator) runSearches(
	ctx context.Context, calls []responsesWebSearchCall,
	onStart func(id, query string), onDone func(id, query string, resp *websearch.SearchResponse),
) (outputs []any, clientItems []any) {
	for _, call := range calls {
		id := newResponsesWebSearchItemID()
		if onStart != nil {
			onStart(id, call.query)
		}
		var (
			resp *websearch.SearchResponse
			err  error
			text string
		)
		switch {
		case call.query == "":
			text = "Web search needs a non-empty query."
		default:
			resp, err = responsesWebSearchFunc(ctx, em.account, call.query)
			em.searches++
			text = formatResponsesWebSearchResults(call.query, resp, err)
			if err != nil {
				slog.Warn("responses web search emulation: search failed",
					"account_id", em.account.ID, "query", call.query, "error", err)
			}
		}
		responsesWebSearchResults.put(id, text)
		if onDone != nil {
			onDone(id, call.query, resp)
		}
		clientItems = append(clientItems, responsesWebSearchCallItem(id, call.query, "completed", resp))
		outputs = append(outputs, map[string]any{"type": "function_call_output", "call_id": call.callID, "output": text})
	}
	return outputs, clientItems
}

// nextRoundBody builds the request for the next round: the client's input,
// every round's output so far, and the search results.
func (em *responsesWebSearchEmulator) nextRoundBody(round int) ([]byte, error) {
	next := make(map[string]any, len(em.request))
	for k, v := range em.request {
		next[k] = v
	}
	input := make([]any, 0, len(em.baseInput)+len(em.replay))
	input = append(input, em.baseInput...)
	input = append(input, em.replay...)
	next["input"] = input
	if round >= responsesWebSearchMaxRounds {
		// The last round answers with what it has: no further tool calls.
		next["tool_choice"] = "none"
	}
	return marshalOpenAIUpstreamJSON(next)
}

func (em *responsesWebSearchEmulator) send(body []byte) (*http.Response, error) {
	req := cloneUpstreamRequestWithBody(em.template, body)
	return em.s.doOpenAIUpstream(req, em.proxyURL, em.account)
}

func (em *responsesWebSearchEmulator) addUsage(usage any) {
	m, ok := usage.(map[string]any)
	if !ok {
		return
	}
	if em.usage == nil {
		em.usage = map[string]any{}
	}
	sumUsageInto(em.usage, m)
}

func (em *responsesWebSearchEmulator) recordSearchCount() {
	if em.c != nil && em.searches > 0 {
		em.c.Set(ctxKeyResponsesWebSearchCalls, em.searches)
	}
}

// sumUsageInto adds the numbers of src into dst, recursing into objects
// (input_tokens_details, output_tokens_details, …).
func sumUsageInto(dst, src map[string]any) {
	for k, v := range src {
		switch val := v.(type) {
		case map[string]any:
			sub, _ := dst[k].(map[string]any)
			if sub == nil {
				sub = map[string]any{}
			}
			sumUsageInto(sub, val)
			dst[k] = sub
		default:
			if n, ok := usageNumber(v); ok {
				prev, _ := usageNumber(dst[k])
				dst[k] = json.Number(strconv.FormatInt(prev+n, 10))
			} else if _, exists := dst[k]; !exists {
				dst[k] = v
			}
		}
	}
}

func usageNumber(v any) (int64, bool) {
	switch n := v.(type) {
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i, true
		}
		if f, err := n.Float64(); err == nil {
			return int64(f), true
		}
	case float64:
		return int64(n), true
	case int:
		return int64(n), true
	case int64:
		return n, true
	}
	return 0, false
}

func cloneUpstreamRequestWithBody(template *http.Request, body []byte) *http.Request {
	req := template.Clone(template.Context())
	req.Body = io.NopCloser(bytes.NewReader(body))
	req.ContentLength = int64(len(body))
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	req.Header.Del("Content-Length")
	return req
}

func readUpstreamRequestBody(req *http.Request) ([]byte, error) {
	if req == nil || req.Body == nil {
		return nil, nil
	}
	if req.GetBody != nil {
		rc, err := req.GetBody()
		if err == nil {
			defer func() { _ = rc.Close() }()
			return io.ReadAll(rc)
		}
	}
	body, err := io.ReadAll(req.Body)
	_ = req.Body.Close()
	req.Body = io.NopCloser(bytes.NewReader(body))
	return body, err
}

// ---------------------------------------------------------------------------
// Entry point
// ---------------------------------------------------------------------------

// doOpenAIUpstreamWithWebSearchEmulation sends a /v1/responses request with
// the hosted web_search tool emulated (see the file comment). When the request
// cannot be rewritten it is sent unchanged.
func (s *OpenAIGatewayService) doOpenAIUpstreamWithWebSearchEmulation(
	c *gin.Context, account *Account, upstreamReq *http.Request, proxyURL string,
) (*http.Response, error) {
	if upstreamReq.Header.Get("Content-Encoding") != "" {
		return s.doOpenAIUpstream(upstreamReq, proxyURL, account)
	}
	raw, err := readUpstreamRequestBody(upstreamReq)
	if err != nil {
		return nil, fmt.Errorf("read upstream request body: %w", err)
	}
	var request map[string]any
	if err := decodeOpenAIJSONUseNumber(raw, &request); err != nil || !prepareResponsesWebSearchRequest(request) {
		return s.doOpenAIUpstream(cloneUpstreamRequestWithBody(upstreamReq, raw), proxyURL, account)
	}
	body, err := marshalOpenAIUpstreamJSON(request)
	if err != nil {
		return nil, fmt.Errorf("encode emulated web search request: %w", err)
	}
	em := newResponsesWebSearchEmulator(s, c, account, proxyURL, upstreamReq, request)
	resp, err := em.send(body)
	if err != nil || resp == nil || resp.StatusCode >= http.StatusBadRequest {
		return resp, err
	}
	if isEventStreamResponse(resp.Header) {
		reader, writer := io.Pipe()
		upstream := *resp // the rounds read the real body; the caller reads the pipe
		go em.stream(&upstream, writer)
		resp.Body = reader
		resp.ContentLength = -1
		resp.Header.Del("Content-Length")
		return resp, nil
	}
	combined, err := em.nonStream(resp)
	if err != nil {
		return nil, err
	}
	resp.Body = io.NopCloser(bytes.NewReader(combined))
	resp.ContentLength = int64(len(combined))
	resp.Header.Del("Content-Length")
	return resp, nil
}

// ---------------------------------------------------------------------------
// Non-stream rounds
// ---------------------------------------------------------------------------

func (em *responsesWebSearchEmulator) nonStream(first *http.Response) ([]byte, error) {
	ctx := em.template.Context()
	resp := first
	var (
		final       map[string]any
		firstID     string
		clientItems []any
	)
	for round := 1; ; round++ {
		raw, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("read upstream response: %w", err)
		}
		if resp.StatusCode >= http.StatusBadRequest {
			return nil, fmt.Errorf("web search emulation round %d: upstream %d: %s", round, resp.StatusCode,
				sanitizeUpstreamErrorMessage(strings.TrimSpace(extractUpstreamErrorMessage(raw))))
		}
		var body map[string]any
		if err := decodeOpenAIJSONUseNumber(raw, &body); err != nil {
			if round == 1 {
				return raw, nil // not JSON: hand it on as the upstream sent it
			}
			return nil, fmt.Errorf("decode upstream response: %w", err)
		}
		if round == 1 {
			firstID = firstNonEmptyString(body["id"])
		}
		em.addUsage(body["usage"])
		output, _ := body["output"].([]any)
		var calls []responsesWebSearchCall
		clientToolCall := false
		for _, raw := range output {
			item, _ := raw.(map[string]any)
			if isResponsesWebSearchFunctionCall(item) {
				calls = append(calls, responsesWebSearchCallFromItem(item))
			} else {
				clientItems = append(clientItems, raw)
				if isResponsesClientToolCall(item) {
					clientToolCall = true
				}
			}
			if item != nil {
				if replay := em.replayItem(item); replay != nil {
					em.replay = append(em.replay, replay)
				}
			}
		}
		final = body
		if len(calls) > 0 {
			em.emulatedSeen = true
		}
		if len(calls) == 0 || firstNonEmptyString(body["status"]) != "completed" || round >= responsesWebSearchMaxRounds {
			break
		}
		outputs, items := em.runSearches(ctx, calls, nil, nil)
		clientItems = append(clientItems, items...)
		em.replay = append(em.replay, outputs...)
		if clientToolCall {
			break
		}
		next, err := em.nextRoundBody(round + 1)
		if err != nil {
			return nil, err
		}
		if resp, err = em.send(next); err != nil {
			return nil, err
		}
	}
	em.recordSearchCount()
	if firstID != "" {
		final["id"] = firstID
	}
	if clientItems == nil {
		clientItems = []any{}
	}
	final["output"] = clientItems
	if em.usage != nil {
		final["usage"] = em.usage
	}
	return marshalOpenAIUpstreamJSON(final)
}

// ---------------------------------------------------------------------------
// Stream rounds
// ---------------------------------------------------------------------------

// responsesWebSearchStream is the client-facing side of the stitched stream.
type responsesWebSearchStream struct {
	w           *bufio.Writer
	seq         int
	nextIndex   int
	responseID  string
	clientItems []any
	pending     map[string]int // search item id -> its client output index
	err         error          // first write error: the client is gone
}

func (st *responsesWebSearchStream) writeEvent(payload []byte) (err error) {
	if st.err != nil {
		return st.err
	}
	defer func() {
		if err != nil {
			st.err = err
		}
	}()
	eventType := gjson.GetBytes(payload, "type").String()
	if gjson.GetBytes(payload, "sequence_number").Exists() || eventType != "" {
		if updated, err := sjson.SetBytes(payload, "sequence_number", st.seq); err == nil {
			payload = updated
		}
		st.seq++
	}
	if eventType != "" {
		if _, err := st.w.WriteString("event: " + eventType + "\n"); err != nil {
			return err
		}
	}
	if _, err := st.w.WriteString("data: "); err != nil {
		return err
	}
	if _, err := st.w.Write(payload); err != nil {
		return err
	}
	if _, err := st.w.WriteString("\n\n"); err != nil {
		return err
	}
	return st.w.Flush()
}

func (st *responsesWebSearchStream) writeJSONEvent(event map[string]any) error {
	payload, err := json.Marshal(event)
	if err != nil {
		return err
	}
	return st.writeEvent(payload)
}

// responsesWebSearchRound is what one upstream round left behind.
type responsesWebSearchRound struct {
	terminal       []byte // response.completed / incomplete / failed, or an error event
	terminalType   string
	calls          []responsesWebSearchCall
	clientToolCall bool
}

func (em *responsesWebSearchEmulator) stream(first *http.Response, pipe *io.PipeWriter) {
	st := &responsesWebSearchStream{w: bufio.NewWriterSize(pipe, 8*1024)}
	ctx := em.template.Context()
	resp := first
	for round := 1; ; round++ {
		result, err := em.relayRound(resp, round, st)
		_ = resp.Body.Close()
		if err != nil {
			em.recordSearchCount()
			_ = pipe.CloseWithError(err)
			return
		}
		if result.terminal == nil {
			em.recordSearchCount()
			_ = st.w.Flush()
			_ = pipe.Close()
			return
		}
		if len(result.calls) > 0 {
			em.emulatedSeen = true
		}
		canContinue := len(result.calls) > 0 && result.terminalType == "response.completed" &&
			round < responsesWebSearchMaxRounds && st.err == nil
		if canContinue {
			outputs, _ := em.runSearches(ctx, result.calls,
				func(id, query string) {
					index := st.nextIndex
					st.nextIndex++
					item := responsesWebSearchCallItem(id, query, "in_progress", nil)
					_ = st.writeJSONEvent(map[string]any{"type": "response.output_item.added", "output_index": index, "item": item})
					_ = st.writeJSONEvent(map[string]any{"type": "response.web_search_call.in_progress", "output_index": index, "item_id": id})
					_ = st.writeJSONEvent(map[string]any{"type": "response.web_search_call.searching", "output_index": index, "item_id": id})
					st.pendingIndex(id, index)
				},
				func(id, query string, resp *websearch.SearchResponse) {
					index := st.takeIndex(id)
					item := responsesWebSearchCallItem(id, query, "completed", resp)
					_ = st.writeJSONEvent(map[string]any{"type": "response.web_search_call.completed", "output_index": index, "item_id": id})
					_ = st.writeJSONEvent(map[string]any{"type": "response.output_item.done", "output_index": index, "item": item})
					st.clientItems = append(st.clientItems, item)
				})
			em.replay = append(em.replay, outputs...)
		}
		if !canContinue || result.clientToolCall {
			em.recordSearchCount()
			err := st.writeEvent(em.finalTerminal(result.terminal, st, round))
			if err == nil {
				_ = pipe.Close()
			} else {
				_ = pipe.CloseWithError(err)
			}
			return
		}
		next, err := em.nextRoundBody(round + 1)
		if err == nil {
			resp, err = em.send(next)
		}
		if err == nil && resp.StatusCode >= http.StatusBadRequest {
			raw, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			err = fmt.Errorf("upstream %d: %s", resp.StatusCode,
				sanitizeUpstreamErrorMessage(strings.TrimSpace(extractUpstreamErrorMessage(raw))))
		}
		if err != nil {
			em.recordSearchCount()
			failed := em.failedTerminal(st, err)
			if werr := st.writeEvent(failed); werr != nil {
				_ = pipe.CloseWithError(werr)
				return
			}
			_ = pipe.Close()
			return
		}
	}
}

// relayRound forwards one upstream round's events to the client: the emulated
// function call's events are held back, output indexes are renumbered, later
// rounds' response.created / in_progress are dropped, and the terminal event is
// returned instead of written.
func (em *responsesWebSearchEmulator) relayRound(resp *http.Response, round int, st *responsesWebSearchStream) (*responsesWebSearchRound, error) {
	maxLineSize := defaultMaxLineSize
	if em.s.cfg != nil && em.s.cfg.Gateway.MaxLineSize > 0 {
		maxLineSize = em.s.cfg.Gateway.MaxLineSize
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), maxLineSize)
	var cfg = em.s.cfg
	scanner.Split(newBoundedSSESplit(cfg, maxLineSize, nil))

	result := &responsesWebSearchRound{}
	upstreamToClient := map[int64]int{}
	emulated := map[int64]bool{}
	var completedOutput []any
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, ":") { // keepalive comment
			if st.err == nil {
				if _, err := st.w.WriteString(line + "\n\n"); err != nil {
					st.err = err
				} else if err := st.w.Flush(); err != nil {
					st.err = err
				}
			}
			if st.err != nil {
				return nil, st.err
			}
			continue
		}
		data, isData := extractOpenAISSEDataLine(line)
		if !isData {
			continue
		}
		payload := []byte(strings.TrimSpace(data))
		if !gjson.ValidBytes(payload) {
			continue // [DONE] and other non-JSON markers
		}
		eventType := gjson.GetBytes(payload, "type").String()
		switch eventType {
		case "response.created", "response.in_progress", "response.queued":
			if round == 1 {
				if st.responseID == "" {
					st.responseID = gjson.GetBytes(payload, "response.id").String()
				}
				if err := st.writeEvent(payload); err != nil {
					return nil, err
				}
			}
			continue
		case "response.completed", "response.incomplete", "response.failed", "error":
			result.terminal = append([]byte(nil), payload...)
			result.terminalType = eventType
			if out := gjson.GetBytes(payload, "response.output"); out.IsArray() {
				_ = json.Unmarshal([]byte(out.Raw), &completedOutput)
			}
			continue
		}
		indexResult := gjson.GetBytes(payload, "output_index")
		if !indexResult.Exists() {
			if err := st.writeEvent(payload); err != nil {
				return nil, err
			}
			continue
		}
		upstreamIndex := indexResult.Int()
		if eventType == "response.output_item.added" {
			var item map[string]any
			_ = decodeOpenAIJSONUseNumber([]byte(gjson.GetBytes(payload, "item").Raw), &item)
			if isResponsesWebSearchFunctionCall(item) {
				emulated[upstreamIndex] = true
				continue
			}
		}
		if emulated[upstreamIndex] {
			if eventType == "response.output_item.done" {
				var item map[string]any
				if decodeOpenAIJSONUseNumber([]byte(gjson.GetBytes(payload, "item").Raw), &item) == nil {
					result.calls = append(result.calls, responsesWebSearchCallFromItem(item))
					if replay := em.replayItem(item); replay != nil {
						em.replay = append(em.replay, replay)
					}
				}
			}
			continue
		}
		clientIndex, known := upstreamToClient[upstreamIndex]
		if !known {
			clientIndex = st.nextIndex
			st.nextIndex++
			upstreamToClient[upstreamIndex] = clientIndex
		}
		if updated, err := sjson.SetBytes(payload, "output_index", clientIndex); err == nil {
			payload = updated
		}
		if eventType == "response.output_item.done" {
			var item map[string]any
			if decodeOpenAIJSONUseNumber([]byte(gjson.GetBytes(payload, "item").Raw), &item) == nil {
				st.clientItems = append(st.clientItems, item)
				if isResponsesClientToolCall(item) {
					result.clientToolCall = true
				}
				if replay := em.replayItem(item); replay != nil {
					em.replay = append(em.replay, replay)
				}
			}
		}
		if err := st.writeEvent(payload); err != nil {
			return nil, err
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	// An upstream that lists the emulated call only in response.output (no
	// output_item events for it) still gets it run.
	if len(result.calls) == 0 && len(emulated) == 0 && result.terminalType == "response.completed" {
		for _, raw := range completedOutput {
			if item, ok := raw.(map[string]any); ok && isResponsesWebSearchFunctionCall(item) {
				result.calls = append(result.calls, responsesWebSearchCallFromItem(item))
				if replay := em.replayItem(item); replay != nil {
					em.replay = append(em.replay, replay)
				}
			}
		}
	}
	if result.terminal != nil {
		var resp map[string]any
		if decodeOpenAIJSONUseNumber([]byte(gjson.GetBytes(result.terminal, "response").Raw), &resp) == nil {
			em.addUsage(resp["usage"])
		}
	}
	return result, nil
}

// finalTerminal is the client's terminal event: the first round's response id,
// every round's client-visible output, the summed usage.
func (em *responsesWebSearchEmulator) finalTerminal(terminal []byte, st *responsesWebSearchStream, round int) []byte {
	if round == 1 && !em.emulatedSeen {
		return terminal
	}
	out := terminal
	if st.responseID != "" && gjson.GetBytes(out, "response.id").Exists() {
		out, _ = sjson.SetBytes(out, "response.id", st.responseID)
	}
	if gjson.GetBytes(out, "response").Exists() {
		items := st.clientItems
		if items == nil {
			items = []any{}
		}
		if updated, err := sjson.SetBytes(out, "response.output", items); err == nil {
			out = updated
		}
		if em.usage != nil {
			if updated, err := sjson.SetBytes(out, "response.usage", em.usage); err == nil {
				out = updated
			}
		}
	}
	return out
}

func (em *responsesWebSearchEmulator) failedTerminal(st *responsesWebSearchStream, cause error) []byte {
	items := st.clientItems
	if items == nil {
		items = []any{}
	}
	response := map[string]any{
		"id":     st.responseID,
		"object": "response",
		"status": "failed",
		"error":  map[string]any{"code": "server_error", "message": "web search emulation: " + cause.Error()},
		"output": items,
	}
	if em.usage != nil {
		response["usage"] = em.usage
	}
	payload, _ := json.Marshal(map[string]any{"type": "response.failed", "response": response})
	return payload
}

// pendingIndex / takeIndex keep the client output index a search item got when
// it was announced, for its completion events.
func (st *responsesWebSearchStream) pendingIndex(id string, index int) {
	if st.pending == nil {
		st.pending = map[string]int{}
	}
	st.pending[id] = index
}

func (st *responsesWebSearchStream) takeIndex(id string) int {
	index, ok := st.pending[id]
	if !ok {
		index = st.nextIndex
		st.nextIndex++
	}
	delete(st.pending, id)
	return index
}
