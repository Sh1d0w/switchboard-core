package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// longBody is a report over OpenCode's 51,200-byte generic tool-result cap, with markers at
// the start, middle and end so a prefix can never pass for the whole.
func longBody(tag string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "LONG-START-%s\n", tag)
	for b.Len() < 52_400 {
		b.WriteString("Blocker finding: a detailed line that fills the report body without ending it.\n")
	}
	fmt.Fprintf(&b, "LONG-MIDDLE-%s\n", tag)
	for i := 0; i < 400; i++ {
		b.WriteString("Detail after the middle marker, still part of the report.\n")
	}
	fmt.Fprintf(&b, "LONG-END-%s", tag)
	return b.String()
}

func longMailSetup(t *testing.T) (*advisorSetup, *fakeDockerCtl, *threadRT) {
	t.Helper()
	fake := installFakeDocker(t)
	a := newAdvisorSetup(t)
	rt := &threadRT{id: a.lead.ID, ch: make(chan struct{}), machine: store.LocalMachine, started: time.Now()}
	rt.ctl = a.e.ctlHandler(rt)
	a.e.mu.Lock()
	a.e.rts[a.lead.ID] = rt
	a.e.mu.Unlock()
	seedRunningChat(t, fake, a.e, a.lead.ID)
	return a, fake, rt
}

// readAllMail reads a stored mail through the read_mail tool in pages, as an agent does,
// and returns the body exactly as stored.
func readAllMail(t *testing.T, e *Engine, rt *threadRT, th *store.Thread, id int64) string {
	t.Helper()
	var out strings.Builder
	offset := 0
	re := regexp.MustCompile(`offset=(\d+)`)
	for page := 0; page < 30; page++ {
		raw, err := e.callTool(context.Background(), rt, th, "read_mail", json.RawMessage(fmt.Sprintf(`{"id":%d,"offset":%d,"limit":10000}`, id, offset)))
		if err != nil {
			t.Fatalf("read_mail page %d: %v", page, err)
		}
		_, rest, ok := strings.Cut(raw, "\n\n")
		if !ok {
			t.Fatalf("read_mail page %d: no body: %q", page, raw)
		}
		idx := strings.LastIndex(rest, "\n\n[")
		if idx < 0 {
			t.Fatalf("read_mail page %d: no footer: %q", page, raw)
		}
		out.WriteString(rest[:idx])
		footer := rest[idx+2:]
		if strings.HasPrefix(footer, "[end of message") {
			return out.String()
		}
		m := re.FindStringSubmatch(footer)
		if m == nil {
			t.Fatalf("read_mail page %d: no next offset: %q", page, footer)
		}
		offset, _ = strconv.Atoi(m[1])
	}
	t.Fatal("read_mail never reached the end")
	return ""
}

// A >51,200-byte report through wait_for_messages: the tool result carries the notice (mail
// id, sender, size, opening words) and not the body; the mail stays queued; read_mail serves
// the whole body in pages from storage; and the next /next prompt carries the full text of
// all queued mail in one prompt.
func TestLongReportWaitForMessagesRecoveryAndBatchedPrompt(t *testing.T) {
	a, _, rt := longMailSetup(t)
	e := a.e
	rt.mu.Lock()
	rt.busy = true
	rt.mu.Unlock()
	lead, _ := e.st.Thread(a.lead.ID)
	helper, _ := e.st.Thread(a.helper.ID)
	body := longBody("WAIT")
	if len(body) <= 51_200 {
		t.Fatalf("test body is only %d bytes", len(body))
	}
	var mid int64
	if err := e.deliverMail(helper, lead, "report", body, runNote{mailID: &mid}); err != nil {
		t.Fatal(err)
	}
	out, err := e.callTool(t.Context(), rt, lead, "wait_for_messages", json.RawMessage(`{"timeout_seconds":2}`))
	if err != nil {
		t.Fatal(err)
	}
	idText := "#" + strconv.FormatInt(mid, 10)
	if !strings.Contains(out, "1 message queued") || !strings.Contains(out, idText) || !strings.Contains(out, "switchboard_read_mail") {
		t.Fatalf("wait_for_messages notice: %q", out)
	}
	if strings.Contains(out, "LONG-END-WAIT") || len(out) >= len(body) || len(out) > inlineMailMax {
		t.Fatalf("the long body was returned in the tool result (%d bytes): %q", len(out), out[:min(len(out), 400)])
	}
	if n, _ := e.st.PendingMail(lead.ID); n != 1 {
		t.Errorf("long mail isn't pending for the next turn: %d", n)
	}
	if st, _ := e.st.MailState(mid); st != 0 {
		t.Errorf("long mail was marked delivered=%d", st)
	}

	if got := readAllMail(t, e, rt, lead, mid); got != body {
		t.Errorf("read_mail returned %d bytes, want %d (same text: %v)", len(got), len(body), got == body)
	}
	if _, err := e.readMailTool(helper, mid, 0, 100); err != nil {
		t.Errorf("the sender can't read its own report: %v", err)
	}
	if _, err := e.readMailTool(a.own, mid, 0, 100); err == nil {
		t.Error("an unrelated chat could read the report")
	}

	// A second long report, queued before the turn starts: one batched prompt holds both whole.
	body2 := longBody("WAIT2")
	var mid2 int64
	if err := e.deliverMail(helper, lead, "report", body2, runNote{mailID: &mid2}); err != nil {
		t.Fatal(err)
	}
	rt.mu.Lock()
	rt.busy = false
	rt.mu.Unlock()
	rec := httptest.NewRecorder()
	rt.ctl.ServeHTTP(rec, httptest.NewRequest("GET", "/next?idle=1", nil))
	if rec.Code != 200 {
		t.Fatalf("/next: %d %s", rec.Code, rec.Body.String())
	}
	var cmd Command
	if err := json.Unmarshal(rec.Body.Bytes(), &cmd); err != nil || cmd.Type != "prompt" {
		t.Fatalf("/next command: %+v %v", cmd, err)
	}
	if len(cmd.MailIDs) != 2 || cmd.MailIDs[0] != mid || cmd.MailIDs[1] != mid2 {
		t.Errorf("batched mail ids: %v, want [%d %d]", cmd.MailIDs, mid, mid2)
	}
	if !strings.Contains(cmd.Text, body) || !strings.Contains(cmd.Text, body2) {
		t.Errorf("prompt doesn't carry both full reports (%d bytes)", len(cmd.Text))
	}
}

// A >51,200-byte report arriving while the parent is busy: /interject carries a short
// notice with the mail id, never the body; the mail stays queued for the next turn; short
// mail still interjects in full; the notice isn't repeated after every tool call; and the
// next turn's prompt carries the full body.
func TestLongReportInterjectNoticeThenNextTurnPrompt(t *testing.T) {
	a, _, rt := longMailSetup(t)
	e := a.e
	rt.mu.Lock()
	rt.busy = true
	rt.mu.Unlock()
	lead, _ := e.st.Thread(a.lead.ID)
	helper, _ := e.st.Thread(a.helper.ID)
	body := longBody("BUSY")
	var mid int64
	if err := e.deliverMail(helper, lead, "report", body, runNote{mailID: &mid}); err != nil {
		t.Fatal(err)
	}
	interject := func() string {
		rec := httptest.NewRecorder()
		rt.ctl.ServeHTTP(rec, httptest.NewRequest("POST", "/interject", nil))
		var out struct{ Text string }
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out.Text
	}
	got := interject()
	if !strings.Contains(got, "1 message queued") || !strings.Contains(got, fmt.Sprintf("mail #%d", mid)) || !strings.Contains(got, "switchboard_read_mail") {
		t.Fatalf("interject notice: %q", got)
	}
	if strings.Contains(got, "LONG-END-BUSY") || len(got) > inlineMailMax {
		t.Fatalf("the long body reached the tool result (%d bytes)", len(got))
	}
	if n, _ := e.st.PendingMail(lead.ID); n != 1 {
		t.Errorf("long mail isn't pending for the next turn: %d", n)
	}
	if again := interject(); strings.Contains(again, fmt.Sprintf("mail #%d", mid)) || strings.Contains(again, "message queued") {
		t.Errorf("the notice repeated after another tool call: %q", again)
	}
	// Short mail in the same turn is still handed over whole; the long notice isn't repeated.
	if err := e.deliverMail(helper, lead, "report", "short progress note", runNote{}); err != nil {
		t.Fatal(err)
	}
	if got := interject(); !strings.Contains(got, "short progress note") || strings.Contains(got, fmt.Sprintf("mail #%d", mid)) {
		t.Errorf("short interjection with the long notice: %q", got)
	}
	if n, _ := e.st.PendingMail(lead.ID); n != 1 {
		t.Errorf("pending after short mail: %d, want 1 (the long report)", n)
	}
	// The turn ends: the next prompt carries the long report whole.
	rt.mu.Lock()
	rt.busy = false
	rt.mu.Unlock()
	rec := httptest.NewRecorder()
	rt.ctl.ServeHTTP(rec, httptest.NewRequest("GET", "/next?idle=1", nil))
	var cmd Command
	if err := json.Unmarshal(rec.Body.Bytes(), &cmd); err != nil || cmd.Type != "prompt" {
		t.Fatalf("/next command: %+v %v", cmd, err)
	}
	if !strings.Contains(cmd.Text, body) {
		t.Errorf("next turn prompt is missing the full report (%d bytes in prompt)", len(cmd.Text))
	}
}

// A long switchboard_send_message is stored whole and confirmed as stored (with its mail id),
// a busy recipient gets only a notice, and the full text arrives in its next prompt.
func TestLongSendMessageStoredQueuedAndReadable(t *testing.T) {
	a, _, rt := longMailSetup(t)
	e := a.e
	rt.mu.Lock()
	rt.busy = true
	rt.mu.Unlock()
	lead, _ := e.st.Thread(a.lead.ID)
	helper, _ := e.st.Thread(a.helper.ID)
	body := longBody("SEND")
	args, _ := json.Marshal(map[string]any{"to": lead.ID, "text": body})
	out, err := e.callTool(t.Context(), nil, helper, "send_message", args)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, "Sent.") || !strings.Contains(out, "Stored as mail #") || !strings.Contains(out, "switchboard_read_mail") {
		t.Fatalf("send_message answer: %q", out)
	}
	rec := httptest.NewRecorder()
	rt.ctl.ServeHTTP(rec, httptest.NewRequest("POST", "/interject", nil))
	var ij struct{ Text string }
	_ = json.Unmarshal(rec.Body.Bytes(), &ij)
	if !strings.Contains(ij.Text, "1 message queued") || strings.Contains(ij.Text, "LONG-END-SEND") {
		t.Fatalf("interject for long send_message: %q", ij.Text)
	}
	// The stored row is the whole message; the recipient reads it back in full.
	ms, err := e.st.WaitingMail(lead.ID)
	if err != nil || len(ms) != 1 || ms[0].Body != body {
		t.Fatalf("stored mail: %d rows, err %v", len(ms), err)
	}
	if got := readAllMail(t, e, rt, lead, ms[0].ID); got != body {
		t.Errorf("read_mail after send_message: %d bytes, want %d", len(got), len(body))
	}
}

// report's confirmation for a long report says it is stored and queued (not that the model
// saw it), and the full text stays readable by its parent even after the consult's chat is
// deleted (its disk freed).
func TestLongReportHonestConfirmationAndRecoveryAfterConsultGone(t *testing.T) {
	e, _, _, agent := consultSetup(t)
	if _, err := requestConsultAt(t, e, agent, nil, "review the long report path", ""); err != nil {
		t.Fatal(err)
	}
	kids, _ := e.st.Children(agent.ID)
	var consult *store.Thread
	for i := range kids {
		if kids[i].Role == "consult" {
			consult = &kids[i]
			break
		}
	}
	if consult == nil {
		t.Fatal("no consult started")
	}
	body := longBody("CONFIRM")
	args, _ := json.Marshal(map[string]any{"result": body})
	out, err := e.callTool(context.Background(), nil, consult, "report", args)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Report stored as mail #") || !strings.Contains(out, "never put in a tool result") || !strings.Contains(out, "switchboard_read_mail") {
		t.Fatalf("report confirmation overclaims: %q", out)
	}
	re := regexp.MustCompile(`mail #(\d+)`)
	m := re.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no mail id in %q", out)
	}
	id, _ := strconv.ParseInt(m[1], 10, 64)
	asker, _ := e.st.Thread(agent.ID)
	if got := readAllMail(t, e, nil, asker, id); got != body {
		t.Errorf("asker couldn't recover the full report: %d bytes, want %d", len(got), len(body))
	}
	// The consult's chat is gone (as after its disk is freed): the parent still reads the report.
	if _, err := e.st.DeleteThreads([]string{consult.ID}); err != nil {
		t.Fatal(err)
	}
	if got := readAllMail(t, e, nil, asker, id); got != body {
		t.Errorf("report lost after the consult was deleted: %d bytes, want %d", len(got), len(body))
	}
}

// The agent config pins OpenCode's generic tool-output cap (not raised) explicitly.
func TestAgentConfigPinsToolOutputPolicy(t *testing.T) {
	e := newTestEngine(t)
	th := chatOn(t, e, KindOpenAI, "https://api.openai.com/v1", "k")
	p, _ := e.st.Project(th.ProjectID)
	files, err := e.agentFiles(p, th)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		ToolOutput struct {
			MaxBytes int `json:"max_bytes"`
			MaxLines int `json:"max_lines"`
		} `json:"tool_output"`
	}
	if err := json.Unmarshal([]byte(files["opencode.json"]), &cfg); err != nil {
		t.Fatalf("opencode.json: %v", err)
	}
	if cfg.ToolOutput.MaxBytes != 51200 || cfg.ToolOutput.MaxLines != 2000 {
		t.Errorf("tool_output = %+v, want max_bytes 51200 max_lines 2000", cfg.ToolOutput)
	}
}

// The inline/deferred boundary: exactly inlineMailMax bytes stays inline; one byte more is
// deferred for the next-turn prompt, never put in a tool result.
func TestLongMailInlineBoundary(t *testing.T) {
	a := newAdvisorSetup(t)
	atCap := strings.Repeat("a", inlineMailMax)
	overCap := strings.Repeat("b", inlineMailMax+1)
	if err := a.e.st.PutMail(&store.Mail{ThreadID: a.lead.ID, FromThread: a.helper.ID, Kind: "report", Body: atCap}); err != nil {
		t.Fatal(err)
	}
	if err := a.e.st.PutMail(&store.Mail{ThreadID: a.lead.ID, FromThread: a.helper.ID, Kind: "report", Body: overCap}); err != nil {
		t.Fatal(err)
	}
	inline, deferred, err := a.e.st.InterjectMailInline(a.lead.ID, 10, inlineMailMax)
	if err != nil {
		t.Fatal(err)
	}
	if len(inline) != 1 || len(inline[0].Body) != inlineMailMax || len(deferred) != 1 || len(deferred[0].Body) != inlineMailMax+1 {
		t.Fatalf("inline=%d deferred=%d", len(inline), len(deferred))
	}
	if n, _ := a.e.st.PendingMail(a.lead.ID); n != 1 {
		t.Errorf("pending after boundary: %d, want 1 (the deferred one)", n)
	}
}

// read_mail's byte paging never splits a multi-byte character.
func TestSliceMailNeverSplitsUTF8(t *testing.T) {
	body := strings.Repeat("aé😀", 1000)
	var got strings.Builder
	offset := 0
	for i := 0; i < 2000; i++ {
		chunk, start, end := SliceMail(body, offset, 7)
		if start != offset || len(chunk) == 0 && end != len(body) {
			t.Fatalf("page %d: start=%d offset=%d end=%d len=%d", i, start, offset, end, len(chunk))
		}
		if !utf8.ValidString(chunk) {
			t.Fatalf("page %d split a character: %q", i, chunk)
		}
		got.WriteString(chunk)
		if end == len(body) {
			break
		}
		offset = end
	}
	if got.String() != body {
		t.Errorf("reassembled %d bytes, want %d", got.Len(), len(body))
	}
}
