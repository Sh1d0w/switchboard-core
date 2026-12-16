package core

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// opCallTool calls a tool of a conversation the way the loop does.
func opCallTool(t *testing.T, s *opSetup, c *store.OpConversation, tool string, args map[string]any) opResult {
	t.Helper()
	tl, ok := opToolByName(tool, c.Scope)
	if !ok {
		return opFail("not offered")
	}
	return tl.run(&opCallCtx{ctx: context.Background(), e: s.e, t: &opTurnState{e: s.e, c: c}, c: c}, args)
}

// seedAttempt writes a build attempt of a chat (the store's insert path: empty ID).
func seedAttempt(t *testing.T, s *opSetup, th *store.Thread, status, output, errMsg string) *store.BuildAttempt {
	t.Helper()
	a := &store.BuildAttempt{ProjectID: th.ProjectID, ThreadID: th.ID, Machine: store.LocalMachine,
		Status: status, Started: time.Now().Add(-time.Minute).UnixMilli(), Ended: time.Now().UnixMilli(),
		Seconds: 60, Error: errMsg, Output: output, OutputTotal: len(output)}
	if err := s.e.st.PutBuildAttempt(a); err != nil {
		t.Fatal(err)
	}
	return a
}

// chat_build_log: a failed build's attempt reads back whole — status, exit status, the step it
// died at, and the log — after the fact (the incident's gap).
func TestOpChatBuildLogFailedBuild(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	c := s.conv(t, s.p.ID)
	output := "#5 DONE 0.5s\n" +
		"#6 [2/3] RUN apt-get install -y jq\n#6 0.3 Get:1 http://deb jq\n" +
		"#7 ERROR: process \"/bin/sh -c apt-get install -y nope\" did not complete successfully: exit code: 100\n"
	seedAttempt(t, s, s.chat, "failed", output, "bootstrap build failed: exit status 100")

	res := opCallTool(t, s, c, "chat_build_log", map[string]any{"chat": s.chat.ID})
	if res.err != nil {
		t.Fatal(res.err)
	}
	v, ok := res.view.(opBuildLogView)
	if !ok {
		t.Fatalf("view: %#v", res.view)
	}
	if v.Status != "failed" || v.ExitCode != 100 {
		t.Errorf("status/exit: %+v", v)
	}
	if len(v.Steps) == 0 || !v.Steps[len(v.Steps)-1].Failed {
		t.Errorf("no step marked failed: %+v", v.Steps)
	}
	if !strings.Contains(v.Log, "Unable") && !strings.Contains(v.Log, "exit code: 100") {
		t.Errorf("the log: %q", v.Log)
	}
}

// A chat with no recorded build says so; a start that reused the image says no build ran; a
// capped log says only its end is kept.
func TestOpChatBuildLogStates(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	c := s.conv(t, s.p.ID)
	other := &store.Thread{ProjectID: s.p.ID, Kind: "chat", Title: "no build", Status: "idle"}
	if err := s.e.st.CreateThread(other); err != nil {
		t.Fatal(err)
	}
	res := opCallTool(t, s, c, "chat_build_log", map[string]any{"chat": other.ID})
	if res.err != nil || !strings.Contains(opViewText(res.view), "no recorded image build") {
		t.Errorf("no attempt: %v %v", res.err, opViewText(res.view))
	}

	seedAttempt(t, s, other, "built", "", "")
	res = opCallTool(t, s, c, "chat_build_log", map[string]any{"chat": other.ID})
	v := res.view.(opBuildLogView)
	if !strings.Contains(v.Note, "No build ran") {
		t.Errorf("reused image: %+v", v)
	}

	capped := &store.BuildAttempt{ProjectID: s.p.ID, ThreadID: other.ID, Status: "built",
		Started: time.Now().UnixMilli(), Output: strings.Repeat("x", 100), OutputTotal: 300 << 10}
	if err := s.e.st.PutBuildAttempt(capped); err != nil {
		t.Fatal(err)
	}
	res = opCallTool(t, s, c, "chat_build_log", map[string]any{"chat": other.ID})
	v = res.view.(opBuildLogView)
	if !strings.Contains(v.Note, "Only the end of the log is kept") {
		t.Errorf("capped log: %+v", v)
	}
}

// chat_build_log pages: 12,000 characters, oldest kept line first, pages never cut a rune.
func TestOpChatBuildLogPaging(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	c := s.conv(t, s.p.ID)
	// a multi-byte rune straddling the first page boundary: page 1 must end on a rune edge
	output := strings.Repeat("a", 11999) + "é" + strings.Repeat("b", 30000)
	seedAttempt(t, s, s.chat, "built", output, "")

	first := opCallTool(t, s, c, "chat_build_log", map[string]any{"chat": s.chat.ID, "page": float64(1)}).view.(opBuildLogView)
	if first.Pages != 4 {
		t.Fatalf("pages: %d", first.Pages)
	}
	if first.Log != strings.Repeat("a", 11999) {
		t.Errorf("page 1 cut a rune or misaligned: %d bytes", len(first.Log))
	}
	var joined string
	pages := []opBuildLogView{first}
	for page := 2; page <= 4; page++ {
		v := opCallTool(t, s, c, "chat_build_log", map[string]any{"chat": s.chat.ID, "page": float64(page)}).view.(opBuildLogView)
		pages = append(pages, v)
	}
	second := pages[1]
	if !strings.HasPrefix(second.Log, "é") {
		t.Errorf("page 2 lost the rune: %.4q", second.Log[:4])
	}
	joined = first.Log + second.Log + pages[2].Log + pages[3].Log
	if joined != output {
		t.Errorf("the pages don't reassemble the log")
	}
	for _, pg := range pages {
		if !utf8.ValidString(pg.Log) {
			t.Error("a page is not valid UTF-8")
		}
	}
	over := opCallTool(t, s, c, "chat_build_log", map[string]any{"chat": s.chat.ID, "page": float64(9)}).view.(opBuildLogView)
	if over.Log != "(the log has 4 pages)" {
		t.Errorf("past the end: %q", over.Log)
	}
}

// The log is masked whole, before paging: a secret straddling a page cut can't survive it.
func TestOpChatBuildLogMasks(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	c := s.conv(t, s.p.ID)
	secret := "sup3r-s3cret-value-xyz"
	if err := s.e.st.PutSecret(s.p.ID, "TOKEN", secret, "build"); err != nil {
		t.Fatal(err)
	}
	output := strings.Repeat("a", 11990) + secret + strings.Repeat("b", 20000)
	seedAttempt(t, s, s.chat, "built", output, "")

	var joined string
	for page := 1; page <= 3; page++ {
		v := opCallTool(t, s, c, "chat_build_log", map[string]any{"chat": s.chat.ID, "page": float64(page)}).view.(opBuildLogView)
		if strings.Contains(v.Log, secret) {
			t.Errorf("page %d holds the secret", page)
		}
		joined += v.Log
	}
	if !strings.Contains(joined, secretMark) {
		t.Errorf("the secret was not masked: %.80q", joined)
	}
}

// Scoping: a project conversation reads its project's chats only; a server conversation any.
func TestOpChatBuildLogScope(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	other := &store.Project{Name: "Other"}
	if err := s.e.st.CreateProject(other); err != nil {
		t.Fatal(err)
	}
	theirs := &store.Thread{ProjectID: other.ID, Kind: "chat", Title: "theirs", Status: "idle"}
	if err := s.e.st.CreateThread(theirs); err != nil {
		t.Fatal(err)
	}
	seedAttempt(t, s, theirs, "built", "log of theirs", "")

	pc, sc := s.conv(t, s.p.ID), s.conv(t, "")
	res := opCallTool(t, s, pc, "chat_build_log", map[string]any{"chat": theirs.ID})
	if res.err == nil || !strings.Contains(res.err.Error(), "Harbor Lights only") {
		t.Errorf("a project conversation read another project's chat: %v", res.err)
	}
	res = opCallTool(t, s, sc, "chat_build_log", map[string]any{"chat": theirs.ID})
	if res.err != nil {
		t.Errorf("a server conversation was refused: %v", res.err)
	}
	if _, ok := opToolByName("chat_build_log", ""); !ok {
		t.Error("a server conversation has no chat_build_log")
	}
}

// project_bootstrap: the script, the build state, the secrets' and variables' names (never
// their values), the end of the last build's log, and any proposal waiting for the user.
func TestOpProjectBootstrap(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	c := s.conv(t, s.p.ID)
	s.p.Bootstrap = "echo hi\napt-get install -y jq\n"
	s.p.Env = map[string]string{"APP_ENV": "prod"}
	if err := s.e.st.UpdateProject(s.p); err != nil {
		t.Fatal(err)
	}
	p, _ := s.e.st.Project(s.p.ID)
	p.BuildStatus, p.BuildMachineName = "built", "GMKtec M3"
	if err := s.e.st.SetProjectBuild(p); err != nil {
		t.Fatal(err)
	}
	if err := s.e.st.PutSecret(s.p.ID, "NPM_TOKEN", "never-show-this-value", "build"); err != nil {
		t.Fatal(err)
	}
	seedAttempt(t, s, s.chat, "built", "#4 DONE 1.0s\n#5 [2/2] RUN echo hi\n#5 0.2 hi\n", "")

	res := opCallTool(t, s, c, "project_bootstrap", nil)
	if res.err != nil {
		t.Fatal(res.err)
	}
	out := opViewText(res.view)
	for _, want := range []string{"echo hi", "apt-get install -y jq", "built (on GMKtec M3)", "NPM_TOKEN", "APP_ENV", "RUN echo hi"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "never-show-this-value") {
		t.Error("a secret's value is shown")
	}

	// a project without a script says so
	plain := &store.Project{Name: "Plain"}
	if err := s.e.st.CreateProject(plain); err != nil {
		t.Fatal(err)
	}
	cc := s.conv(t, plain.ID)
	out = opViewText(opCallTool(t, s, cc, "project_bootstrap", nil).view)
	if !strings.Contains(out, "no bootstrap script") {
		t.Errorf("no-script project: %s", out)
	}
}

// project_bootstrap_save proposes through the agent's own approval path: the inbox item, the
// same rules (a secret in the script is refused, clear removes), the same chat the card shows in.
func TestOpProjectBootstrapSave(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	c := s.conv(t, s.p.ID)
	s.p.Bootstrap = "echo hi\n" // the project has a script (a proposal lands only on approval)
	if err := s.e.st.UpdateProject(s.p); err != nil {
		t.Fatal(err)
	}

	res := opCallTool(t, s, c, "project_bootstrap_save", map[string]any{"script": "apt-get install -y jq\n", "reason": "the user asked for jq"})
	if res.err != nil {
		t.Fatal(res.err)
	}
	if !strings.Contains(opViewText(res.view), "Asked the user to approve") {
		t.Errorf("view: %s", opViewText(res.view))
	}
	items := bootstrapInbox(t, s.e)
	if len(items) != 1 {
		t.Fatalf("proposals: %d", len(items))
	}
	if items[0].ThreadID != s.chat.ID || !strings.Contains(items[0].Body, `"script":"apt-get install -y jq\n"`) {
		t.Errorf("proposal: %+v", items[0])
	}

	// the project's script again: nothing proposed
	res = opCallTool(t, s, c, "project_bootstrap_save", map[string]any{"script": "echo hi\n", "reason": "again"})
	if res.err != nil || !strings.Contains(opViewText(res.view), "already is exactly that") {
		t.Errorf("no-op: %v %s", res.err, opViewText(res.view))
	}
	if n := len(bootstrapInbox(t, s.e)); n != 1 {
		t.Errorf("a no-op proposed again: %d", n)
	}

	// a secret's value in the script is refused
	secret := "op-save-secret-value"
	if err := s.e.st.PutSecret(s.p.ID, "TOK", secret, "build"); err != nil {
		t.Fatal(err)
	}
	res = opCallTool(t, s, c, "project_bootstrap_save", map[string]any{"script": "echo " + secret + "\n", "reason": "x"})
	if res.err == nil || !strings.Contains(res.err.Error(), "/run/secrets/") {
		t.Errorf("a secret in the script: %v", res.err)
	}

	// empty without clear is refused; with clear it proposes removing the script
	res = opCallTool(t, s, c, "project_bootstrap_save", map[string]any{"script": "  \n", "reason": "x"})
	if res.err == nil || !strings.Contains(res.err.Error(), "clear=true") {
		t.Errorf("empty script: %v", res.err)
	}
	res = opCallTool(t, s, c, "project_bootstrap_save", map[string]any{"script": "", "reason": "drop it", "clear": true})
	if res.err != nil {
		t.Fatal(res.err)
	}
	items = bootstrapInbox(t, s.e) // the earlier proposal is superseded (answered), so only this one waits
	if len(items) != 1 || !strings.Contains(items[0].Body, `"op":"clear"`) {
		t.Errorf("clear proposal: %+v", items)
	}

	// left out, the chat is the project's most recently used one
	second := &store.Thread{ProjectID: s.p.ID, Kind: "chat", Title: "newest", ModelID: s.model, Status: "idle"}
	if err := s.e.st.CreateThread(second); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	if ok, err := s.e.st.SetTitleIf(second.ID, second.Title, "newest used"); !ok || err != nil {
		t.Fatal(err)
	}
	res = opCallTool(t, s, c, "project_bootstrap_save", map[string]any{"script": "echo x\n", "reason": "x"})
	if res.err != nil {
		t.Fatal(res.err)
	}
	items = bootstrapInbox(t, s.e) // newest first
	if len(items) == 0 || items[0].ThreadID != second.ID {
		t.Errorf("the proposal went to %+v, not the most recently used chat %s", items, second.ID)
	}

	// a project conversation can't propose for another project
	other := &store.Project{Name: "Other"}
	if err := s.e.st.CreateProject(other); err != nil {
		t.Fatal(err)
	}
	res = opCallTool(t, s, c, "project_bootstrap_save", map[string]any{"project": other.ID, "script": "echo x\n", "reason": "x"})
	if res.err == nil || !strings.Contains(res.err.Error(), "Harbor Lights only") {
		t.Errorf("another project: %v", res.err)
	}

	// a server conversation may name any chat to read, but the proposal's chat must be in the
	// project it proposes for
	foreign := &store.Thread{ProjectID: other.ID, Kind: "chat", Title: "foreign", Status: "idle"}
	if err := s.e.st.CreateThread(foreign); err != nil {
		t.Fatal(err)
	}
	sc := s.conv(t, "")
	res = opCallTool(t, s, sc, "project_bootstrap_save", map[string]any{"project": s.p.ID, "chat": foreign.ID, "script": "echo x\n", "reason": "x"})
	if res.err == nil || !strings.Contains(res.err.Error(), "not in this project") {
		t.Errorf("a chat of another project: %v", res.err)
	}
	res = opCallTool(t, s, sc, "project_bootstrap_save", map[string]any{"project": s.p.ID, "chat": s.chat.ID, "script": "echo x\n", "reason": "x"})
	if res.err != nil {
		t.Errorf("the project's own chat: %v", res.err)
	}
}
