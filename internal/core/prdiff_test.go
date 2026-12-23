package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// diffHost adds the files' patches and the conversation to the preview's fake GitHub.
type diffHost struct {
	previewHost
	files    string // the files list's answer ("" fails it)
	posted   []string
	comments []string
}

func diffFixture(t *testing.T, d *diffHost) (*Engine, *store.Project) {
	e, p := previewFixture(t, &d.previewHost)
	rest := d.handler(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/me/app/pulls/9/files":
			if d.files == "" {
				w.WriteHeader(500)
				return
			}
			_, _ = io.WriteString(w, d.files)
		case "/repos/me/app/issues/9/comments":
			if r.Method == "POST" {
				var in struct{ Body string }
				_ = json.NewDecoder(r.Body).Decode(&in)
				d.posted = append(d.posted, in.Body)
				w.WriteHeader(201)
				_, _ = io.WriteString(w, `{"id":7}`)
				return
			}
			_, _ = io.WriteString(w, "["+strings.Join(d.comments, ",")+"]")
		default:
			rest.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(SetGitHubAPIForTest(srv.URL))
	return e, p
}

// The diff names each file's patch, or why there is none; the preview, which the apps poll,
// carries no patches.
func TestPullDiff(t *testing.T) {
	big, _ := json.Marshal("@@ -1 +1 @@\n+" + strings.Repeat("x", maxPatch))
	d := &diffHost{previewHost: previewHost{head: "abc123", checks: "passing", mergeable: "clean", review: "APPROVED"}, files: `[
		{"filename":"a.go","status":"modified","additions":1,"deletions":1,"patch":"@@ -1 +1 @@\n-x\n+y"},
		{"filename":"new.go","previous_filename":"old.go","status":"renamed"},
		{"filename":"logo.png","status":"added"},
		{"filename":"lock.json","status":"modified","additions":9000,"deletions":2},
		{"filename":"huge.go","status":"modified","additions":1,"patch":` + string(big) + `}]`}
	e, p := diffFixture(t, d)
	got, err := e.PullDiff(context.Background(), p.ID, "app", 9, false)
	if err != nil {
		t.Fatal(err)
	}
	var omitted []string
	for _, f := range got.Files {
		omitted = append(omitted, f.Omitted)
	}
	if got.HeadSHA != "abc123" || fmt.Sprint(omitted) != "[ renamed binary large large]" || got.Files[0].Patch != "@@ -1 +1 @@\n-x\n+y" || got.Files[1].OldPath != "old.go" {
		t.Fatalf("diff: %q %+v", omitted, got.Files[:4])
	}
	pv, err := e.PullPreview(context.Background(), p.ID, "app", 9, false)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(pv); strings.Contains(string(b), "@@ -1") {
		t.Errorf("the preview carries patches: %s", b)
	}

	d.files = ""
	if got, err = e.PullDiff(context.Background(), p.ID, "app", 9, true); err != nil || got.Note == "" || len(got.Files) != 0 {
		t.Errorf("files that can't be read: %v %+v", err, got)
	}
	d.files = `[{"filename":"a.go","status":"modified","patch":"@@ -1 +1 @@"}]`
	// (the 30 s poll must not repeat a read that keeps failing; Try again does)
	if got, err = e.PullDiff(context.Background(), p.ID, "app", 9, false); err != nil || got.Note == "" {
		t.Errorf("a failed read was repeated at once: %v %+v", err, got)
	}
	if got, err = e.PullDiff(context.Background(), p.ID, "app", 9, true); err != nil || got.Note != "" || len(got.Files) != 1 {
		t.Errorf("read again: %v %+v", err, got)
	}
}

func TestPreviewsKeptAreFew(t *testing.T) {
	for i := 0; i < prPreviewsMax+5; i++ {
		k := fmt.Sprintf("cap/app/%d", i)
		prPreviews.Store(k, prPreviewEntry{p: &PullPreview{}, at: time.Now().Add(time.Duration(i) * time.Second)})
		t.Cleanup(func() { prPreviews.Delete(k) })
	}
	prunePreviews()
	n := 0
	prPreviews.Range(func(_, _ any) bool { n++; return true })
	_, first := prPreviews.Load("cap/app/0")
	_, last := prPreviews.Load(fmt.Sprintf("cap/app/%d", prPreviewsMax+4))
	if n != prPreviewsMax || first || !last {
		t.Errorf("%d kept, the oldest %v, the newest %v", n, first, last)
	}
}

func TestGitLabMergeCommand(t *testing.T) {
	for body, want := range map[string]bool{"/merge": true, "Looks good\n /MERGE now": true, "run /merge later": false, "/merged/file.go is odd": false, "/assign me": false} {
		if gitlabMergeCommand.MatchString(body) != want {
			t.Errorf("%q: want %v", body, want)
		}
	}
}

func TestPullPatchesTotal(t *testing.T) {
	p := &PullPreview{}
	for i := 0; i < 10; i++ {
		p.Files = append(p.Files, PRFile{patch: strings.Repeat("x", maxPatch)})
	}
	p.filesRead(nil)
	kept := 0
	for _, f := range p.Files {
		kept += len(f.patch)
		if (f.patch == "") != f.tooLarge {
			t.Errorf("a patch let go must say so")
		}
	}
	if kept != prPatchesMax {
		t.Errorf("kept %d bytes", kept)
	}
}

// A comment goes to the host once, as the connection's account, and the next preview (from
// the cache a moment ago) reads the conversation again.
func TestCommentPull(t *testing.T) {
	d := &diffHost{previewHost: previewHost{head: "abc123", checks: "passing", mergeable: "clean", review: "APPROVED"}, files: "[]",
		comments: []string{`{"body":"When does it ship?","created_at":"2026-12-20T09:00:00Z","user":{"login":"ann"}}`, `{"body":"bye","user":null}`}}
	e, p := diffFixture(t, d)
	ctx := context.Background()
	pv, err := e.PullPreview(ctx, p.ID, "app", 9, false)
	if err != nil || len(pv.Comments) != 2 || pv.Comments[0].Author != "ann" || pv.Comments[1].Author != "ghost" || pv.CommentAs != "me" {
		t.Fatalf("conversation: %v %+v", err, pv)
	}
	c, err := e.CommentPull(ctx, p.ID, "app", 9, "  Monday.\n")
	if err != nil || c.Author != "me" || len(d.posted) != 1 || d.posted[0] != "Monday." {
		t.Fatalf("comment: %v %+v %q", err, c, d.posted)
	}
	d.comments = append(d.comments, `{"body":"Monday.","user":{"login":"me"}}`)
	if pv, _ = e.PullPreview(ctx, p.ID, "app", 9, false); len(pv.Comments) != 3 {
		t.Errorf("the conversation after a comment: %+v", pv.Comments)
	}
	for _, body := range []string{" \n", strings.Repeat("é", prCommentMax+1)} {
		if _, err := e.CommentPull(ctx, p.ID, "app", 9, body); err == nil {
			t.Errorf("a comment of %d bytes was posted", len(body))
		}
	}
	if _, err := e.CommentPull(ctx, p.ID, "app", 10, "hi"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a request no chat opened: %v", err)
	}
	if len(d.posted) != 1 {
		t.Errorf("posted: %q", d.posted)
	}
}

func TestCommentAs(t *testing.T) {
	for _, c := range []struct{ kind, secret, want string }{
		{"github", `{"app_id":1,"slug":"harbor-agents"}`, "harbor-agents[bot]"},
		{"github", `{"auth":"pat","token":"x"}`, "ann"},
		{"gitlab", `{"token":"x"}`, "ann"},
	} {
		if got := commentAs(&store.Connection{Kind: c.kind, Account: "ann", Secret: json.RawMessage(c.secret)}); got != c.want {
			t.Errorf("%s %s: %s", c.kind, c.secret, got)
		}
	}
}

// GitLab: renames, collapsed files, plain notes as the conversation, and a comment as a note.
func TestGitLabDiffAndComment(t *testing.T) {
	var posted string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.EscapedPath()
		switch {
		case r.Method == "POST" && strings.HasSuffix(p, "/projects/g%2Fapp/merge_requests/4/notes"):
			b, _ := io.ReadAll(r.Body)
			posted = string(b)
			w.WriteHeader(201)
			_, _ = io.WriteString(w, `{"id":1}`)
		case strings.HasSuffix(p, "/merge_requests/4"):
			_, _ = io.WriteString(w, `{"iid":4,"state":"opened","sha":"def","updated_at":"u"}`)
		case strings.HasSuffix(p, "/diffs"):
			_, _ = io.WriteString(w, `[{"old_path":"a.go","new_path":"b.go","renamed_file":true,"diff":""},{"old_path":"c","new_path":"c","diff":"","collapsed":true},{"old_path":"d","new_path":"d","diff":"@@ -1 +1 @@\n-x\n+y\n"}]`)
		case strings.HasSuffix(p, "/discussions"):
			_, _ = io.WriteString(w, `[{"notes":[{"body":"Ship it?","resolvable":false,"author":{"username":"ann"}}]},{"notes":[{"body":"fix","resolvable":true,"author":{"username":"ann"}}]},{"notes":[{"body":"assigned","system":true}]}]`)
		default:
			_, _ = io.WriteString(w, `[]`)
		}
	}))
	defer srv.Close()
	old := gitHostClient
	gitHostClient = srv.Client()
	defer func() { gitHostClient = old }()
	e := newTestEngine(t)
	u, _ := url.Parse(srv.URL)
	conn := &store.Connection{Kind: "gitlab", Name: "GitLab", BaseURL: "https://" + u.Host, Account: "ann", Secret: json.RawMessage(`{"token":"glpat"}`)}
	if err := e.st.PutConnection(conn); err != nil {
		t.Fatal(err)
	}
	p := &store.Project{Name: "demo", Advisor: advisorOff, Repos: []store.Repo{{Name: "app", URL: conn.BaseURL + "/g/app.git", Conn: conn.ID}}}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	th := &store.Thread{ProjectID: p.ID, Kind: "sub", Branch: "sb/a"}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	if err := e.st.PutPullRequest(&store.PullRequest{ThreadID: th.ID, Repo: "app", ProjectID: p.ID, Kind: "merge_request", Number: 4}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	d, err := e.PullDiff(ctx, p.ID, "app", 4, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Files) != 3 || d.Files[0].OldPath != "a.go" || d.Files[0].Omitted != "renamed" || d.Files[1].Omitted != "large" || d.Files[2].Patch == "" {
		t.Errorf("diff: %+v", d.Files)
	}
	pv, err := e.PullPreview(ctx, p.ID, "app", 4, false)
	if err != nil || len(pv.Comments) != 1 || pv.Comments[0].Body != "Ship it?" || len(pv.Threads) != 1 {
		t.Errorf("conversation: %v %+v", err, pv)
	}
	if _, err := e.CommentPull(ctx, p.ID, "app", 4, "Yes"); err != nil || posted != `{"body":"Yes"}` {
		t.Errorf("note: %v %s", err, posted)
	}
}
