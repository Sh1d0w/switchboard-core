package core

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Connected tools by scope: global servers (on for every project, or only where a project
// switches them on) and a project's own. The fakes in mcpfake_test.go stand in for every
// server: nothing here leaves the machine.

// addGlobal adds the fake server as a global one (on for every project or not), attached nowhere.
func (m *mcpEnv) addGlobal(t *testing.T, f *fakeMCP, name string, on bool) *McpServerView {
	t.Helper()
	f.key = "canary-key-123456"
	v, err := m.e.AddMcpServer(context.Background(), McpServerReq{Name: name, URL: f.url(), Auth: "header", GlobalOn: on,
		Header: &McpHeaderAuth{Scheme: "bearer", Value: f.key}})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func (m *mcpEnv) project(t *testing.T, name, network string) (*store.Project, *store.Thread) {
	t.Helper()
	p := &store.Project{Name: name, Network: network}
	if err := m.e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	th := &store.Thread{ProjectID: p.ID, Kind: "chat", Status: "idle"}
	if err := m.e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	return p, th
}

func (m *mcpEnv) offered(t *testing.T, th *store.Thread) bool {
	t.Helper()
	th, _ = m.e.st.Thread(th.ID)
	return has(toolNames(m.e.toolsFor(th)), "mcp_call")
}

func servedSlugs(e *Engine, projectID string) []string {
	var out []string
	for _, s := range e.mcpServersIn(projectID) {
		out = append(out, s.Slug)
	}
	return out
}

func bptr(b bool) *bool { return &b }

// A global server: off, nobody gets it; on, every project does with the starting policies,
// and its host counts as the allowance of an Allowlist project; a project can switch it off
// for itself, and switching it back on forgets that choice.
func TestMcpScopeGlobalSwitch(t *testing.T) {
	m := newMcpEnv(t)
	f := newFakeMCP(t)
	v := m.addGlobal(t, f, "Tracker", false)
	p2, th2 := m.project(t, "second", "restricted")
	if m.offered(t, m.th) || m.offered(t, th2) || m.e.mcpPreamble(m.p) != "" || len(m.e.McpHosts(p2.ID)) != 0 {
		t.Fatal("a global server switched off reaches a project")
	}
	if _, err := m.e.PatchMcpServer(context.Background(), v.ID, McpServerPatch{GlobalOn: bptr(true)}); err != nil {
		t.Fatal(err)
	}
	if !m.offered(t, m.th) || !m.offered(t, th2) {
		t.Fatal("on for every project, but not offered")
	}
	if !strings.Contains(m.e.mcpPreamble(p2), "tracker (Tracker): 3 tools") {
		t.Errorf("preamble: %s", m.e.mcpPreamble(p2))
	}
	if hosts := m.e.McpHosts(p2.ID); len(hosts) != 1 || hosts[0].Name != "Tracker" {
		t.Errorf("an Allowlist project's reach: %+v", hosts)
	}
	// the starting policies were stored on first use: a custom server's tools ask
	if pol, _ := m.e.st.McpPolicies(p2.ID, v.ID); pol["get_issue"].Policy != "ask" || pol["get_issue"].DefHash == "" {
		t.Errorf("starting policies: %+v", pol)
	}
	if ctx := m.e.McpContext(p2); ctx.Servers != 1 || ctx.Tools != 3 || ctx.Chars == 0 {
		t.Errorf("context: %+v", ctx)
	}
	view, _ := m.e.McpServerView(v.ID)
	if len(view.Projects) != 2 || view.Listed != 3 {
		t.Errorf("used by %v, listed %d", view.Projects, view.Listed)
	}
	// the second project switches it off for itself (and its own policy is kept)
	_ = m.e.SetProjectMcpChoice(p2.ID, v.ID, nil, map[string]string{"get_issue": "allow"})
	if err := m.e.SetProjectMcp(p2.ID, v.ID, false, nil); err != nil {
		t.Fatal(err)
	}
	if m.offered(t, th2) || !m.offered(t, m.th) || len(m.e.McpHosts(p2.ID)) != 0 {
		t.Error("switched off in one project: wrong projects get it")
	}
	view, _ = m.e.McpServerView(v.ID)
	if len(view.Projects) != 1 || len(view.OffIn) != 1 || view.OffIn[0] != p2.ID {
		t.Errorf("used by %v, off in %v", view.Projects, view.OffIn)
	}
	ps, _ := m.e.ProjectMcp(p2.ID)
	if len(ps) != 1 || ps[0].Enabled || ps[0].Choice != "off" {
		t.Errorf("project view: %+v", ps)
	}
	// back on: the same as the default, so no choice is kept, but the policies are
	if err := m.e.SetProjectMcp(p2.ID, v.ID, true, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := m.e.st.McpAttachment(p2.ID, v.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("switching back to the default kept a choice: %v", err)
	}
	if pol, _ := m.e.st.McpPolicies(p2.ID, v.ID); pol["get_issue"].Policy != "allow" {
		t.Error("switching back lost the project's tool choices")
	}
	// global off: every project following it loses it
	if _, err := m.e.PatchMcpServer(context.Background(), v.ID, McpServerPatch{GlobalOn: bptr(false)}); err != nil {
		t.Fatal(err)
	}
	if m.offered(t, m.th) || m.offered(t, th2) {
		t.Error("switched off everywhere, still offered")
	}
	// choosing tools doesn't switch it on (enabled left out: as it is)
	if err := m.e.SetProjectMcpChoice(p2.ID, v.ID, nil, map[string]string{"create_issue": "allow"}); err != nil || m.offered(t, th2) {
		t.Errorf("choosing tools switched it on: %v", err)
	}
}

// A project that switched a global server on keeps it when the global switch goes off (that
// is how an attachment from before scopes keeps working); one that switched it off stays off
// when it goes on.
func TestMcpScopeProjectChoiceWins(t *testing.T) {
	m := newMcpEnv(t)
	f := newFakeMCP(t)
	v := m.addGlobal(t, f, "Tracker", false)
	p2, th2 := m.project(t, "second", "open")
	p3, th3 := m.project(t, "third", "open")
	_ = m.e.SetProjectMcp(m.p.ID, v.ID, true, nil) // on here although off everywhere
	_ = m.e.SetProjectMcp(p3.ID, v.ID, false, nil) // the default already: no choice
	if !m.offered(t, m.th) || m.offered(t, th2) || m.offered(t, th3) {
		t.Fatal("switched on in one project only")
	}
	_, _ = m.e.PatchMcpServer(context.Background(), v.ID, McpServerPatch{GlobalOn: bptr(true)})
	_ = m.e.SetProjectMcp(p2.ID, v.ID, false, nil)
	_, _ = m.e.PatchMcpServer(context.Background(), v.ID, McpServerPatch{GlobalOn: bptr(false)})
	if !m.offered(t, m.th) || m.offered(t, th2) || m.offered(t, th3) {
		t.Error("after on and off again: the first keeps it, the others don't get it")
	}
	_, _ = m.e.PatchMcpServer(context.Background(), v.ID, McpServerPatch{GlobalOn: bptr(true)})
	if !m.offered(t, m.th) || m.offered(t, th2) || !m.offered(t, th3) {
		t.Error("on again: the one that switched it off stays off")
	}
	// forgetting a project's choices: it follows the global switch again
	if err := m.e.DetachProjectMcp(p2.ID, v.ID); err != nil || !m.offered(t, th2) {
		t.Errorf("detach: %v", err)
	}
}

// A project's own server: only that project sees it, lists it, can switch it or call it; a
// stray row elsewhere changes nothing; it has no global switch; deleting the project deletes
// it (its sign-in revoked) and leaves global servers alone.
func TestMcpScopeProjectOwn(t *testing.T) {
	m := newMcpEnv(t)
	f := newFakeMCP(t)
	f.key = "canary-key-123456"
	p2, th2 := m.project(t, "second", "open")
	if _, err := m.e.AddMcpServer(context.Background(), McpServerReq{Name: "Jira", URL: f.url(), Auth: "header", Scope: "project:pj_nope",
		Header: &McpHeaderAuth{Scheme: "bearer", Value: f.key}}); err == nil || !strings.Contains(err.Error(), "no project") {
		t.Errorf("an unknown project's scope: %v", err)
	}
	if _, err := m.e.AddMcpServer(context.Background(), McpServerReq{Name: "Jira", URL: f.url(), Auth: "header", Scope: "team",
		Header: &McpHeaderAuth{Scheme: "bearer", Value: f.key}}); err == nil {
		t.Error("a scope that isn't one was accepted")
	}
	own, err := m.e.AddMcpServer(context.Background(), McpServerReq{Name: "Jira", URL: f.url(), Auth: "header", Scope: "project:" + m.p.ID,
		GlobalOn: true, Header: &McpHeaderAuth{Scheme: "bearer", Value: f.key}})
	if err != nil {
		t.Fatal(err)
	}
	if own.ProjectID != m.p.ID || own.GlobalOn {
		t.Fatalf("own server: %+v", own.McpServer)
	}
	g := m.addGlobal(t, newFakeMCP(t), "Docs", true)
	if s := servedSlugs(m.e, m.p.ID); len(s) != 2 {
		t.Errorf("its project gets %v", s)
	}
	if s := servedSlugs(m.e, p2.ID); len(s) != 1 || s[0] != g.Slug {
		t.Errorf("another project gets %v", s)
	}
	if ps, _ := m.e.ProjectMcp(p2.ID); len(ps) != 1 || ps[0].ID != g.ID {
		t.Errorf("another project lists %+v", ps)
	}
	if ps, _ := m.e.ProjectMcp(m.p.ID); len(ps) != 2 || !ps[0].Enabled || ps[0].Choice != "" {
		t.Errorf("its project lists %+v", ps)
	}
	if err := m.e.SetProjectMcp(p2.ID, own.ID, true, nil); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("another project switched it on: %v", err)
	}
	if err := m.e.DetachProjectMcp(p2.ID, own.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("another project detached it: %v", err)
	}
	_ = m.e.st.AttachMcp(p2.ID, own.ID, true) // a stray row (by hand)
	if s := servedSlugs(m.e, p2.ID); len(s) != 1 {
		t.Errorf("a stray row let another project use it: %v", s)
	}
	if _, err := m.call(t, "mcp_call", `{"server":"jira","tool":"get_issue","arguments":{}}`); err != nil && strings.Contains(err.Error(), "no connected server") {
		t.Errorf("its project can't call it: %v", err)
	}
	th2, _ = m.e.st.Thread(th2.ID)
	if _, err := m.e.callTool(context.Background(), nil, th2, "mcp_call", []byte(`{"server":"jira","tool":"get_issue","arguments":{}}`)); err == nil || !strings.Contains(err.Error(), "no connected server") {
		t.Errorf("another project called it: %v", err)
	}
	if _, err := m.e.PatchMcpServer(context.Background(), own.ID, McpServerPatch{GlobalOn: bptr(true)}); err == nil {
		t.Error("a project's own server took a global switch")
	}
	if err := m.e.DetachProjectMcp(m.p.ID, own.ID); err == nil || !strings.Contains(err.Error(), "own") {
		t.Errorf("detaching its own: %v", err)
	}
	// switched off in its project
	_ = m.e.SetProjectMcp(m.p.ID, own.ID, false, nil)
	if s := servedSlugs(m.e, m.p.ID); len(s) != 1 || s[0] != g.Slug {
		t.Errorf("switched off, its project gets %v", s)
	}
	_ = m.e.SetProjectMcp(m.p.ID, own.ID, true, nil)
	// deleting the project takes it, with its rows; the global server stays
	_ = m.e.SetProjectMcp(m.p.ID, own.ID, true, map[string]string{"get_issue": "allow"})
	m.events()
	if err := m.e.DeleteProject(m.p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.e.st.McpServer(own.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("its own server outlived the project: %v", err)
	}
	if atts, _ := m.e.st.McpAttachments(""); len(atts) != 0 {
		t.Errorf("rows left: %+v", atts)
	}
	if pol, _ := m.e.st.McpPolicies(m.p.ID, own.ID); len(pol) != 0 {
		t.Error("policies left")
	}
	if _, err := m.e.st.McpServer(g.ID); err != nil {
		t.Error("deleting a project took a global server")
	}
	if !strings.Contains(m.events(), "mcp_servers") {
		t.Error("no mcp_servers event after the project took its server")
	}
}

// No network: a global server on for every project still reaches none of it.
func TestMcpScopeNoNetwork(t *testing.T) {
	m := newMcpEnv(t)
	v := m.addGlobal(t, newFakeMCP(t), "Tracker", true)
	p2, th2 := m.project(t, "offline", "none")
	if m.offered(t, th2) || m.e.mcpPreamble(p2) != "" || len(m.e.McpHosts(p2.ID)) != 0 || m.e.McpContext(p2).Servers != 0 {
		t.Error("a project without network gets a global server")
	}
	if view, _ := m.e.McpServerView(v.ID); len(view.Projects) != 1 || view.Projects[0] != m.p.ID {
		t.Errorf("used by %v (the offline project counts)", view.Projects)
	}
}

// An approval for a global server on for every project (no row for the project) runs; one
// whose project switched the server off since is stale.
func TestMcpScopeApprovals(t *testing.T) {
	m := newMcpEnv(t)
	f := newFakeMCP(t)
	v := m.addGlobal(t, f, "Tracker", true)
	ask := func() string {
		t.Helper()
		if out, err := m.call(t, "mcp_call", `{"server":"tracker","tool":"create_issue","arguments":{"title":"x"}}`); err != nil || !strings.Contains(out, "approve") {
			t.Fatalf("ask: %q %v", out, err)
		}
		items, _ := m.e.st.PendingMcpApprovals(m.th.ID)
		if len(items) != 1 {
			t.Fatalf("approvals: %d", len(items))
		}
		return items[0].ID
	}
	before := len(f.Calls())
	if err := m.e.AnswerInboxAlways(ask(), "approve", false); err != nil {
		t.Fatal(err)
	}
	mcpWait(t, func() bool { return len(f.Calls()) == before+1 })
	id := ask()
	_ = m.e.SetProjectMcp(m.p.ID, v.ID, false, nil)
	if err := m.e.AnswerInboxAlways(id, "approve", false); err != nil {
		t.Fatal(err)
	}
	mcpWait(t, func() bool { n, _ := m.e.st.PendingMail(m.th.ID); return n > 1 })
	mails, _ := m.e.st.TakeMail(m.th.ID, 10, false)
	if last := mails[len(mails)-1].Body; !strings.Contains(last, "no longer on for this project") {
		t.Errorf("stale approval: %s", last)
	}
	if len(f.Calls()) != before+1 {
		t.Error("a switched-off server's approval ran")
	}
}

// A sign-in that needs the user again: an inbox item in each project using the server (a
// global one on for every project included), none in a project that switched it off.
func TestMcpScopeNeedsAuthItems(t *testing.T) {
	m := newMcpEnv(t)
	v := m.addGlobal(t, newFakeMCP(t), "Tracker", true)
	p2, _ := m.project(t, "second", "open")
	p3, _ := m.project(t, "third", "open")
	_ = m.e.SetProjectMcp(p3.ID, v.ID, false, nil)
	m.e.mcpNeedsAuth(v.ID, "The key was refused")
	for pid, want := range map[string]bool{m.p.ID: true, p2.ID: true, p3.ID: false} {
		if got := m.e.st.PendingMcpAuth(pid, v.ID) != ""; got != want {
			t.Errorf("project %s: item %v, want %v", pid, got, want)
		}
	}
}

// Servers from before scopes become global and off; the projects that had them switched on
// keep them, the others don't get them. Their rows keep their meaning: 1 is "on here", 0 is
// "off here" (so switching the server on for every project later leaves that project out).
func TestMcpScopeMigration(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	var pids []string
	for _, n := range []string{"attached", "attached-off", "never"} {
		p := &store.Project{Name: n, Network: "open"}
		if err := st.CreateProject(p); err != nil {
			t.Fatal(err)
		}
		pids = append(pids, p.ID)
	}
	st.Close()
	// make it a database from before scopes: the table without its new columns, rows as
	// that version wrote them
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`ALTER TABLE mcp_servers DROP COLUMN project_id`,
		`ALTER TABLE mcp_servers DROP COLUMN global_on`,
		`PRAGMA user_version = ` + strconv.Itoa(store.SchemaVersion()-2),
		`INSERT INTO mcp_servers(id,name,slug,url,auth,status,tools,created,updated) VALUES('ms_old','Jira','jira','https://mcp.example.com/mcp','none','connected','[]',1,1)`,
		`INSERT INTO mcp_project_servers(project_id,server_id,enabled,created) VALUES('` + pids[0] + `','ms_old',1,1),('` + pids[1] + `','ms_old',0,1)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	db.Close()
	st, err = store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e, err := New(Config{DataDir: dir, RunDir: filepath.Join(dir, "run"), UID: os.Getuid(), GID: os.Getgid()}, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	s, err := st.McpServer("ms_old")
	if err != nil {
		t.Fatal(err)
	}
	if s.ProjectID != "" || s.GlobalOn {
		t.Fatalf("migrated: project_id %q, global_on %v (want global and off)", s.ProjectID, s.GlobalOn)
	}
	used := func() (out []bool) {
		for _, pid := range pids {
			out = append(out, e.mcpUsedIn(pid, s))
		}
		return out
	}
	if got := used(); !got[0] || got[1] || got[2] {
		t.Errorf("after the migration: %v (want only the attached project)", got)
	}
	if atts, _ := st.McpAttachments(""); len(atts) != 2 {
		t.Errorf("rows: %+v", atts)
	}
	_ = st.SetMcpGlobalOn(s.ID, true)
	s, _ = st.McpServer("ms_old")
	if got := used(); !got[0] || got[1] || !got[2] {
		t.Errorf("on for every project: %v (the one switched off stays off)", got)
	}
}

// Review fixes: switching a server on everywhere stores the starting policies then (not at
// a project's first read); a refused PATCH doesn't flip the switch; a project deleted while
// its server is being added leaves none behind; by name, a project's own server wins over a
// global one.
func TestMcpScopeReviewFixes(t *testing.T) {
	m := newMcpEnv(t)
	v := m.addGlobal(t, newFakeMCP(t), "Tracker", false)
	p2, _ := m.project(t, "second", "open")
	if pol, _ := m.e.st.McpPolicies(p2.ID, v.ID); len(pol) != 0 {
		t.Fatal("policies before the server is on")
	}
	if _, err := m.e.PatchMcpServer(context.Background(), v.ID, McpServerPatch{GlobalOn: bptr(true)}); err != nil {
		t.Fatal(err)
	}
	if pol, _ := m.e.st.McpPolicies(p2.ID, v.ID); len(pol) != 3 {
		t.Errorf("switched on everywhere: %d starting policies stored, want 3", len(pol))
	}
	if _, err := m.e.PatchMcpServer(context.Background(), v.ID, McpServerPatch{GlobalOn: bptr(false), URL: strPtr("http://not-https.example")}); err == nil {
		t.Fatal("a bad address was accepted")
	}
	if s, _ := m.e.st.McpServer(v.ID); !s.GlobalOn {
		t.Error("a refused change switched it off anyway")
	}
	if err := m.e.st.CreateMcpServer(&store.McpServer{Name: "x", Slug: "x", URL: "https://x.example/mcp", Auth: "none", Status: "new", ProjectID: "pj_gone"}); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a server for a project that's gone: %v", err)
	}
	f := newFakeMCP(t)
	f.key = "canary-key-123456"
	own, err := m.e.AddMcpServer(context.Background(), McpServerReq{Name: "Tracker", URL: f.url(), Auth: "header", Scope: "project:" + m.p.ID,
		Header: &McpHeaderAuth{Scheme: "bearer", Value: f.key}})
	if err != nil {
		t.Fatal(err)
	}
	if ps, err := m.e.findProjectServer(m.p.ID, "TRACKER"); err != nil || ps.srv.ID != own.ID {
		t.Errorf("by name, its own first: %v %v", ps, err)
	}
	if ps, err := m.e.findProjectServer(m.p.ID, v.Slug); err != nil || ps.srv.ID != v.ID {
		t.Errorf("by slug: %v %v", ps, err)
	}
}
