package core

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// --- classification -----------------------------------------------------------

// sumTokens is one category's estimate in tokens.
func sumTokens(b *bucket) int64 { return b.tokens() }

// TestClassifyAnthropic walks an Anthropic /v1/messages body through parse + classify and
// checks every category lands in the right bucket, at the right size: the system prompt
// split from the instructions at the "Instructions from:" marker (OpenCode's date tail
// going back to the system), OpenCode's tools apart from Switchboard's MCP tools, the
// conversation from the tool result.
func TestClassifyAnthropic(t *testing.T) {
	base := strings.Repeat("a", 100)
	agents := strings.Repeat("b", 300)
	instrPrefix := "Instructions from: /p/AGENTS.md\n"
	sysBlock1 := instrPrefix + agents + "\nToday's date: 2026-12-08"
	readTool := map[string]any{"name": "read", "description": strings.Repeat("d", 50), "input_schema": map[string]any{"type": "object"}}
	mcpTool := map[string]any{"name": "switchboard_web_search", "description": strings.Repeat("e", 60), "input_schema": map[string]any{"type": "object"}}
	readBytes, _ := json.Marshal(readTool)
	mcpBytes, _ := json.Marshal(mcpTool)

	body := fmt.Sprintf(`{"model":"claude","system":[{"type":"text","text":%q},{"type":"text","text":%q}],`+
		`"messages":[`+
		`{"role":"user","content":[{"type":"text","text":"hello there"}]},`+
		`{"role":"assistant","content":[{"type":"tool_use","id":"1","name":"read","input":{"path":"src/x.go"}}]},`+
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"1","content":"the file contents"}]}],`+
		`"tools":[%s,%s]}`, base, sysBlock1, string(readBytes), string(mcpBytes))

	est := classifyBody(KindAnthropic, []byte(body))

	// system: the base block (100) plus OpenCode's date tail back from the instructions
	wantSys := int64(len(base) + len("\nToday's date: 2026-12-08"))
	if est.system.bytes != wantSys {
		t.Errorf("system bytes %d, want %d", est.system.bytes, wantSys)
	}
	// instructions: the marker line + the AGENTS.md body, up to (not including) the date tail
	wantInstr := int64(len(instrPrefix) + len(agents))
	if est.instructions.bytes != wantInstr {
		t.Errorf("instructions bytes %d, want %d", est.instructions.bytes, wantInstr)
	}
	if est.agentTools.bytes != int64(len(readBytes)) {
		t.Errorf("agent_tools bytes %d, want %d", est.agentTools.bytes, len(readBytes))
	}
	if est.mcpServers.bytes != int64(len(mcpBytes)) {
		t.Errorf("mcp_tools bytes %d, want %d", est.mcpServers.bytes, len(mcpBytes))
	}
	// conversation: "hello there" (11) + the tool_use input bytes; tool result is separate
	if est.conversation.bytes <= 0 || est.toolResults.bytes == 0 {
		t.Errorf("conversation %d, tool_results %d; both should be counted", est.conversation.bytes, est.toolResults.bytes)
	}
	if sumTokens(&est.toolResults) < int64(len("the file contents"))/4 {
		t.Errorf("tool_results too small: %d", sumTokens(&est.toolResults))
	}
}

// TestClassifyOpenAI does the same for an OpenAI-style /chat/completions body: the system
// prompt is a message, tool results are role:"tool" messages, assistant tool_calls count as
// conversation.
func TestClassifyOpenAI(t *testing.T) {
	agents := strings.Repeat("b", 300)
	sys := "You are base.\nInstructions from: /p/AGENTS.md\n" + agents + "\nToday's date: 2026-12-08"
	readTool := map[string]any{"type": "function", "function": map[string]any{"name": "read", "description": strings.Repeat("d", 50), "parameters": map[string]any{"type": "object"}}}
	mcpTool := map[string]any{"type": "function", "function": map[string]any{"name": "switchboard_web_search", "description": strings.Repeat("e", 60), "parameters": map[string]any{"type": "object"}}}
	readBytes, _ := json.Marshal(readTool)
	mcpBytes, _ := json.Marshal(mcpTool)

	body := fmt.Sprintf(`{"model":"m","messages":[`+
		`{"role":"system","content":%q},`+
		`{"role":"user","content":"hello there"},`+
		`{"role":"assistant","content":null,"tool_calls":[{"id":"1","type":"function","function":{"name":"read","arguments":"{\"path\":\"x\"}"}}]},`+
		`{"role":"tool","tool_call_id":"1","content":"the file contents"}],`+
		`"tools":[%s,%s]}`, sys, string(readBytes), string(mcpBytes))

	est := classifyBody(KindCompatible, []byte(body))

	if est.instructions.bytes != int64(len("Instructions from: /p/AGENTS.md\n")+len(agents)) {
		t.Errorf("instructions bytes %d, want the marker line + body", est.instructions.bytes)
	}
	if est.system.bytes != int64(len("You are base.\n"))+int64(len("\nToday's date: 2026-12-08")) {
		t.Errorf("system bytes %d, want the base + the date tail", est.system.bytes)
	}
	if est.agentTools.bytes != int64(len(readBytes)) || est.mcpServers.bytes != int64(len(mcpBytes)) {
		t.Errorf("tools: agent %d (want %d), mcp %d (want %d)", est.agentTools.bytes, len(readBytes), est.mcpServers.bytes, len(mcpBytes))
	}
	if est.conversation.bytes <= 0 || est.toolResults.bytes <= 0 {
		t.Errorf("conversation %d, tool_results %d; both should be counted", est.conversation.bytes, est.toolResults.bytes)
	}
}

// TestClassifyGoogle does the same for a generateContent body: systemInstruction parts,
// functionCall/functionResponse parts, and functionDeclarations.
func TestClassifyGoogle(t *testing.T) {
	base := strings.Repeat("a", 100)
	agents := strings.Repeat("b", 300)
	readDecl := map[string]any{"name": "read", "description": strings.Repeat("d", 50)}
	mcpDecl := map[string]any{"name": "switchboard_web_search", "description": strings.Repeat("e", 60)}
	readBytes, _ := json.Marshal(readDecl)
	mcpBytes, _ := json.Marshal(mcpDecl)

	body := fmt.Sprintf(`{"model":"m",`+
		`"systemInstruction":{"parts":[{"text":%q},{"text":"Instructions from: /p/AGENTS.md\n%s\nToday's date: 2026-12-08"}]},`+
		`"contents":[`+
		`{"role":"user","parts":[{"text":"hello there"}]},`+
		`{"role":"model","parts":[{"functionCall":{"name":"read","args":{"path":"x"}}}]},`+
		`{"role":"user","parts":[{"functionResponse":{"name":"read","response":{"output":"the file contents"}}}]}],`+
		`"tools":[{"functionDeclarations":[%s,%s]}]}`, base, agents, string(readBytes), string(mcpBytes))

	est := classifyBody(KindGoogle, []byte(body))

	if est.instructions.bytes != int64(len("Instructions from: /p/AGENTS.md\n")+len(agents)) {
		t.Errorf("instructions bytes %d, want the marker line + body", est.instructions.bytes)
	}
	if est.system.bytes != int64(len(base))+int64(len("\nToday's date: 2026-12-08")) {
		t.Errorf("system bytes %d, want the base part + the date tail", est.system.bytes)
	}
	if est.agentTools.bytes != int64(len(readBytes)) || est.mcpServers.bytes != int64(len(mcpBytes)) {
		t.Errorf("tools: agent %d (want %d), mcp %d (want %d)", est.agentTools.bytes, len(readBytes), est.mcpServers.bytes, len(mcpBytes))
	}
	if est.conversation.bytes <= 0 || est.toolResults.bytes <= 0 {
		t.Errorf("conversation %d, tool_results %d; both should be counted", est.conversation.bytes, est.toolResults.bytes)
	}
}

// An inline attachment is counted at the fixed estimate, in the bucket it sits in, and
// never by the base64's length (which would dwarf the whole conversation).
func TestClassifyAttachmentFixedEstimate(t *testing.T) {
	huge := strings.Repeat("Z", 400_000) // ~400 KB of "base64"
	body := fmt.Sprintf(`{"model":"c","messages":[`+
		`{"role":"user","content":[{"type":"text","text":"look at this"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":%q}}]},`+
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"1","content":[{"type":"image","source":{"type":"base64","data":%q}}]}]}],`+
		`"tools":[{"name":"read"}]}`, huge, huge)
	est := classifyBody(KindAnthropic, []byte(body))
	// the user message's image counts with the conversation, the tool result's with the results
	if est.conversation.attach != 1 {
		t.Errorf("conversation attachments %d, want 1", est.conversation.attach)
	}
	if est.toolResults.attach != 1 {
		t.Errorf("tool_results attachments %d, want 1", est.toolResults.attach)
	}
	// and neither bucket is swamped: the conversation is text (9) + one attachment's estimate
	if got := sumTokens(&est.conversation); got != int64(len("look at this"))/4+attachmentTokens {
		t.Errorf("conversation tokens %d, want text/4 + %d", got, attachmentTokens)
	}
}

// A request with no marker leaves everything in the system bucket (the plan's fallback when
// an OpenCode build wraps the instruction files differently).
func TestClassifyNoMarkerFallsBackToSystem(t *testing.T) {
	body := `{"model":"claude","system":[{"type":"text","text":"just a system prompt, no instructions"}],` +
		`"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"read"}]}`
	est := classifyBody(KindAnthropic, []byte(body))
	if est.instructions.bytes != 0 {
		t.Errorf("instructions %d, want 0 without the marker", est.instructions.bytes)
	}
	if est.system.bytes == 0 {
		t.Error("system empty; the whole prompt should be there")
	}
}

// --- scaling ------------------------------------------------------------------

// The scaled categories keep their proportions and add up to exactly the vendor's input.
func TestScaleBreakdownSumsToVendorInput(t *testing.T) {
	est := &categoryEstimate{}
	est.system.bytes = 4_000        // 1000 tokens
	est.instructions.bytes = 24_000 // 6000
	est.agentTools.bytes = 20_000   // 5000
	est.mcpServers.bytes = 8_000    // 2000
	est.conversation.bytes = 40_000 // 10000
	est.toolResults.bytes = 4_000   // 1000
	var total int64
	for _, b := range est.order() {
		total += b.tokens()
	}
	if total != 25_000 {
		t.Fatalf("estimate total %d, want 25000", total)
	}
	// vendor input = input + cached + cacheWrite = 60000 + 30000 + 10000 = 100000
	u := tokenUsage{input: 60_000, cached: 30_000, cacheWrite: 10_000}
	const vendor int64 = 100_000
	bd := scaleBreakdown(est, u)
	if bd == nil {
		t.Fatal("nil breakdown")
	}
	sum := bd.System + bd.Instructions + bd.AgentTools + bd.MCPServers + bd.Conversation + bd.ToolResults
	if sum != vendor {
		t.Errorf("categories sum to %d, want exactly %d", sum, vendor)
	}
	// proportions held (conversation was 40% of the estimate): within a token or two
	if bd.Conversation < vendor*2/5-100 || bd.Conversation > vendor*2/5+100 {
		t.Errorf("conversation %d, want about %d (40%%)", bd.Conversation, vendor*2/5)
	}
	// the cache split is the vendor's exact numbers, and sums to the same total
	if bd.Cached != 30_000 || bd.New != 70_000 {
		t.Errorf("cache split %d/%d, want 30000/70000", bd.Cached, bd.New)
	}
	if bd.Cached+bd.New != sum {
		t.Errorf("cached+new %d != categories %d", bd.Cached+bd.New, sum)
	}
}

// Nothing to fit: no reported input, or nothing classified.
func TestScaleBreakdownNilCases(t *testing.T) {
	est := &categoryEstimate{conversation: bucket{bytes: 4000}}
	if scaleBreakdown(est, tokenUsage{}) != nil {
		t.Error("zero input should give no breakdown")
	}
	if scaleBreakdown(est, tokenUsage{input: -5}) != nil {
		t.Error("negative input should give no breakdown")
	}
	if scaleBreakdown(nil, tokenUsage{input: 100}) != nil {
		t.Error("nil estimate should give no breakdown")
	}
	empty := &categoryEstimate{}
	if scaleBreakdown(empty, tokenUsage{input: 100}) != nil {
		t.Error("nothing classified should give no breakdown")
	}
}

// The wire shape: the field names the clients decode, and the breakdown omitted when there
// is none (an older server's stats stay as they were).
func TestChatStatsWireShape(t *testing.T) {
	b, err := json.Marshal(ChatStats{Model: "m", Context: 100, Limit: 1000, Output: 10,
		Breakdown: &ContextBreakdown{System: 1, Instructions: 2, AgentTools: 3, MCPServers: 4, Conversation: 5, ToolResults: 6, Cached: 7, New: 8},
		CompactAt: 925, CompactKind: "summary"})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	bd, ok := m["breakdown"].(map[string]any)
	if !ok {
		t.Fatalf("no breakdown object in %s", b)
	}
	// the six categories and the cache split, exactly the names the clients decode
	for _, k := range []string{"system", "instructions", "agent_tools", "mcp_tools", "conversation", "tool_results", "cached", "new"} {
		if _, ok := bd[k]; !ok {
			t.Errorf("breakdown lacks %q: %s", k, b)
		}
	}
	if m["compact_at"] != float64(925) || m["compact_kind"] != "summary" {
		t.Errorf("stats lack compact_at/compact_kind: %s", b)
	}
	// the cache split lives in the breakdown, not at the top level
	for _, k := range []string{"cached", "cache_write"} {
		if _, ok := m[k]; ok {
			t.Errorf("stats should not carry top-level %q: %s", k, b)
		}
	}
	// no breakdown: the field is omitted, not null
	b2, _ := json.Marshal(ChatStats{Model: "m"})
	if strings.Contains(string(b2), "breakdown") || strings.Contains(string(b2), "compact_") {
		t.Errorf("no breakdown or threshold: both omitted, got %s", b2)
	}
}

// --- gateway integration ------------------------------------------------------

// breakdownSetup is a chat on a model with a known window, its provider at baseURL, ready
// for gateway steps.
func breakdownSetup(t *testing.T, kind, baseURL string, window int) (*Engine, *store.Thread) {
	t.Helper()
	return breakdownChat(t, kind, baseURL, window, "sub")
}

// breakdownChat is breakdownSetup for a chat of a kind: "sub" (an agent) or "orchestrator".
func breakdownChat(t *testing.T, kind, baseURL string, window int, chatKind string) (*Engine, *store.Thread) {
	t.Helper()
	e := newTestEngine(t)
	pv, _ := e.st.CreateProvider("P", kind, baseURL, "k")
	_ = e.st.SyncModels(pv.ID, []string{"m"}, map[string]store.Caps{"m": {Context: window}})
	p := &store.Project{Name: "p", DefaultModel: pv.ID + "/m"}
	_ = e.st.CreateProject(p)
	th := &store.Thread{ProjectID: p.ID, Kind: chatKind, ModelID: pv.ID + "/m"}
	_ = e.st.CreateThread(th)
	return e, th
}

// A fake OpenAI-compatible vendor that reports usage, so the gateway meters a step.
func usageVendor(t *testing.T, prompt, cached, completion int64) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":%d,"completion_tokens":%d,"prompt_tokens_details":{"cached_tokens":%d}}}`, prompt, completion, cached)
	}))
}

// An agent step's stats carry the breakdown (summing to the vendor's input) and the
// compaction threshold; a side request (no tools) leaves them untouched.
func TestGatewayBreakdownAndCompactAt(t *testing.T) {
	srv := usageVendor(t, 1000, 400, 50)
	t.Cleanup(srv.Close)
	e, th := breakdownSetup(t, KindCompatible, srv.URL+"/v1", 1_000_000)

	gw := newGateway(e, th.ID)
	send := func(body string) int {
		rec := httptest.NewRecorder()
		gw.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)))
		return rec.Code
	}
	// an agent step: tools present
	step := `{"model":"m","messages":[{"role":"user","content":"hello"}],"tools":[{"type":"function","function":{"name":"read","parameters":{}}}]}`
	if code := send(step); code != 200 {
		t.Fatalf("step: %d", code)
	}
	s, ok := e.Stats(th.ID)
	if !ok {
		t.Fatal("no stats after the step")
	}
	if s.Context != 1050 { // prompt 1000 + completion 50
		t.Errorf("context %d, want 1050", s.Context)
	}
	if s.Output != 50 {
		t.Errorf("output %d, want 50", s.Output)
	}
	if s.Breakdown == nil {
		t.Fatal("no breakdown after an agent step")
	}
	sum := s.Breakdown.System + s.Breakdown.Instructions + s.Breakdown.AgentTools + s.Breakdown.MCPServers + s.Breakdown.Conversation + s.Breakdown.ToolResults
	if sum != 1000 {
		t.Errorf("breakdown sums to %d, want the vendor's input 1000", sum)
	}
	// the vendor's exact cache split: 400 read from cache, 600 new (input + cache writes)
	if s.Breakdown.Cached != 400 || s.Breakdown.New != 600 {
		t.Errorf("cache split %d/%d, want 400/600", s.Breakdown.Cached, s.Breakdown.New)
	}
	if s.Breakdown.Cached+s.Breakdown.New != sum {
		t.Errorf("cached+new %d != categories %d", s.Breakdown.Cached+s.Breakdown.New, sum)
	}
	// compact_at: 1M window, reserve 75000 → 925000
	if s.CompactAt != 925_000 || s.CompactKind != "summary" {
		t.Errorf("compact_at %d %q, want 925000 summary", s.CompactAt, s.CompactKind)
	}

	// a side request (no tools): the breakdown and threshold stay as the step left them
	if code := send(`{"model":"m","messages":[{"role":"user","content":"title please"}]}`); code != 200 {
		t.Fatalf("side: %d", code)
	}
	s2, _ := e.Stats(th.ID)
	if s2.Breakdown == nil || *s2.Breakdown != *s.Breakdown {
		t.Errorf("side request changed the breakdown: %+v vs %+v", s2.Breakdown, s.Breakdown)
	}
	if s2.CompactAt != s.CompactAt {
		t.Errorf("side request changed compact_at: %d vs %d", s2.CompactAt, s.CompactAt)
	}
}

// A vendor that reports no input leaves the breakdown absent (the estimates have nothing to
// fit to), while the rest of the stats still land.
func TestGatewayBreakdownAbsentWithoutUsage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`) // no usage
	}))
	t.Cleanup(srv.Close)
	e, th := breakdownSetup(t, KindCompatible, srv.URL+"/v1", 200_000)

	rec := httptest.NewRecorder()
	newGateway(e, th.ID).ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"read","parameters":{}}}]}`)))
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	s, ok := e.Stats(th.ID)
	if !ok {
		t.Fatal("no stats")
	}
	if s.Breakdown != nil {
		t.Errorf("breakdown %+v, want nil without reported input", s.Breakdown)
	}
	// the threshold is still there (it comes from the model's window, not the usage)
	if s.CompactAt <= 0 {
		t.Errorf("compact_at %d, want a threshold even without usage", s.CompactAt)
	}
}

// --- calibration against the measured anchors ---------------------------------

// The len/4 estimator, applied to the real fixed-overhead artifacts (the rendered AGENTS.md
// and the tool schemas a coordinator is served), lands within a wide factor of the tokens
// PR #25 measured them at (system 1,866 / AGENTS.md 6,792 / 51 tool schemas 9,485). This
// pins the estimator's accuracy so a change that skews it is caught; the absolute figures
// drift with the project's memory, so the check is a band, not an equality.
func TestEstimatorCalibrationBand(t *testing.T) {
	e := newTestEngine(t)
	pv, _ := e.st.CreateProvider("local", "openai-compatible", "http://127.0.0.1:1/v1", "")
	_ = e.st.SyncModels(pv.ID, []string{"big"}, map[string]store.Caps{"big": {Context: 1_000_000}})
	p := &store.Project{Name: "Switchboard", DefaultModel: pv.ID + "/big", Network: "open",
		Repos: []store.Repo{{Name: "switchboard", URL: "https://example.invalid/sb.git", Branch: "master"}}}
	_ = e.st.CreateProject(p)
	lead := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", ModelID: pv.ID + "/big"}
	_ = e.st.CreateThread(lead)

	files, err := e.agentFiles(p, lead)
	if err != nil {
		t.Fatal(err)
	}
	agents := files["AGENTS.md"]
	tools := e.toolsFor(lead)
	toolsJSON, _ := json.Marshal(tools)

	// len/4 of each artifact, against the anchor's token count for the same kind of content.
	agentsTok := int64(len(agents)) / 4
	toolsTok := int64(len(toolsJSON)) / 4
	t.Logf("AGENTS.md %d bytes → %d tokens (anchor 6,792); tools %d bytes → %d tokens (anchor 9,485)",
		len(agents), agentsTok, len(toolsJSON), toolsTok)
	// The tool schemas are the stable comparison: a schema list's size doesn't drift with the
	// project's memory, and the anchor measured this same set of schemas at 9,485 tokens.
	// len/4 must land within 2x of it, or the estimator has skewed. (It lands within a few
	// percent: PR #25's 9,485 against len/4 here is the calibration the uniform estimator
	// rests on — the panel's other categories are prose, which len/4 reads the same way.)
	if toolsTok < 9_485/2 || toolsTok > 9_485*2 {
		t.Errorf("tools estimate %d tokens drifted from the anchor's 9,485 by more than 2x", toolsTok)
	}
	// The anchor AGENTS.md (6,792 tok) was a project with memory; this tree's preamble differs,
	// so only the order of magnitude is checked here — never off by 10x.
	if agentsTok <= 0 || agentsTok > 60_000 {
		t.Errorf("AGENTS.md estimate %d tokens is out of any plausible band", agentsTok)
	}
}

// TestClassifyResponses walks an OpenAI Responses body: "instructions" is the system prompt,
// the input is typed items (a function call, its output — a string or content parts — and
// the model's reasoning are items of their own, routed by type), and the tools are flat
// ({"type":"function","name":…}), so Switchboard's land in MCP tools by their name.
func TestClassifyResponses(t *testing.T) {
	agents := strings.Repeat("b", 300)
	instructions := "You are base.\nInstructions from: /p/AGENTS.md\n" + agents + "\nToday's date: 2026-12-08"
	readTool := map[string]any{"type": "function", "name": "read", "description": strings.Repeat("d", 50), "parameters": map[string]any{"type": "object"}}
	mcpTool := map[string]any{"type": "function", "name": "switchboard_web_search", "description": strings.Repeat("e", 60), "parameters": map[string]any{"type": "object"}}
	readBytes, _ := json.Marshal(readTool)
	mcpBytes, _ := json.Marshal(mcpTool)
	args := `{"filePath":"src/x.go"}`
	output := strings.Repeat("o", 400)
	encrypted := strings.Repeat("E", 80)

	body := fmt.Sprintf(`{"model":"m","instructions":%q,"input":[`+
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"hello there"}]},`+
		`{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"think"}],"encrypted_content":%q},`+
		`{"type":"function_call","call_id":"c1","name":"read","arguments":%q},`+
		`{"type":"function_call_output","call_id":"c1","output":%q},`+
		`{"type":"function_call_output","call_id":"c2","output":[{"type":"input_text","text":"seen"},{"type":"input_image","image_url":"data:image/png;base64,AAAA"}]},`+
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}],`+
		`"tools":[%s,%s]}`, instructions, encrypted, args, output, string(readBytes), string(mcpBytes))
	if _, err := parseRequest(KindOpenAI, "/responses", []byte(body)); err != nil {
		t.Fatal(err) // (a body the gateway takes)
	}
	est := classifyBody(KindOpenAI, []byte(body))

	if want := int64(len("Instructions from: /p/AGENTS.md\n") + len(agents)); est.instructions.bytes != want {
		t.Errorf("instructions bytes %d, want %d", est.instructions.bytes, want)
	}
	if want := int64(len("You are base.\n") + len("\nToday's date: 2026-12-08")); est.system.bytes != want {
		t.Errorf("system bytes %d, want %d", est.system.bytes, want)
	}
	if est.agentTools.bytes != int64(len(readBytes)) || est.mcpServers.bytes != int64(len(mcpBytes)) {
		t.Errorf("tools: agent %d (want %d), mcp %d (want %d)", est.agentTools.bytes, len(readBytes), est.mcpServers.bytes, len(mcpBytes))
	}
	// tool results: the string output, the parts output's text and its image
	if want := int64(len(output) + len("seen")); est.toolResults.bytes != want || est.toolResults.attach != 1 {
		t.Errorf("tool_results %d bytes + %d attachments, want %d + 1", est.toolResults.bytes, est.toolResults.attach, want)
	}
	// conversation: the user's text, the reasoning (summary + encrypted at its decoded size),
	// the call (name + arguments) and the answer
	want := int64(len("hello there") + len("think") + len(encrypted)*3/4 + len("read") + len(args) + len("done"))
	if est.conversation.bytes != want || est.conversation.attach != 0 {
		t.Errorf("conversation %d bytes + %d attachments, want %d + 0", est.conversation.bytes, est.conversation.attach, want)
	}

	// an item in another shape (arguments as an object, a summary as a string) is still read,
	// and doesn't make the rest of the conversation unreadable
	est = classifyBody(KindOpenAI, []byte(`{"model":"m","input":[{"type":"function_call","name":"read","arguments":{"filePath":"x"}},`+
		`{"type":"reasoning","summary":"plain"},{"role":"user","content":"after"}],"tools":[{"type":"function","name":"read"}]}`))
	if want := int64(len("read") + len(`{"filePath":"x"}`) + len("plain") + len("after")); est.conversation.bytes != want {
		t.Errorf("odd shapes: conversation %d, want %d", est.conversation.bytes, want)
	}

	// a Responses input may be a bare string: the conversation
	est = classifyBody(KindOpenAI, []byte(`{"model":"m","input":"just a question","tools":[{"type":"function","name":"read"}]}`))
	if est.conversation.bytes != int64(len("just a question")) {
		t.Errorf("string input: conversation %d, want %d", est.conversation.bytes, len("just a question"))
	}
}

// The instructions end at the LAST "Today's date:" line: the instruction files come before
// OpenCode's date block, and a memory note in them can quote the phrase itself.
func TestClassifyInstructionsEndAtTheLastDate(t *testing.T) {
	note := "- The changelog entry starts with a line:\nToday's date: <the day>\n- Keep it short.\n"
	block := "Instructions from: /p/AGENTS.md\n# Memory\n" + note
	tail := "\nToday's date: Tue Dec 08 2026\n\nHere is some useful information about the environment you are running in:\n  Platform: linux"
	body := fmt.Sprintf(`{"model":"c","system":[{"type":"text","text":%q}],"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"read"}]}`,
		"base\n"+block+tail)
	est := classifyBody(KindAnthropic, []byte(body))
	if est.instructions.bytes != int64(len(block)) {
		t.Errorf("instructions %d bytes, want the whole block %d (the note's date line is the memory's)", est.instructions.bytes, len(block))
	}
	if est.system.bytes != int64(len("base\n")+len(tail)) {
		t.Errorf("system %d bytes, want the base and the date tail %d", est.system.bytes, len("base\n")+len(tail))
	}
}

// The instruction-marker layout OpenCode builds, pinned. Read from OpenCode 2.4.5's
// SessionContext (the binary on this host, not a captured request): it joins the context
// sections with blank lines, in this order: MCP, references, skills, machines, the
// instruction files — "Instructions from: <path>" each — then the built-ins, "Today's date:
// …" and the environment, then the rest; so the files come before the date block.
// testdata/opencode-layout-anthropic.json is a step built in that layout (an Anthropic body:
// OpenCode's prompt in one system block, the joined sections in a second — the split into
// two blocks is assumed). If an OpenCode update moves the date block before the files, this
// layout no longer holds and the fixture must be rebuilt from the new one.
func TestClassifyOpenCodeLayout(t *testing.T) {
	body, err := os.ReadFile("testdata/opencode-layout-anthropic.json")
	if err != nil {
		t.Fatal(err)
	}
	var req struct {
		System []struct {
			Text string `json:"text"`
		} `json:"system"`
	}
	if err := json.Unmarshal(body, &req); err != nil || len(req.System) != 2 {
		t.Fatalf("fixture: %v (%d system blocks)", err, len(req.System))
	}
	base, sections := req.System[0].Text, req.System[1].Text
	start := strings.Index(sections, "Instructions from:")
	date := strings.Index(sections, "\n\nToday's date:")
	env := strings.Index(sections, "Here is some useful information about the environment")
	if start <= 0 || date <= start || env <= date {
		t.Fatalf("layout: skills, then the instruction files (%d), the date (%d), the environment (%d)", start, date, env)
	}
	est := classifyBody(KindAnthropic, body)
	// the instruction files: from the marker up to the date line (the blank line's first
	// newline stays with them)
	if want := int64(date + 1 - start); est.instructions.bytes != want {
		t.Errorf("instructions %d bytes, want %d", est.instructions.bytes, want)
	}
	// the system: OpenCode's prompt, the sections before the files, the date and environment
	if want := int64(len(base) + len(sections) - (date + 1 - start)); est.system.bytes != want {
		t.Errorf("system %d bytes, want %d", est.system.bytes, want)
	}
	if est.agentTools.bytes == 0 || est.mcpServers.bytes == 0 || est.conversation.bytes == 0 || est.toolResults.bytes == 0 {
		t.Errorf("every category of the step should be counted: %+v", est)
	}
}

// --- the gateway classifies what goes to the vendor ---------------------------

// The images the gateway leaves out (a model's image limit) don't count: the breakdown is
// read from the body as it goes, after the cap, and from the body sent again when the
// vendor refused the first for its images.
func TestGatewayBreakdownCountsTheImagesSent(t *testing.T) {
	// the tool schemas: exactly 6,000 bytes (1,500 tokens); one image is 1,500 tokens, so the
	// agent tools are half the input with one image sent, a quarter with three
	tool := map[string]any{"type": "function", "function": map[string]any{"name": "read", "parameters": map[string]any{}}}
	pad := 6000 - len(jsonOf(tool)) - len(`,"description":""`)
	tool["function"].(map[string]any)["description"] = strings.Repeat("d", pad)
	toolJSON := jsonOf(tool)
	if len(toolJSON) != 6000 {
		t.Fatalf("tool schema %d bytes", len(toolJSON))
	}
	images := func(n int) string {
		var parts []string
		for i := 1; i <= n; i++ {
			parts = append(parts, imgURL(i))
		}
		return strings.Join(parts, ",")
	}
	step := `{"model":"m","messages":[{"role":"user","content":[` + images(3) + `]}],"tools":[` + string(toolJSON) + `]}`

	for _, learned := range []bool{true, false} { // capped before it goes; capped on the vendor's refusal
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			if n := strings.Count(string(b), `"type":"image_url"`); n > 1 {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprintf(w, `{"error":{"message":"At most 1 image(s) may be provided in one request; it has %d"}}`, n)
				return
			}
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":3000,"completion_tokens":10}}`)
		}))
		e, th := breakdownSetup(t, KindCompatible, srv.URL+"/v1", 200_000)
		if learned {
			imageLimits.Store(th.ModelID, 1)
		}
		rec := httptest.NewRecorder()
		newGateway(e, th.ID).ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(step)))
		srv.Close()
		imageLimits.Delete(th.ModelID)
		if rec.Code != 200 {
			t.Fatalf("learned=%v: %d %s", learned, rec.Code, rec.Body)
		}
		s, _ := e.Stats(th.ID)
		if s.Breakdown == nil {
			t.Fatalf("learned=%v: no breakdown", learned)
		}
		// one image sent (plus the line saying the others were left out): about half
		if s.Breakdown.AgentTools < 1350 || s.Breakdown.AgentTools > 1500 {
			t.Errorf("learned=%v: agent tools %d of 3000, want about half (the images left out don't count)", learned, s.Breakdown.AgentTools)
		}
	}
}

// compact_at says where the context restarts and compact_kind how: an agent summarises at
// its window less the reserve; the coordinator starts afresh at its refresh threshold
// (min(150k, 60% of the window)) when that comes first, and summarises on a window too small
// to refresh on.
func TestCompactAtCoordinatorRefresh(t *testing.T) {
	cases := []struct {
		kind   string
		window int
		at     int
		how    string
	}{
		{"sub", 1_000_000, 925_000, "summary"},
		{"orchestrator", 1_000_000, 150_000, "refresh"},
		{"orchestrator", 200_000, 120_000, "refresh"},
		{"orchestrator", 100_000, 100_000 - compactReserve(100_000, coordinatorOutput), "summary"}, // (60k: under the refresh floor)
	}
	for _, c := range cases {
		srv := usageVendor(t, 1000, 0, 50)
		e, th := breakdownChat(t, KindCompatible, srv.URL+"/v1", c.window, c.kind)
		rec := httptest.NewRecorder()
		newGateway(e, th.ID).ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
			strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"read","parameters":{}}}]}`)))
		srv.Close()
		s, _ := e.Stats(th.ID)
		if s.CompactAt != c.at || s.CompactKind != c.how {
			t.Errorf("%s on %d: compact_at %d %q, want %d %q", c.kind, c.window, s.CompactAt, s.CompactKind, c.at, c.how)
		}
		if c.how == "refresh" && int64(s.CompactAt) != refreshThreshold(s.Limit) {
			t.Errorf("%s on %d: compact_at %d is not where maybeRefresh starts afresh (%d)", c.kind, c.window, s.CompactAt, refreshThreshold(s.Limit))
		}
	}
}

// A panic while classifying (a request shape nothing here foresaw) costs the step its
// breakdown, not the server.
func TestClassifyPanicIsContained(t *testing.T) {
	wait := classifyAsyncWith(func() *categoryEstimate { panic("an unforeseen shape") })
	if est := wait(); est != nil {
		t.Errorf("estimate %+v after a panic, want nil", est)
	}
	if est := wait(); est != nil { // (asked again: the same answer, no second wait)
		t.Errorf("estimate %+v on the second ask, want nil", est)
	}
}

// What isn't read part by part counts by its bytes — but inline data in it (an object
// nothing here knows, a Google functionResponse holding inlineData) is one attachment at the
// fixed estimate, never its base64's length, and an odd field in one part (text as an
// object) doesn't make the whole content fall back to its raw bytes.
func TestClassifyRawFallbacksCountInlineDataOnce(t *testing.T) {
	huge := strings.Repeat("Q", 200_000)

	// an object as a message's content, carrying an image_url's data URL: its structure, one attachment
	est := classifyBody(KindCompatible, []byte(fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":{"kind":"blob","image_url":{"url":"data:image/png;base64,%s"}}}],"tools":[{"type":"function","function":{"name":"read"}}]}`, huge)))
	if want := int64(len(`{"kind":"blob","image_url":{"url":}}`)); est.conversation.bytes != want || est.conversation.attach != 1 {
		t.Errorf("object with inline data: %d bytes + %d attachments, want %d + 1", est.conversation.bytes, est.conversation.attach, want)
	}
	// the same object without inline data counts whole
	plain := `{"kind":"note","body":"` + strings.Repeat("n", 9000) + `"}`
	est = classifyBody(KindCompatible, []byte(`{"model":"m","messages":[{"role":"user","content":`+plain+`}],"tools":[{"type":"function","function":{"name":"read"}}]}`))
	if est.conversation.bytes != int64(len(plain)) || est.conversation.attach != 0 {
		t.Errorf("plain object: %d bytes + %d attachments, want %d + 0", est.conversation.bytes, est.conversation.attach, len(plain))
	}
	// Google: a functionResponse holding inlineData
	est = classifyBody(KindGoogle, []byte(fmt.Sprintf(`{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"shot","response":{"inlineData":{"mimeType":"image/png","data":%q}}}}]}],"tools":[{"functionDeclarations":[{"name":"shot"}]}]}`, huge)))
	if want := int64(len(`{"name":"shot","response":{"inlineData":}}`)); est.toolResults.bytes != want || est.toolResults.attach != 1 {
		t.Errorf("functionResponse with inlineData: %d bytes + %d attachments, want %d + 1", est.toolResults.bytes, est.toolResults.attach, want)
	}
	// a part whose text is an object: the other parts still read as parts
	est = classifyBody(KindAnthropic, []byte(fmt.Sprintf(`{"model":"c","messages":[{"role":"user","content":[`+
		`{"type":"text","text":{"odd":true}},{"type":"text","text":"hello there"},{"type":"image","source":{"type":"base64","data":%q}}]}],"tools":[{"name":"read"}]}`, huge)))
	if want := int64(len(`{"odd":true}`) + len("hello there")); est.conversation.bytes != want || est.conversation.attach != 1 {
		t.Errorf("odd text part: %d bytes + %d attachments, want %d + 1", est.conversation.bytes, est.conversation.attach, want)
	}
}

// dataText is 44 KB of ordinary text that mentions inline data without carrying any: code
// that builds a data: URL, a comment naming inlineData.
func dataText() string {
	line := `img.src = "data:image/png" // inlineData, inline_data and data:text/plain;base64 are named here, not sent` + "\n"
	return strings.Repeat(line, 44_000/len(line)+1)
}

// Text that only mentions "data:" or inlineData counts at its full size, in every shape the
// raw path reads: Anthropic's tool_use input, OpenAI's tool_calls, Responses' call
// arguments, Google's functionCall and functionResponse, an object as content. (It was
// capped at 6,000 bytes when the raw bytes merely contained the words.)
func TestClassifyTextMentioningDataCountsWhole(t *testing.T) {
	text := dataText()
	quoted, _ := json.Marshal(text)
	args, _ := json.Marshal(map[string]any{"content": text})
	argsText, _ := json.Marshal(string(args))
	n := int64(len(text))
	cases := []struct {
		name string
		kind string
		body string
		got  func(e *categoryEstimate) bucket
		n    int64 // the text's size in this shape (0: the text's own)
	}{
		{"anthropic tool_use", KindAnthropic,
			`{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"1","name":"write","input":` + string(args) + `}]}],"tools":[{"name":"write"}]}`,
			func(e *categoryEstimate) bucket { return e.conversation }, 0},
		{"anthropic tool_result object", KindAnthropic,
			`{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"1","content":` + string(args) + `}]}],"tools":[{"name":"write"}]}`,
			func(e *categoryEstimate) bucket { return e.toolResults }, 0},
		{"openai tool_calls", KindCompatible,
			`{"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"1","type":"function","function":{"name":"write","arguments":` + string(argsText) + `}}]}],"tools":[{"type":"function","function":{"name":"write"}}]}`,
			func(e *categoryEstimate) bucket { return e.conversation }, int64(len(args))}, // (the arguments are JSON text: its escapes are what the model reads)
		{"openai content object", KindCompatible,
			`{"messages":[{"role":"user","content":` + string(args) + `}],"tools":[{"type":"function","function":{"name":"write"}}]}`,
			func(e *categoryEstimate) bucket { return e.conversation }, 0},
		{"responses arguments", KindOpenAI,
			`{"input":[{"type":"function_call","name":"write","arguments":` + string(args) + `}],"tools":[{"type":"function","name":"write"}]}`,
			func(e *categoryEstimate) bucket { return e.conversation }, 0},
		{"google functionCall", KindGoogle,
			`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"write","args":` + string(args) + `}}]}],"tools":[{"functionDeclarations":[{"name":"write"}]}]}`,
			func(e *categoryEstimate) bucket { return e.conversation }, 0},
		{"google functionResponse", KindGoogle,
			`{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"read","response":{"output":` + string(quoted) + `}}}]}],"tools":[{"functionDeclarations":[{"name":"read"}]}]}`,
			func(e *categoryEstimate) bucket { return e.toolResults }, 0},
	}
	for _, c := range cases {
		est := classifyBody(c.kind, []byte(c.body))
		if est == nil {
			t.Fatalf("%s: the body doesn't parse", c.name)
		}
		b, want := c.got(est), n
		if c.n > 0 {
			want = c.n
		}
		// the text at its full size, plus no more than the few bytes of structure around it
		if b.attach != 0 || b.bytes < want || b.bytes > want+200 {
			t.Errorf("%s: %d bytes + %d attachments, want the text's %d bytes (and a little structure) + 0", c.name, b.bytes, b.attach, want)
		}
	}
}

// Inline data, in a position that says it holds data, is one attachment wherever the raw
// path meets it: an image object (a tool_result whose content is a single object, a
// tool_use input), with its source's type before or after its data; anything under
// inlineData, inline_data or input_audio; an image_url's data URL (base64 or not, the
// Responses input_image's too); a file_data that is a base64 data URL (";base64" ending the
// header at its first comma, however long its parameters). A data URL under any other key
// is text, so is a data: string without base64, a source whose type isn't base64, and a
// file_data whose "base64" comes after the comma; inlineData null is nothing.
func TestClassifyInlineDataIsOneAttachment(t *testing.T) {
	mb := strings.Repeat("A", 1<<20)
	anthropicResult := func(content string) string {
		return `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"1","content":` + content + `}]}],"tools":[{"name":"read"}]}`
	}
	cases := []struct {
		name       string
		kind, body string
		got        func(e *categoryEstimate) bucket
		attach     int64
		maxBytes   int64
		minBytes   int64
	}{
		{"image object, type first", KindAnthropic, anthropicResult(`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + mb + `"}}`),
			func(e *categoryEstimate) bucket { return e.toolResults }, 1, 200, 1},
		{"image object, data first", KindAnthropic, anthropicResult(`{"type":"image","source":{"data":"` + mb + `","media_type":"image/png","type":"base64"}}`),
			func(e *categoryEstimate) bucket { return e.toolResults }, 1, 200, 1},
		{"tool_use input holding an image", KindAnthropic,
			`{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"1","name":"show","input":{"image":{"type":"image","source":{"type":"base64","data":"` + mb + `"}}}}]}],"tools":[{"name":"show"}]}`,
			func(e *categoryEstimate) bucket { return e.conversation }, 1, 200, 1},
		{"a text source is text", KindAnthropic, anthropicResult(`{"type":"document","source":{"type":"text","data":"` + strings.Repeat("t", 9000) + `"}}`),
			func(e *categoryEstimate) bucket { return e.toolResults }, 0, 9200, 9000},
		{"a data URL under another key is text", KindCompatible,
			`{"messages":[{"role":"tool","tool_call_id":"1","content":{"shot":"data:image/png;base64,` + mb + `"}}],"tools":[{"type":"function","function":{"name":"read"}}]}`,
			func(e *categoryEstimate) bucket { return e.toolResults }, 0, 1<<20 + 100, 1 << 20},
		{"input_image's image_url", KindOpenAI,
			`{"input":[{"type":"function_call_output","call_id":"c","output":{"type":"input_image","image_url":"data:image/png;base64,` + mb + `"}}],"tools":[{"type":"function","name":"read"}]}`,
			func(e *categoryEstimate) bucket { return e.toolResults }, 1, 100, 1},
		{"file_data, a base64 data URL", KindCompatible,
			`{"messages":[{"role":"tool","tool_call_id":"1","content":{"file":{"filename":"a.pdf","file_data":"data:application/pdf;base64,` + mb + `"}}}],"tools":[{"type":"function","function":{"name":"read"}}]}`,
			func(e *categoryEstimate) bucket { return e.toolResults }, 1, 100, 1},
		{"file_data with long parameters before ;base64", KindCompatible,
			`{"messages":[{"role":"tool","tool_call_id":"1","content":{"file_data":"data:application/pdf;name=` + strings.Repeat("n", 400) + `;base64,` + mb + `"}}],"tools":[{"type":"function","function":{"name":"read"}}]}`,
			func(e *categoryEstimate) bucket { return e.toolResults }, 1, 100, 1},
		{"file_data saying base64 after the comma is text", KindCompatible,
			`{"messages":[{"role":"tool","tool_call_id":"1","content":{"file_data":"data:text/plain;charset=utf-8,hello;base64,not"}}],"tools":[{"type":"function","function":{"name":"read"}}]}`,
			func(e *categoryEstimate) bucket { return e.toolResults }, 0, 100, int64(len("data:text/plain;charset=utf-8,hello;base64,not"))},
		{"input_audio", KindCompatible,
			`{"messages":[{"role":"tool","tool_call_id":"1","content":{"input_audio":{"data":"` + mb + `","format":"wav"}}}],"tools":[{"type":"function","function":{"name":"read"}}]}`,
			func(e *categoryEstimate) bucket { return e.toolResults }, 1, 100, 1},
		{"image_url without base64", KindCompatible,
			`{"messages":[{"role":"tool","tool_call_id":"1","content":{"image_url":{"url":"data:image/svg+xml,` + strings.Repeat("s", 9000) + `"}}}],"tools":[{"type":"function","function":{"name":"read"}}]}`,
			func(e *categoryEstimate) bucket { return e.toolResults }, 1, 100, 1},
		{"a data: string without base64 is text", KindCompatible,
			`{"messages":[{"role":"tool","tool_call_id":"1","content":{"note":"data:` + strings.Repeat("x", 9000) + `"}}],"tools":[{"type":"function","function":{"name":"read"}}]}`,
			func(e *categoryEstimate) bucket { return e.toolResults }, 0, 9100, 9000},
		{"inlineData counted once", KindGoogle,
			`{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"shot","response":{"inlineData":{"mimeType":"image/png","data":"data:image/png;base64,` + mb + `"}}}}]}],"tools":[{"functionDeclarations":[{"name":"shot"}]}]}`,
			func(e *categoryEstimate) bucket { return e.toolResults }, 1, 100, 1},
		{"inline_data, any shape", KindGoogle,
			`{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"shot","response":{"inline_data":"` + mb + `"}}}]}],"tools":[{"functionDeclarations":[{"name":"shot"}]}]}`,
			func(e *categoryEstimate) bucket { return e.toolResults }, 1, 100, 1},
		{"inlineData null is nothing", KindGoogle,
			`{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"shot","response":{"inlineData":null}}}]}],"tools":[{"functionDeclarations":[{"name":"shot"}]}]}`,
			func(e *categoryEstimate) bucket { return e.toolResults }, 0, 100, 1},
	}
	for _, c := range cases {
		est := classifyBody(c.kind, []byte(c.body))
		if est == nil {
			t.Fatalf("%s: the body doesn't parse", c.name)
		}
		b := c.got(est)
		if b.attach != c.attach || b.bytes < c.minBytes || b.bytes > c.maxBytes {
			t.Errorf("%s: %d bytes + %d attachments, want %d..%d bytes + %d", c.name, b.bytes, b.attach, c.minBytes, c.maxBytes, c.attach)
		}
	}
	// a Google part whose inlineData is null is no attachment (only its text counts)
	est := classifyBody(KindGoogle, []byte(`{"contents":[{"role":"user","parts":[{"text":"hello","inlineData":null}]}],"tools":[{"functionDeclarations":[{"name":"x"}]}]}`))
	if est.conversation.attach != 0 || est.conversation.bytes != int64(len("hello")) {
		t.Errorf("inlineData null on a part: %d bytes + %d attachments, want 5 + 0", est.conversation.bytes, est.conversation.attach)
	}
}

// Raw JSON is sized like its compact bytes: structure (quotes, colons, commas, brackets,
// numbers, literals) and the strings' decoded text, so the totals stay comparable with the
// raw length the estimate was calibrated on.
func TestClassifyMeasureMatchesCompactJSON(t *testing.T) {
	for _, raw := range []string{
		`{"a":1,"b":[true,false,null],"c":{"d":"text","e":-1.5e3},"f":[],"g":{}}`,
		`[1,"two",{"three":[3]}]`,
		`{"filePath":"src/x.go","limit":200}`,
	} {
		if got := measure([]byte(raw)); got.bytes != int64(len(raw)) || got.attach != 0 {
			t.Errorf("%s: %+v, want %d bytes", raw, got, len(raw))
		}
	}
	// whitespace isn't counted; a string counts its decoded text
	if got := measure([]byte(`{ "a" : "x\ny" }`)); got.bytes != int64(len(`{"a":"x`)+1+len(`y"}`)) {
		t.Errorf("spaced and escaped: %+v", got)
	}
	// a bare string is its text (no quotes), a base64 data URL one attachment
	if got := measure([]byte(`"hello"`)); got != (bucket{bytes: 5}) {
		t.Errorf("bare string: %+v", got)
	}
	if got := measure([]byte(`"data:image/png;base64,AAAA"`)); got != (bucket{bytes: int64(len("data:image/png;base64,AAAA"))}) {
		t.Errorf("bare data URL (text: nothing says it's an image): %+v", got)
	}
}

// One odd element never makes the rest unreadable: a string in a content list, a Google part
// whose inlineData isn't an object, a non-object in the messages (Anthropic, OpenAI, Google),
// a string among the system blocks, a non-object among the tools.
func TestClassifyOddElements(t *testing.T) {
	// a content list with one string element: the other parts still read as parts
	est := classifyBody(KindAnthropic, []byte(`{"messages":[{"role":"user","content":["a plain string",{"type":"text","text":"hello"},{"type":"image","source":{"type":"base64","data":"AAAA"}}]}],"tools":[{"name":"read"}]}`))
	if want := int64(len("a plain string") + len("hello")); est.conversation.bytes != want || est.conversation.attach != 1 {
		t.Errorf("string in a content list: %d bytes + %d attachments, want %d + 1", est.conversation.bytes, est.conversation.attach, want)
	}
	// a Google part with "inlineData":"x": an attachment, and the message's text still counts
	est = classifyBody(KindGoogle, []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"},{"inlineData":"x"}]}],"tools":[{"functionDeclarations":[{"name":"x"}]}]}`))
	if est.conversation.bytes != int64(len("hello")) || est.conversation.attach != 1 {
		t.Errorf("inlineData as a string: %d bytes + %d attachments, want 5 + 1", est.conversation.bytes, est.conversation.attach)
	}
	// a non-object among the messages: the rest of the conversation still counts
	for _, c := range []struct{ kind, body string }{
		{KindCompatible, `{"messages":["junk",{"role":"user","content":"hello"},7],"tools":[{"type":"function","function":{"name":"read"}}]}`},
		{KindOpenAI, `{"input":["junk",{"role":"user","content":"hello"},7],"tools":[{"type":"function","name":"read"}]}`},
		{KindAnthropic, `{"messages":["junk",{"role":"user","content":"hello"},7],"tools":[{"name":"read"}]}`},
		{KindGoogle, `{"contents":["junk",{"role":"user","parts":[{"text":"hello"}]},7],"tools":[{"functionDeclarations":[{"name":"read"}]}]}`},
	} {
		est := classifyBody(c.kind, []byte(c.body))
		if want := int64(len("junk") + len("hello") + len("7")); est == nil || est.conversation.bytes != want {
			t.Errorf("%s: a non-object message: %+v, want conversation %d", c.kind, est, want)
		}
	}
	// a string among the system blocks: the instructions are still split out
	est = classifyBody(KindAnthropic, []byte(`{"system":[{"type":"text","text":"base"},"odd",{"type":"text","text":"Instructions from: /p/AGENTS.md\nbody"}],"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"read"}]}`))
	if est.instructions.bytes != int64(len("Instructions from: /p/AGENTS.md\nbody")) || est.system.bytes != int64(len("base")+len("odd")) {
		t.Errorf("odd system block: system %d, instructions %d", est.system.bytes, est.instructions.bytes)
	}
	// a non-object among the tools: the others are still sized and split
	est = classifyBody(KindCompatible, []byte(`{"messages":[{"role":"user","content":"hi"}],"tools":["odd",{"type":"function","function":{"name":"switchboard_x"}},{"type":"function","function":{"name":"read"}}]}`))
	if est.mcpServers.bytes != int64(len(`{"function":{"name":"switchboard_x"},"type":"function"}`)) ||
		est.agentTools.bytes != int64(len(`{"function":{"name":"read"},"type":"function"}`)+len("odd")) {
		t.Errorf("odd tool: agent %d, mcp %d", est.agentTools.bytes, est.mcpServers.bytes)
	}
}

// On a step whose model isn't the chat's own there is no compaction threshold, but the
// coordinator's refresh threshold still applies (maybeRefresh reads the same limit).
func TestCompactAtCoordinatorOtherModel(t *testing.T) {
	e, th := breakdownChat(t, KindCompatible, "http://127.0.0.1:1/v1", 1_000_000, "orchestrator")
	m, err := e.st.Model(th.ModelID)
	if err != nil {
		t.Fatal(err)
	}
	other := *m
	other.ID = m.ID + "-other" // (the step ran on another model, its window the same)
	u := tokenUsage{input: 1000, output: 50}
	e.modelStats(th, &other, u, timing{}, true, nil)
	s, _ := e.Stats(th.ID)
	if s.CompactAt != 150_000 || s.CompactKind != "refresh" {
		t.Errorf("coordinator on another model: compact_at %d %q, want 150000 refresh", s.CompactAt, s.CompactKind)
	}
	agent, ath := breakdownChat(t, KindCompatible, "http://127.0.0.1:1/v1", 1_000_000, "sub")
	am, _ := agent.st.Model(ath.ModelID)
	aother := *am
	aother.ID = am.ID + "-other"
	agent.modelStats(ath, &aother, u, timing{}, true, nil)
	if s, _ := agent.Stats(ath.ID); s.CompactAt != 0 || s.CompactKind != "" {
		t.Errorf("agent on another model: compact_at %d %q, want none", s.CompactAt, s.CompactKind)
	}
}

// The image limit's retry on an agent step, end to end: the vendor refuses the first body
// for its images once, then streams its answer to the body sent again. The breakdown is the
// second body's, not the first's, and the vendor saw exactly those two requests. (Run with
// -race: the classifications, the retry and the stream's meter share no unguarded state.)
func TestGatewayImageRetryClassifiesTheResentBody(t *testing.T) {
	tool := map[string]any{"type": "function", "function": map[string]any{"name": "read", "parameters": map[string]any{}, "description": strings.Repeat("d", 5000)}}
	var parts []string
	for i := 1; i <= 3; i++ {
		parts = append(parts, imgURL(i))
	}
	step := `{"model":"m","stream":true,"messages":[{"role":"user","content":[{"type":"text","text":"look"},` + strings.Join(parts, ",") + `]}],"tools":[` + string(jsonOf(tool)) + `]}`

	var mu sync.Mutex
	var bodies [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, b)
		first := len(bodies) == 1
		mu.Unlock()
		if first {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"At most 1 image(s) may be provided in one request; it has 3"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"seen\"}}]}\n\n")
		fl.Flush()
		_, _ = io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3000,\"completion_tokens\":10}}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	e, th := breakdownSetup(t, KindCompatible, srv.URL+"/v1", 200_000)
	t.Cleanup(func() { imageLimits.Delete(th.ModelID) })

	rec := httptest.NewRecorder()
	newGateway(e, th.ID).ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(step)))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "seen") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("the vendor saw %d requests, want 2 (the refused one and the one sent again)", len(bodies))
	}
	if a, b := strings.Count(string(bodies[0]), `"type":"image_url"`), strings.Count(string(bodies[1]), `"type":"image_url"`); a != 3 || b != 1 {
		t.Fatalf("images sent: %d then %d, want 3 then 1", a, b)
	}
	s, ok := e.Stats(th.ID)
	if !ok || s.Breakdown == nil {
		t.Fatal("no breakdown after the retried step")
	}
	u := tokenUsage{input: 3000, output: 10}
	resent := scaleBreakdown(classifyBody(KindCompatible, bodies[1]), u)
	first := scaleBreakdown(classifyBody(KindCompatible, bodies[0]), u)
	if *resent == *first {
		t.Fatal("the two bodies classify the same: the test can't tell them apart")
	}
	if *s.Breakdown != *resent {
		t.Errorf("breakdown %+v, want the body sent again %+v (not the refused one %+v)", *s.Breakdown, *resent, *first)
	}
}

// A data URL where a vendor reads text is text, tokenised by its length: an OpenAI string
// content, a text part, a tool's string result (OpenAI role "tool", Anthropic's tool_result
// as a string or a text part), a Responses input_text. Only a position that says it holds
// data makes it an attachment (TestClassifyInlineDataIsOneAttachment).
func TestClassifyDataURLInTextIsText(t *testing.T) {
	url := "data:image/png;base64," + strings.Repeat("A", 50_000)
	q, _ := json.Marshal(url)
	u := string(q)
	n := int64(len(url))
	cases := []struct {
		name, kind, body string
		got              func(e *categoryEstimate) bucket
	}{
		{"openai string content", KindCompatible, `{"messages":[{"role":"user","content":` + u + `}],"tools":[{"type":"function","function":{"name":"read"}}]}`,
			func(e *categoryEstimate) bucket { return e.conversation }},
		{"a text part", KindCompatible, `{"messages":[{"role":"user","content":[{"type":"text","text":` + u + `}]}],"tools":[{"type":"function","function":{"name":"read"}}]}`,
			func(e *categoryEstimate) bucket { return e.conversation }},
		{"role tool string", KindCompatible, `{"messages":[{"role":"tool","tool_call_id":"1","content":` + u + `}],"tools":[{"type":"function","function":{"name":"read"}}]}`,
			func(e *categoryEstimate) bucket { return e.toolResults }},
		{"anthropic tool_result string", KindAnthropic, `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"1","content":` + u + `}]}],"tools":[{"name":"read"}]}`,
			func(e *categoryEstimate) bucket { return e.toolResults }},
		{"anthropic tool_result text part", KindAnthropic, `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"1","content":[{"type":"text","text":` + u + `}]}]}],"tools":[{"name":"read"}]}`,
			func(e *categoryEstimate) bucket { return e.toolResults }},
		{"responses input_text", KindOpenAI, `{"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":` + u + `}]}],"tools":[{"type":"function","name":"read"}]}`,
			func(e *categoryEstimate) bucket { return e.conversation }},
		{"google text part", KindGoogle, `{"contents":[{"role":"user","parts":[{"text":` + u + `}]}],"tools":[{"functionDeclarations":[{"name":"read"}]}]}`,
			func(e *categoryEstimate) bucket { return e.conversation }},
	}
	for _, c := range cases {
		est := classifyBody(c.kind, []byte(c.body))
		if est == nil {
			t.Fatalf("%s: the body doesn't parse", c.name)
		}
		if b := c.got(est); b.bytes != n || b.attach != 0 {
			t.Errorf("%s: %d bytes + %d attachments, want the text's %d + 0", c.name, b.bytes, b.attach, n)
		}
	}
}

// The data URL's header ends at its first comma: ";base64" must end exactly there (a
// text that says base64 later isn't base64), and long parameters before it still count.
func TestClassifyDataURLHeader(t *testing.T) {
	for s, want := range map[string]bool{
		"data:image/png;base64,AAAA":                                             true,
		"data:text/plain;charset=utf-8,hello;base64,not":                         false,
		"data:application/pdf;name=" + strings.Repeat("n", 600) + ";base64,AAAA": true,
		"data:image/svg+xml,<svg/>":                                              false,
		"data:image/png;base64":                                                  false, // (no comma: not a data URL)
		"img.src = data:image/png;base64,AAAA":                                   false,
	} {
		if got := isInlineData(s); got != want {
			t.Errorf("isInlineData(%.60q) = %v, want %v", s, got, want)
		}
	}
}

// A typed input_audio part is an attachment (chat completions' audio input), like an image.
func TestClassifyInputAudioPart(t *testing.T) {
	est := classifyBody(KindCompatible, []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"hi"},`+
		`{"type":"input_audio","input_audio":{"data":"`+strings.Repeat("A", 100_000)+`","format":"wav"}}]}],"tools":[{"type":"function","function":{"name":"read"}}]}`))
	if est.conversation.bytes != 2 || est.conversation.attach != 1 {
		t.Errorf("input_audio part: %d bytes + %d attachments, want 2 + 1", est.conversation.bytes, est.conversation.attach)
	}
}

// Google's parts in snake_case (its REST API takes both spellings) read like camelCase:
// inline_data and file_data are attachments, function_call conversation, function_response
// a tool result.
func TestClassifyGoogleSnakeCaseParts(t *testing.T) {
	call := `{"name":"read","args":{"path":"x"}}`
	result := `{"name":"read","response":{"output":"the file contents"}}`
	est := classifyBody(KindGoogle, []byte(`{"contents":[`+
		`{"role":"user","parts":[{"text":"hello"},{"inline_data":{"mime_type":"image/png","data":"`+strings.Repeat("A", 100_000)+`"}},{"file_data":{"file_uri":"gs://b/x.pdf"}}]},`+
		`{"role":"model","parts":[{"function_call":`+call+`}]},`+
		`{"role":"user","parts":[{"function_response":`+result+`}]}],"tools":[{"function_declarations":[{"name":"read"}]}]}`))
	if want := int64(len("hello") + len(call)); est.conversation.bytes != want || est.conversation.attach != 2 {
		t.Errorf("conversation %d bytes + %d attachments, want %d + 2", est.conversation.bytes, est.conversation.attach, want)
	}
	if est.toolResults.bytes != int64(len(result)) {
		t.Errorf("tool results %d bytes, want %d", est.toolResults.bytes, len(result))
	}
}
