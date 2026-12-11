package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

const shaA = "1111111111111111111111111111111111111111"
const shaB = "2222222222222222222222222222222222222222"

type reviewFix struct {
	e                   *Engine
	p                   *store.Project
	lead, helper, other *store.Thread
}

// A project with a coordinator, one of its helpers (with a branch) and another chat.
func reviewFixture(t *testing.T) *reviewFix {
	t.Helper()
	e := newTestEngine(t)
	p := &store.Project{Name: "p", Repos: []store.Repo{{Name: "app"}, {Name: "web"}}}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	f := &reviewFix{e: e, p: p}
	f.lead = &store.Thread{ProjectID: p.ID, Kind: "orchestrator", Title: "lead", Status: "idle"}
	if err := e.st.CreateThread(f.lead); err != nil {
		t.Fatal(err)
	}
	f.helper = &store.Thread{ProjectID: p.ID, ParentID: f.lead.ID, Kind: "sub", Role: "backend", Status: "idle"}
	if err := e.st.CreateThread(f.helper); err != nil {
		t.Fatal(err)
	}
	_ = e.st.SetThreadField(f.helper.ID, "branch", "sb/"+f.helper.ID)
	f.helper, _ = e.st.Thread(f.helper.ID)
	f.other = &store.Thread{ProjectID: p.ID, ParentID: f.lead.ID, Kind: "sub", Role: "tester", Status: "idle"}
	if err := e.st.CreateThread(f.other); err != nil {
		t.Fatal(err)
	}
	_ = e.st.SetThreadField(f.other.ID, "branch", "sb/"+f.other.ID)
	f.other, _ = e.st.Thread(f.other.ID)
	return f
}

func in(path string, start, end int, snippet, body string) ReviewInput {
	return ReviewInput{Repo: "app", Path: path, Side: "new", LineStart: start, LineEnd: end, Commit: shaA, Snippet: snippet, Body: body}
}

func takeAll(t *testing.T, e *Engine, threadID string) []store.Mail {
	t.Helper()
	ms, err := e.st.TakeMail(threadID, 50, true)
	if err != nil {
		t.Fatal(err)
	}
	return ms
}

func TestReviewInputValidation(t *testing.T) {
	f := reviewFixture(t)
	ok := in("api/server.go", 10, 12, "a\nb\nc", "Rename this")
	for name, mut := range map[string]func(*ReviewInput){
		"unknown repo":  func(r *ReviewInput) { r.Repo = "nope" },
		"empty path":    func(r *ReviewInput) { r.Path = "" },
		"long path":     func(r *ReviewInput) { r.Path = strings.Repeat("a", maxReviewPath+1) },
		"control path":  func(r *ReviewInput) { r.Path = "a\nb.go" },
		"absolute path": func(r *ReviewInput) { r.Path = "/etc/passwd" },
		"side":          func(r *ReviewInput) { r.Side = "both" },
		"line zero":     func(r *ReviewInput) { r.LineStart = 0 },
		"reversed":      func(r *ReviewInput) { r.LineStart, r.LineEnd = 12, 10 },
		"huge line":     func(r *ReviewInput) { r.LineStart, r.LineEnd = maxReviewLine+1, maxReviewLine+1 },
		"long span":     func(r *ReviewInput) { r.LineEnd = r.LineStart + maxReviewSpan },
		"commit":        func(r *ReviewInput) { r.Commit = "HEAD" },
		"empty body":    func(r *ReviewInput) { r.Body = "  \n" },
		"body 16 KB":    func(r *ReviewInput) { r.Body = strings.Repeat("x", maxReviewBody+1) },
		"snippet":       func(r *ReviewInput) { r.Snippet = strings.Repeat("x", maxReviewSnippet+1) },
		"no code":       func(r *ReviewInput) { r.Snippet = "" },
	} {
		bad := ok
		mut(&bad)
		if _, err := f.e.AddReviewDraft(f.helper.ID, bad); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := f.e.AddReviewDraft(f.helper.ID, ok); err != nil {
		t.Fatal(err)
	}
	edge := ok
	edge.Body = strings.Repeat("x", maxReviewBody)
	if _, err := f.e.AddReviewDraft(f.helper.ID, edge); err != nil {
		t.Fatalf("a 16 KB comment: %v", err)
	}
}

func TestReviewDraftsSendAsOneUserMessage(t *testing.T) {
	f := reviewFixture(t)
	e := f.e
	d1, err := e.AddReviewDraft(f.helper.ID, in("api/server.go", 41, 42, "func Serve() {\n\tlisten()", "Call it Start, and handle the error."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.AddReviewDraft(f.helper.ID, ReviewInput{Repo: "web", Path: "src/App.tsx", Side: "old", LineStart: 7, LineEnd: 7, Commit: shaA,
		Snippet: "const x = 1 // ```", Body: "Why was this removed?"}); err != nil {
		t.Fatal(err)
	}
	if err := e.EditReviewDraft(f.helper.ID, d1.ID, "Call it Start, and return the error."); err != nil {
		t.Fatal(err)
	}
	if err := e.EditReviewDraft(f.other.ID, d1.ID, "x"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("another chat edited the draft: %v", err)
	}
	// nothing reached the agent yet
	if n, _ := e.st.PendingMail(f.helper.ID); n != 0 {
		t.Fatalf("drafts were delivered: %d", n)
	}

	id, cs, err := e.SendReview(f.helper.ID, "Nice start. A few things:", store.Grant{Push: true},
		[]ReviewInput{in("README.md", 3, 3, "Hello", "Typo: hello")}, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 3 || !strings.HasPrefix(id, "rv_") {
		t.Fatalf("sent %d comments, review %q", len(cs), id)
	}
	for _, c := range cs {
		if c.State != store.ReviewOpen || c.ReviewID != id {
			t.Fatalf("comment after send: %+v", c)
		}
	}
	if n, _ := e.st.CountReviewDrafts(f.helper.ID); n != 0 {
		t.Fatalf("%d drafts left", n)
	}

	// one message, in the user's own words, with the grant they gave
	ms := takeAll(t, e, f.helper.ID)
	if len(ms) != 1 || ms[0].FromThread != "user" || ms[0].Kind != "user" {
		t.Fatalf("mail: %+v", ms)
	}
	g, err := e.st.ConfirmMail(f.helper.ID, []int64{ms[0].ID})
	if err != nil || !g.Push || !g.User {
		t.Fatalf("the review's turn: %+v %v", g, err)
	}
	body := ms[0].Body
	for _, want := range []string{
		"Code review", "left 3 comments", "Nice start. A few things:",
		"`api/server.go`, lines 41-42 (comment " + cs[0].ID + ")", "```go\nfunc Serve() {\n\tlisten()\n```", "Call it Start, and return the error.",
		"`src/App.tsx`, line 7 of the base (removed by your changes)", "````tsx\nconst x = 1 // ```\n````", // a fence the snippet can't close
		"`README.md`, line 3", "Typo: hello",
		"Address each comment and commit, and reply per comment with what you did; ask if something is unclear.",
		"switchboard_review_reply(comment_id, text, resolved)",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the delivered review lacks %q:\n%s", want, body)
		}
	}

	// the transcript shows it as a review (structured), not the text the agent reads
	evs, _ := e.st.RecentEvents(f.helper.ID, []string{"user_message"}, 5)
	if len(evs) != 1 {
		t.Fatalf("events: %d", len(evs))
	}
	var p struct {
		Text   string `json:"text"`
		Review struct {
			ID       string           `json:"id"`
			Comments []map[string]any `json:"comments"`
		} `json:"review"`
	}
	_ = json.Unmarshal(evs[0].Payload, &p)
	if p.Text != "Nice start. A few things:" || p.Review.ID != id || len(p.Review.Comments) != 3 || p.Review.Comments[0]["path"] != "api/server.go" {
		t.Fatalf("event: %s", evs[0].Payload)
	}

	// the coordinator hears one line, not the code
	// (the review starts the agent, which has no model in this test: on a busy machine its
	// "couldn't run" notice can reach the coordinator first; it isn't what is checked here)
	var lm []store.Mail
	for _, m := range takeAll(t, e, f.lead.ID) {
		if m.Kind != "system" || !strings.Contains(m.Body, "couldn't run") {
			lm = append(lm, m)
		}
	}
	if len(lm) != 1 || lm[0].Kind != store.NoteMail { // (with its next turn: it isn't woken for it)
		t.Fatalf("coordinator mail: %+v", lm)
	}
	sum := lm[0].Body
	if !strings.Contains(sum, "sent 3 review comments to your agent "+f.helper.ID+" (backend) on `api/server.go`, `src/App.tsx`, `README.md`") ||
		strings.Contains(sum, "Serve") || strings.Contains(sum, "Typo") || strings.Contains(sum, "\n") {
		t.Fatalf("relay summary: %q", sum)
	}
	if g, _ := e.st.ConfirmMail(f.lead.ID, []int64{lm[0].ID}); g.Push || g.User {
		t.Fatalf("the relay carried the user's permission: %+v", g)
	}
	if rel, _ := e.st.RecentEvents(f.helper.ID, []string{"relayed"}, 5); len(rel) != 0 { // (no line in the helper's chat)
		t.Fatalf("relayed events: %d", len(rel))
	}
}

func TestReviewLimits(t *testing.T) {
	f := reviewFixture(t)
	many := make([]ReviewInput, maxReviewComments+1)
	for i := range many {
		many[i] = in("a.go", i+1, i+1, "x", "fix")
	}
	if _, _, err := f.e.SendReview(f.helper.ID, "", store.Grant{}, many, false); err == nil {
		t.Fatal("51 comments sent")
	}
	if _, _, err := f.e.SendReview(f.helper.ID, "", store.Grant{}, nil, true); err == nil {
		t.Fatal("an empty review sent")
	}
	if _, _, err := f.e.SendReview(f.helper.ID, strings.Repeat("x", maxReviewBody+1), store.Grant{}, many[:1], false); err == nil {
		t.Fatal("an overall message over 16 KB sent")
	}
	for i := 0; i < maxReviewComments; i++ {
		if _, err := f.e.AddReviewDraft(f.helper.ID, many[i]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.e.AddReviewDraft(f.helper.ID, many[0]); err == nil {
		t.Fatal("a 51st draft saved")
	}
	if _, _, err := f.e.SendReview(f.helper.ID, "", store.Grant{}, many[:1], true); err == nil {
		t.Fatal("50 drafts and one more sent")
	}
	if n, _ := f.e.st.CountReviewDrafts(f.helper.ID); n != maxReviewComments {
		t.Fatalf("a refused review changed the drafts: %d", n)
	}
	if n, err := f.e.DiscardReview(f.helper.ID); err != nil || n != maxReviewComments {
		t.Fatalf("discard: %d %v", n, err)
	}
	if n, _ := f.e.st.PendingMail(f.helper.ID); n != 0 {
		t.Fatalf("a refused review was delivered")
	}
}

func TestReviewReplyTool(t *testing.T) {
	f := reviewFixture(t)
	e := f.e
	// offered to every chat that can be reviewed: not to a coordinator, which has no branch
	for _, th := range []*store.Thread{f.lead, f.helper} {
		found := false
		for _, d := range e.toolsFor(th) {
			found = found || d.Name == "review_reply"
		}
		if found != !leanChat(th) {
			t.Fatalf("review_reply offered to %s: %v", th.Kind, found)
		}
	}
	_, cs, err := e.SendReview(f.helper.ID, "", store.Grant{}, []ReviewInput{in("a.go", 3, 3, "x := 1", "Why 1?"), in("b.go", 5, 6, "y\nz", "Drop this")}, false)
	if err != nil {
		t.Fatal(err)
	}
	draft, _ := e.AddReviewDraft(f.helper.ID, in("c.go", 1, 1, "p", "later"))
	// (one blank line has no code to keep: that's fine)
	if _, err := e.AddReviewDraft(f.helper.ID, in("c.go", 2, 2, "", "blank line")); err != nil {
		t.Fatalf("a comment on a blank line: %v", err)
	}

	out, err := tool(t, e, f.helper, "review_reply", map[string]any{"comment_id": cs[0].ID, "text": "It's the default; documented it in a comment."})
	if err != nil || !strings.Contains(out, "stays open") {
		t.Fatalf("reply: %q %v", out, err)
	}
	out, err = tool(t, e, f.helper, "review_reply", map[string]any{"comment_id": cs[1].ID, "text": "Removed in 3f2a1b0.", "resolved": "true"})
	if err != nil || !strings.Contains(out, "resolved") {
		t.Fatalf("reply resolved: %q %v", out, err)
	}
	for name, args := range map[string]map[string]any{
		"another chat's comment": {"comment_id": cs[0].ID, "text": "hi"},
	} {
		if _, err := tool(t, e, f.other, "review_reply", args); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
	for name, args := range map[string]map[string]any{
		"a draft":       {"comment_id": draft.ID, "text": "hi"},
		"no comment":    {"comment_id": "rc_nope", "text": "hi"},
		"empty text":    {"comment_id": cs[0].ID, "text": " "},
		"text too long": {"comment_id": cs[0].ID, "text": strings.Repeat("x", maxReviewBody+1)},
	} {
		if _, err := tool(t, e, f.helper, "review_reply", args); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
	got, _ := e.ReviewComments(f.helper.ID)
	states := map[string]string{}
	for _, c := range got {
		states[c.ID] = c.State
		if c.ID == cs[0].ID && (len(c.Replies) != 1 || c.Replies[0].Author != "agent" || !strings.Contains(c.Replies[0].Body, "default")) {
			t.Fatalf("thread: %+v", c.Replies)
		}
	}
	if states[cs[0].ID] != store.ReviewReplied || states[cs[1].ID] != store.ReviewResolved || states[draft.ID] != store.ReviewDraft {
		t.Fatalf("states: %v", states)
	}
	evs, _ := e.st.RecentEvents(f.helper.ID, []string{"review_reply"}, 5)
	if len(evs) != 2 || !strings.Contains(string(evs[1].Payload), `"resolved":true`) || !strings.Contains(string(evs[1].Payload), `"path":"b.go"`) {
		t.Fatalf("reply events: %d %s", len(evs), evs[len(evs)-1].Payload)
	}

	// the user resolves, reopens and answers in the thread
	if err := e.SetReviewState(f.helper.ID, cs[0].ID, "resolved"); err != nil {
		t.Fatal(err)
	}
	if err := e.SetReviewState(f.helper.ID, draft.ID, "resolved"); err == nil {
		t.Fatal("resolved a draft")
	}
	if err := e.SetReviewState(f.helper.ID, cs[0].ID, "outdated"); err == nil {
		t.Fatal("set any state")
	}
	takeAll(t, e, f.helper.ID) // (the review)
	takeAll(t, e, f.lead.ID)
	if _, err := e.ReplyToReviewComment(f.helper.ID, cs[0].ID, "Rather make it a constant.", store.Grant{}); err != nil {
		t.Fatal(err)
	}
	c, _ := e.st.ReviewComment(cs[0].ID)
	if c.State != store.ReviewOpen || len(c.Replies) != 2 || c.Replies[1].Author != "user" {
		t.Fatalf("after the user's reply: %+v", c)
	}
	ms := takeAll(t, e, f.helper.ID)
	if len(ms) != 1 || ms[0].Kind != "user" || !strings.Contains(ms[0].Body, "Reply on my review comment "+cs[0].ID) ||
		!strings.Contains(ms[0].Body, "> Why 1?") || !strings.Contains(ms[0].Body, "Rather make it a constant.") ||
		!strings.Contains(ms[0].Body, "switchboard_review_reply") {
		t.Fatalf("reply mail: %+v", ms)
	}
	// The relay is the note from the helper's chat (its id as the FromThread). A background
	// fail() can also deliver its "couldn't run" notice to the lead around the drain: a system
	// note from no chat, whenever it lands — not the relay, so not counted.
	var lm []store.Mail
	for _, m := range takeAll(t, e, f.lead.ID) {
		if m.Kind == store.NoteMail && m.FromThread == f.helper.ID {
			lm = append(lm, m)
		}
	}
	if len(lm) != 1 || !strings.Contains(lm[0].Body, "replied on a review comment") || strings.Contains(lm[0].Body, "constant") {
		t.Fatalf("reply relay: %+v", lm)
	}
}

// addedFile is the diff of a file new on the branch: every line added.
func addedFile(lines ...string) string {
	p := fmt.Sprintf("@@ -0,0 +1,%d @@\n", len(lines))
	for _, l := range lines {
		p += "+" + l + "\n"
	}
	return strings.TrimSuffix(p, "\n")
}

func sidesOf(patch string) *[2]map[int]string {
	o, n := patchSides(patch)
	return &[2]map[int]string{o, n}
}

func TestLineMapsFollowGit(t *testing.T) {
	// whole hunks, as git prints them: their lines may look like file headers
	m := parseLineMap(strings.Split("diff --git a/x.go b/x.go\n--- a/x.go\n+++ b/x.go\n@@ -0,0 +1,4 @@\n+a\n++++ b\n+c\n+d\n"+
		"@@ -2 +6 @@\n--- x\n+y\n\\ No newline at end of file\n@@ -8,2 +11,0 @@\n--- x\n-\n"+
		"--- \"a/we\\tird.go\"\n+++ \"b/we\\tird.go\"\n@@ -1 +1 @@\n-x\n+y\n--- a/sp ace.go\t\n+++ b/sp ace.go\t\n@@ -3 +3 @@\n-x\n+y", "\n"))
	if len(m) != 3 || len(m["x.go"]) != 3 || m["x.go"][0] != (lineHunk{0, 0, 1, 4}) || m["x.go"][1] != (lineHunk{2, 1, 6, 1}) || m["x.go"][2] != (lineHunk{8, 2, 11, 0}) ||
		len(m["we\tird.go"]) != 1 || len(m["sp ace.go"]) != 1 {
		t.Fatalf("parsed: %#v", m)
	}
	for _, c := range []struct {
		start, end, ws, we int
		ok                 bool
	}{
		{1, 1, 5, 5, true},     // four lines inserted above
		{2, 2, 0, 0, false},    // the line itself changed
		{3, 7, 7, 11, true},    // between the changes
		{7, 8, 0, 0, false},    // runs into a removal
		{10, 12, 12, 14, true}, // below everything: +4, -2
	} {
		s, e, ok := mapLines(m["x.go"], c.start, c.end)
		if ok != c.ok || (ok && (s != c.ws || e != c.we)) {
			t.Errorf("lines %d-%d: %d-%d %v", c.start, c.end, s, e, ok)
		}
	}
	// an insertion inside a range touches it; one right after it doesn't
	if _, _, ok := mapLines([]lineHunk{{3, 0, 4, 2}}, 2, 4); ok {
		t.Error("an insertion inside the range was ignored")
	}
	if s, e, ok := mapLines([]lineHunk{{4, 0, 5, 2}}, 2, 4); !ok || s != 2 || e != 4 {
		t.Errorf("an insertion below the range moved it: %d-%d %v", s, e, ok)
	}
}

// A comment on a "}" follows its own brace, by git's account of what moved, and is never
// matched to another "}" by text.
func TestReanchorFollowsGitNotText(t *testing.T) {
	v1 := []string{"func a() {", "\tx()", "}", "func b() {", "\ty()", "}"}
	c := &store.ReviewComment{Path: "x.go", Side: "new", LineStart: 3, LineEnd: 3, Commit: shaA, Snippet: "}"}
	// four lines inserted above: line 3 is now line 7
	v2 := append([]string{"package x", "", "import \"fmt\"", ""}, v1...)
	maps := map[string]map[string][]lineHunk{shaA: {"x.go": {{0, 0, 1, 4}}}}
	if s, e, res := reanchor(c, sidesOf(addedFile(v2...)), maps, shaB, false); res != reanchorMove || s != 7 || e != 7 {
		t.Fatalf("after an insertion above: %d-%d %v", s, e, res)
	}
	// a() deleted: its "}" is gone, even though b's "}" now sits on line 3
	v3 := v1[3:]
	maps = map[string]map[string][]lineHunk{shaA: {"x.go": {{1, 3, 0, 0}}}}
	if _, _, res := reanchor(c, sidesOf(addedFile(v3...)), maps, shaB, false); res != reanchorOutdated {
		t.Fatalf("a deleted brace matched another: %v", res)
	}
	// no line map for its commit: outdated (kept only while the diff is cut short)
	if _, _, res := reanchor(c, sidesOf(addedFile(v2...)), nil, shaB, false); res != reanchorOutdated {
		t.Fatalf("without a line map: %v", res)
	}
	if _, _, res := reanchor(c, sidesOf(""), nil, shaB, true); res != reanchorKeep {
		t.Fatalf("a cut-short diff decided: %v", res)
	}
	// mapped, but the code isn't there (whitespace-only changes git would show are covered by
	// the map; this is a map that disagrees with the diff): outdated, not moved
	maps = map[string]map[string][]lineHunk{shaA: {"x.go": {{0, 0, 1, 1}}}}
	if _, _, res := reanchor(c, sidesOf(addedFile(v2...)), maps, shaB, false); res != reanchorOutdated {
		t.Fatalf("an unconfirmed mapping: %v", res)
	}
	// at the tip already: confirmed in place
	at := *c
	at.Commit = shaB
	if s, _, res := reanchor(&at, sidesOf(addedFile(v1...)), nil, shaB, false); res != reanchorMove || s != 3 {
		t.Fatalf("in place: %d %v", s, res)
	}
	// the old side (the base) is confirmed in place
	o := &store.ReviewComment{Path: "x.go", Side: "old", LineStart: 2, LineEnd: 2, Commit: shaA, Snippet: "func Old() {}"}
	patch := "@@ -1,3 +1,4 @@\n package a\n-func Old() {}\n+func New() {\n+\treturn\n+}\n "
	if s, _, res := reanchor(o, sidesOf(patch), nil, shaB, false); res != reanchorMove || s != 2 {
		t.Fatalf("old side: %d %v", s, res)
	}
	if _, _, res := reanchor(o, sidesOf("@@ -1,2 +1,2 @@\n package a\n-func Older() {}\n+x"), nil, shaB, false); res != reanchorOutdated {
		t.Fatalf("old side changed: %v", res)
	}
}

func TestReanchorReviewsOnTheChatsDiff(t *testing.T) {
	f := reviewFixture(t)
	e := f.e
	_, cs, err := e.SendReview(f.helper.ID, "", store.Grant{}, []ReviewInput{
		in("a.go", 2, 3, "func New() {\n\treturn", "moves"),
		in("a.go", 1, 1, "package a", "changes"),
		in("gone.go", 1, 1, "x", "file reverted"),
		{Repo: "web", Path: "w.ts", Side: "new", LineStart: 1, LineEnd: 1, Commit: shaA, Snippet: "w", Body: "other repo"},
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	now := addedFile("package b", "// one", "// two", "func New() {", "\treturn", "}")
	changed := []RepoChanges{
		{Repo: "app", Head: shaB, Files: []FileChange{{Path: "a.go", Patch: now}},
			lineMaps: map[string]map[string][]lineHunk{shaA: {"a.go": {{1, 1, 1, 3}}, "gone.go": {{1, 1, 0, 0}}}}},
		{Repo: "web", Error: "Couldn't read the changes."}, // nothing decided from it
	}
	e.reanchorReviews(f.helper.ID, changed)
	got := map[string]store.ReviewComment{}
	all, _ := e.ReviewComments(f.helper.ID)
	for _, c := range all {
		got[c.ID] = c
	}
	if c := got[cs[0].ID]; c.Outdated || c.LineStart != 4 || c.LineEnd != 5 || c.Commit != shaB {
		t.Fatalf("moved comment: %+v", c)
	}
	if c := got[cs[1].ID]; !c.Outdated || c.LineStart != 1 || c.Commit != shaA {
		t.Fatalf("changed line: %+v", c)
	}
	if c := got[cs[2].ID]; !c.Outdated {
		t.Fatalf("comment on a file no longer changed: %+v", c)
	}
	if c := got[cs[3].ID]; c.Outdated || c.Commit != shaA {
		t.Fatalf("comment in an unreadable repo: %+v", c)
	}
	// a diff cut short decides nothing about what it may have cut
	e.reanchorReviews(f.helper.ID, []RepoChanges{{Repo: "web", Head: shaB, Truncated: true}})
	if c, _ := e.st.ReviewComment(cs[3].ID); c.Outdated {
		t.Fatal("outdated by a truncated diff")
	}
	// outdated stays outdated, even when the code comes back
	e.reanchorReviews(f.helper.ID, []RepoChanges{{Repo: "app", Head: shaA, Files: []FileChange{{Path: "gone.go", Patch: "@@ -0,0 +1 @@\n+x"}}}})
	if c, _ := e.st.ReviewComment(cs[2].ID); !c.Outdated {
		t.Fatal("an outdated comment came back")
	}
}

// The same patch reads the same in the app (DiffModel::parse) and here: shared fixture.
func TestPatchSidesMatchesTheAppsFixture(t *testing.T) {
	raw, err := os.ReadFile("testdata/diff-lines.json")
	if err != nil {
		t.Fatal(err)
	}
	var fx struct {
		Patch string   `json:"patch"`
		Rows  [][3]any `json:"rows"` // [old, new, text] for each code line
	}
	if err := json.Unmarshal(raw, &fx); err != nil {
		t.Fatal(err)
	}
	old, new := patchSides(fx.Patch)
	n := 0
	for _, r := range fx.Rows {
		o, nw, text := int(r[0].(float64)), int(r[1].(float64)), r[2].(string)
		if o > 0 && old[o] != text || nw > 0 && new[nw] != text {
			t.Errorf("row %v: old %q new %q", r, old[o], new[nw])
		}
		if o > 0 {
			n++
		}
		if nw > 0 {
			n++
		}
	}
	if n != len(old)+len(new) {
		t.Errorf("the fixture has %d side lines, patchSides %d", n, len(old)+len(new))
	}
}

// The agent has a bounded say on one comment; a draft whose code changed is flagged when sent.
func TestReviewReplyCapAndOutdatedDrafts(t *testing.T) {
	f := reviewFixture(t)
	e := f.e
	_, cs, err := e.SendReview(f.helper.ID, "", store.Grant{}, []ReviewInput{in("a.go", 1, 1, "x", "y")}, false)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxAgentReplies; i++ {
		if _, err := tool(t, e, f.helper, "review_reply", map[string]any{"comment_id": cs[0].ID, "text": "more"}); err != nil {
			t.Fatalf("reply %d: %v", i, err)
		}
	}
	if _, err := tool(t, e, f.helper, "review_reply", map[string]any{"comment_id": cs[0].ID, "text": "more"}); err == nil || !strings.Contains(err.Error(), "already replied") {
		t.Fatalf("reply over the cap: %v", err)
	}
	takeAll(t, e, f.helper.ID)
	d, _ := e.AddReviewDraft(f.helper.ID, in("b.go", 3, 3, "z", "still?"))
	if err := e.st.ReanchorReviews(nil, []string{d.ID}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.SendReview(f.helper.ID, "", store.Grant{}, nil, true); err != nil {
		t.Fatal(err)
	}
	ms := takeAll(t, e, f.helper.ID)
	if len(ms) != 1 || !strings.Contains(ms[0].Body, "Written on an earlier version") {
		t.Fatalf("an outdated draft went unflagged: %+v", ms)
	}
	// and a chat without a branch has nothing to review
	if _, err := e.AddReviewDraft(f.lead.ID, in("a.go", 1, 1, "x", "y")); err == nil {
		t.Fatal("reviewed the coordinator, which has no branch")
	}
}

func TestReviewGoesWithTheChat(t *testing.T) {
	f := reviewFixture(t)
	e := f.e
	_, cs, err := e.SendReview(f.helper.ID, "", store.Grant{}, []ReviewInput{in("a.go", 1, 1, "x", "y")}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tool(t, e, f.helper, "review_reply", map[string]any{"comment_id": cs[0].ID, "text": "done", "resolved": true}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.AddReviewDraft(f.helper.ID, in("a.go", 2, 2, "x", "draft")); err != nil {
		t.Fatal(err)
	}
	keep, _ := e.AddReviewDraft(f.other.ID, in("b.go", 1, 1, "x", "other chat"))
	if _, err := e.st.DeleteThreads([]string{f.helper.ID}); err != nil {
		t.Fatal(err)
	}
	if left, _ := e.st.ReviewComments(f.helper.ID); len(left) != 0 {
		t.Fatalf("comments outlived their chat: %d", len(left))
	}
	if _, err := e.st.ReviewComment(keep.ID); err != nil {
		t.Fatalf("another chat's comment went too: %v", err)
	}
	if _, err := e.st.DeleteProject(f.p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.ReviewComment(keep.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a comment outlived its project: %v", err)
	}
}
