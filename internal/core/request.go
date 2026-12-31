package core

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// modelRequest is what the gateway needs to know about a model request from a container,
// read once from its body.
type modelRequest struct {
	Model      string
	Tools      []map[string]any
	MCPServers []any
	Compaction bool     // OpenCode's request to summarise the conversation
	CompactAsk bool     // 2.x's ask for a summary with the agent's tools: /compact's, or a user who wrote those words (the gateway tells them apart)
	Keys       []string // its top-level fields
	Remote     string   // content the vendor would fetch or look up itself (a URL, a stored file)

	// HasMCPServers: the request names vendor-side MCP servers in any form
	HasMCPServers bool
}

// parseRequest reads a model request. Top-level fields may appear once, in one spelling:
// vendors' parsers differ on duplicates and case, so a body that reads one way here and
// another way there is refused.
func parseRequest(kind, suffix string, body []byte) (*modelRequest, error) {
	r := &modelRequest{}
	if kind == KindGoogle { // the model is in the path: /models/<name>:<method>
		if name, _, ok := strings.Cut(strings.TrimPrefix(suffix, "/models/"), ":"); ok {
			r.Model = name
		}
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return r, nil
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, fmt.Errorf("the request isn't a JSON object")
	}
	seen := map[string]bool{}
	var messages json.RawMessage
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("the request isn't JSON")
		}
		key, _ := t.(string)
		lk := strings.ToLower(key)
		if seen[lk] {
			return nil, fmt.Errorf("the request repeats %q", key)
		}
		seen[lk] = true
		r.Keys = append(r.Keys, key)
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, fmt.Errorf("the request isn't JSON")
		}
		switch lk {
		case "model", "tools", "mcp_servers":
			if key != lk {
				return nil, fmt.Errorf("the request spells %q oddly", key)
			}
		}
		switch key {
		case "model":
			if kind != KindGoogle && json.Unmarshal(raw, &r.Model) != nil {
				return nil, fmt.Errorf("model isn't a string")
			}
		case "tools":
			if json.Unmarshal(raw, &r.Tools) != nil {
				return nil, fmt.Errorf("tools isn't a list of objects")
			}
		case "mcp_servers":
			_ = json.Unmarshal(raw, &r.MCPServers)
			if t := bytes.TrimSpace(raw); string(t) != "null" && string(t) != "[]" {
				r.HasMCPServers = true // (anything but nothing: an object, a list, a string)
			}
		case "messages", "input", "contents":
			messages = raw
		}
		switch lk { // content the vendor would read: the conversation and the system prompt
		case "messages", "input", "contents", "system", "systeminstruction", "system_instruction":
			if r.Remote == "" {
				var v any
				if json.Unmarshal(raw, &v) == nil {
					r.Remote = remoteContent(v, kind == KindOpenRouter)
				}
			}
		}
	}
	if kind == KindOpenAI { // (OpenCode sends none there: an agent could, to hide a tool the project refuses)
		var items []struct {
			Type  string           `json:"type"`
			Tools []map[string]any `json:"tools"`
		}
		if bytes.Contains(messages, []byte("additional_tools")) && json.Unmarshal(messages, &items) == nil {
			for _, it := range items {
				r.Tools = append(r.Tools, it.Tools...)
			}
		}
	}
	ask, lead := compactionPrompt(messages)
	r.Compaction = len(r.Tools) == 0 && (ask || lead)
	r.CompactAsk = len(r.Tools) > 0 && ask
	return r, nil
}

// sideRoute: a request that may repeat a step's tools and conversation but is never the step
// or the compaction itself (counting tokens, Anthropic's other /messages/... routes).
func sideRoute(kind, suffix string) bool {
	switch kind {
	case KindAnthropic:
		return suffix != "/messages"
	case KindGoogle:
		return strings.HasSuffix(suffix, ":countTokens")
	}
	return false
}

// notContent are keys under which a request carries tool calls, tool results and the
// vendor's own output (citations), not content the vendor would fetch: the agent's tools use
// those, and history repeats them.
// writtenText are keys whose strings are what someone wrote (a URL in them is just text).
var writtenText = map[string]bool{"text": true, "thinking": true, "reasoning": true, "signature": true, "type": true, "filename": true, "name": true}

var notContent = map[string]bool{"input": true, "arguments": true, "args": true, "response": true,
	"functioncall": true, "function_call": true, "functionresponse": true, "function_response": true,
	"annotations": true, "citations": true, "output": true}

// remoteContent finds content the vendor would fetch or look up on its side rather than
// receive inline: on a typed content part (and the objects it holds, like image_url or
// source), any URL, URI or file id that isn't inline data; Google's fileData; a reference to
// a stored item. Strict (OpenRouter, which fetches file_data given as a URL): also any
// http(s) value in a typed part, other than the text a person or model wrote.
func remoteContent(v any, strict bool) string {
	remote := func(k string, x any) bool {
		lk := strings.ToLower(k)
		s, isStr := x.(string)
		if !isStr || s == "" || strings.HasPrefix(s, "data:") {
			return false
		}
		if strict && !writtenText[lk] {
			if ls := strings.ToLower(strings.TrimSpace(s)); strings.HasPrefix(ls, "http://") || strings.HasPrefix(ls, "https://") || lk == "file_data" {
				return true
			}
		}
		return strings.HasSuffix(lk, "url") || strings.HasSuffix(lk, "uri") || lk == "file_id" || lk == "fileid"
	}
	switch t := v.(type) {
	case []any:
		for _, x := range t {
			if r := remoteContent(x, strict); r != "" {
				return r
			}
		}
	case map[string]any:
		typ, typed := t["type"].(string)
		if typ == "item_reference" {
			return "a stored item"
		}
		// a tool's call or result, or the vendor's own citation: its own fields aren't
		// content, but content it holds (an image in a tool result) is looked at below
		own := strings.HasSuffix(typ, "_result") || strings.HasSuffix(typ, "_call") || strings.HasSuffix(typ, "citation")
		if typed && !own {
			for k, x := range t {
				if notContent[strings.ToLower(k)] {
					continue
				}
				if remote(k, x) {
					return "content by URL or id (" + k + ")"
				}
				if inner, ok := x.(map[string]any); ok {
					for ik, ix := range inner {
						if remote(ik, ix) {
							return "content by URL or id (" + k + "." + ik + ")"
						}
					}
				}
			}
		}
		for _, k := range []string{"fileData", "file_data"} { // Google parts (an OpenAI file_data string is inline)
			if fd, ok := t[k].(map[string]any); ok && (remote("uri", fd["fileUri"]) || remote("uri", fd["file_uri"])) {
				return "a file by URI"
			}
		}
		for k, x := range t {
			if notContent[strings.ToLower(k)] {
				continue
			}
			if r := remoteContent(x, strict); r != "" {
				return r
			}
		}
	}
	return ""
}

// compactionPrompt tells OpenCode's compaction request (the request's tools tell more):
//   - ask, 2.x: a user message asking for the summary, starting with compactionAsk, after the
//     conversation (flattened into one user message when it compacts by itself, with no tools;
//     as it was, with the agent's tools, for /compact); when the model's summary missed its
//     template, one more message asks again (so the ask is the last message or the one before).
//   - lead, 1.19 (no tools): its last message is the user's, and its text starts with the
//     conversation in <conversation> tags, led by compactionLead (1.19.6; earlier builds
//     started with the tag). Kept while containers from before 2.x may still compact.
func compactionPrompt(messages json.RawMessage) (ask, lead bool) {
	var list []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
		Parts   []struct {
			Text string `json:"text"`
		} `json:"parts"` // Google
	}
	if json.Unmarshal(messages, &list) != nil || len(list) == 0 {
		return false, false
	}
	userText := func(i int) string { // its first text, "" for none or not the user's
		if i < 0 || list[i].Role != "user" {
			return ""
		}
		m, text := list[i], ""
		if len(m.Parts) > 0 {
			text = m.Parts[0].Text
		} else if json.Unmarshal(m.Content, &text) != nil {
			var blocks []struct {
				Text string `json:"text"`
			}
			if json.Unmarshal(m.Content, &blocks) == nil && len(blocks) > 0 {
				text = blocks[0].Text
			}
		}
		return text
	}
	n := len(list)
	ask = strings.HasPrefix(userText(n-1), compactionAsk) || strings.HasPrefix(userText(n-2), compactionAsk)
	lead = strings.HasPrefix(strings.TrimLeft(strings.TrimPrefix(userText(n-1), compactionLead), " \n"), "<conversation>\n")
	return ask, lead
}

const (
	compactionAsk  = "You MUST summarize the conversation above into a structured summary" // 2.x (2.4.3 to 2.6.7)
	compactionLead = "Here is the conversation so far:"                                    // 1.19.6
)

// openRouterFields are the top-level fields a chat completion to OpenRouter may carry
// (prompt_cache_key: OpenCode's OpenRouter package sends its session as a cache hint).
var openRouterFields = map[string]bool{}

func init() {
	for _, f := range strings.Fields(`model messages tools tool_choice stream stream_options usage reasoning
		max_tokens max_completion_tokens temperature top_p top_k frequency_penalty presence_penalty
		repetition_penalty min_p seed stop response_format parallel_tool_calls logprobs top_logprobs user
		prompt_cache_key`) {
		openRouterFields[f] = true
	}
}

// searchFields are request fields that make a vendor search or browse the web.
// previous_response_id reads conversation state the vendor stored (other projects' too,
// under the same key).
var searchFields = []string{"web_search_options", "plugins", "search_parameters", "previous_response_id", "conversation", "cachedContent", "cached_content"}

// check enforces the chat's side of a request. It must name the chat's own model (so usage
// and costs are the chat's), and in projects without full internet it may not ask the
// vendor to run tools or searches on its side: those would reach the internet around the
// project's network policy.
func (r *modelRequest) check(kind, model string, openNetwork bool) error {
	if r.Model != "" && r.Model != model {
		return fmt.Errorf("this chat uses %s, not %s", model, r.Model)
	}
	if kind == KindAnthropic { // what costs more per request is the user's to choose (Switchboard sets it)
		for _, k := range r.Keys {
			if lk := strings.ToLower(k); lk == "service_tier" || lk == "speed" {
				return fmt.Errorf("%q is set by Switchboard, not the agent", k)
			}
		}
	}
	if kind == KindOpenRouter {
		// Only what a chat needs, on every network: OpenRouter's routing (provider, models,
		// route, preset, transforms) could reach other models, and its plugins (web search,
		// file parsing) run and are paid per result on its side.
		if r.Model == "" {
			return fmt.Errorf("the request names no model")
		}
		for _, k := range r.Keys {
			if !openRouterFields[k] {
				return fmt.Errorf("%q isn't forwarded to OpenRouter", k)
			}
		}
		// the chat's own functions only: any other tool is one OpenRouter runs on its side
		for _, t := range r.Tools {
			if t["type"] != "function" {
				return fmt.Errorf("OpenRouter's %v tool isn't forwarded: only the chat's own (function) tools are", t["type"])
			}
		}
	}
	// Remote MCP servers are added in Switchboard's settings (the control plane calls them),
	// never by the agent: a vendor-side MCP server is refused on every network.
	if r.HasMCPServers || r.mcpTool() {
		return fmt.Errorf("remote MCP servers are added in Switchboard's settings, not by the agent")
	}
	if openNetwork {
		return nil
	}
	if kind == KindOpenRouter && strings.HasSuffix(model, ":online") {
		return fmt.Errorf("%s searches the web on OpenRouter's side: that needs a project with full internet access", model)
	}

	if r.Remote != "" {
		return fmt.Errorf("the vendor would fetch %s itself: that needs a project with full internet access (send it inline)", r.Remote)
	}
	for _, k := range r.Keys {
		for _, f := range searchFields {
			if strings.EqualFold(k, f) {
				return fmt.Errorf("vendor web search needs a project with full internet access")
			}
		}
	}
	for _, t := range r.Tools {
		if kind == KindGoogle {
			for k := range t {
				if k != "functionDeclarations" && k != "function_declarations" {
					return fmt.Errorf("the vendor's %s tool needs a project with full internet access", k)
				}
			}
			continue
		}
		typ, hasType := t["type"].(string)
		_, custom := t["input_schema"] // Anthropic's own tools have no type
		switch {
		case hasType && (typ == "function" || typ == "custom"):
		case !hasType && custom:
		default:
			return fmt.Errorf("the vendor's %v tool needs a project with full internet access", t["type"])
		}
	}
	return nil
}

// mcpTool: the request asks the vendor to run an MCP server of its own (OpenAI's tool type
// "mcp", in any case).
func (r *modelRequest) mcpTool() bool {
	for _, t := range r.Tools {
		if typ, ok := t["type"].(string); ok && strings.EqualFold(strings.TrimSpace(typ), "mcp") {
			return true
		}
	}
	return false
}
