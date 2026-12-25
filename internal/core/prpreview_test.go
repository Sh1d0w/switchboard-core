package core

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The description keeps its text, formatting and links; scripts, handlers, styles, frames and
// off-host media go; the host's media point at the server's proxy.
func TestSanitizeHostHTML(t *testing.T) {
	media := func(abs string) string {
		u, _ := url.Parse(abs)
		if _, ok := mediaOrigin("github", "me/app", u); !ok {
			return ""
		}
		return "/proxy?u=" + url.QueryEscape(abs)
	}
	in := `<h2 id="x" onclick="evil()">Summary</h2><a href="#x">top</a><p align="center" style="color:red">Hi <b>there</b> &amp; <a href="javascript:alert(1)">bad</a> <a href="https://example.com/x" target="_blank">ok</a></p>` +
		`<script>alert(1)</script><style>p{}</style><iframe src="https://evil"></iframe><svg><svg></svg><script>x</script></svg>` +
		`<img src="https://evil.example/t.png" alt="tracker"><img src="https://private-user-images.githubusercontent.com/1/a.png?jwt=x" alt="shot">` +
		`<video src="https://github.com/user-attachments/assets/abc"><source src="x"></video>` +
		`<input type="checkbox" checked onfocus="x"> done <a href="jav&#x61;script:alert(1)">enc</a><!-- c --> 1 < 2 <img/src=x onerror=alert(1)>` +
		`<p>after</p>`
	out := sanitizeHostHTML(in, nil, media)
	for _, bad := range []string{"onclick", "evil()", "style", "<script", "alert(1)", "iframe", "svg", "evil.example", "javascript", "onfocus", "target", "onerror", "<!--"} {
		if strings.Contains(strings.ToLower(out), bad) {
			t.Errorf("kept %q: %s", bad, out)
		}
	}
	for _, good := range []string{`<h2 id="user-content-x">Summary</h2>`, `<a href="#user-content-x">top</a>`, `<p align="center">`, `<b>there</b> &amp;`, `<a href="https://example.com/x">ok</a>`,
		`[tracker]`, `src="/proxy?u=https%3A%2F%2Fprivate-user-images.githubusercontent.com%2F1%2Fa.png%3Fjwt%3Dx"`,
		`<video src="/proxy?u=https%3A%2F%2Fgithub.com%2Fuser-attachments%2Fassets%2Fabc" controls="" preload="metadata">`,
		`<input type="checkbox" disabled="" checked="" />`, `1 &lt; 2`, `<p>after</p>`} {
		if !strings.Contains(out, good) {
			t.Errorf("missing %q in %s", good, out)
		}
	}
	// GitLab: lazily loaded images and relative links, against the project's page
	base, _ := url.Parse("https://gl.example/g/app/")
	gl := sanitizeHostHTML(`<a href="/g/app/-/issues/1">#1</a><img class="lazy" src="data:image/gif;base64,R0" data-src="/g/app/uploads/ab/s.png">`, base,
		func(abs string) string { return "/m?u=" + url.QueryEscape(abs) })
	if !strings.Contains(gl, `href="https://gl.example/g/app/-/issues/1"`) || !strings.Contains(gl, `src="/m?u=https%3A%2F%2Fgl.example%2Fg%2Fapp%2Fuploads%2Fab%2Fs.png"`) {
		t.Errorf("GitLab: %s", gl)
	}
}

// Media come only from the host's attachment origins, with the token only where it's needed.
func TestMediaOrigin(t *testing.T) {
	for _, c := range []struct {
		kind, base, u string
		auth, ok      bool
	}{
		{"github", "me/app", "https://github.com/user-attachments/assets/abc", true, true},
		{"github", "me/app", "https://github.com/me/app/assets/12/abc", true, true},
		{"github", "me/app", "https://github.com/other/repo/assets/12/abc", false, false},
		{"github", "me/app", "https://github.com/user-attachments/files/1/x.zip", false, false},
		{"github", "me/app", "https://private-user-images.githubusercontent.com/1/a.png?jwt=x", false, true},
		{"github", "me/app", "https://camo.githubusercontent.com/abc", false, true},
		{"github", "me/app", "https://github.com/me/app/settings", false, false},
		{"github", "me/app", "http://github.com/user-attachments/assets/abc", false, false},
		{"github", "me/app", "https://github.com.evil.example/user-attachments/a", false, false},
		{"github", "me/app", "https://user@github.com/user-attachments/assets/abc", false, false},
		{"github", "me/app", "https://github-production-user-asset-6210df.s3.amazonaws.com/1/a.png", false, false},
		{"gitlab", "https://gl.example", "https://gl.example/g/app/uploads/0123456789abcdef0123456789abcdef/s.png", true, true},
		{"gitlab", "https://gl.example", "https://gl.example/g/app/-/settings", false, false},
		{"gitlab", "https://gl.example", "https://other.example/g/app/uploads/ab/s.png", false, false},
		{"github", "me/app", "https://github.com/user-attachments/assets/../../other/private/raw/main/x.png", false, false},
		{"github", "me/app", "https://github.com:8443/user-attachments/assets/abc", false, false},
		{"gitlab", "https://gl.example", "https://gl.example/g/app/uploads/0123456789abcdef/s.png", true, true},
		{"gitlab", "https://gl.example", "https://gl.example/-/project/5/uploads/0123456789abcdef/s.png", true, true},
		{"gitlab", "https://gl.example", "https://gl.example/api/v4/projects/5/repository/files/uploads%2Fsecret.png/raw", false, false},
		{"gitlab", "https://gl.example", "https://gl.example/other/private/-/raw/main/uploads/x.png", false, false},
		{"gitlab", "https://gl.example", "https://gl.example/g/app/uploads/0123456789abcdef/../../../x.png", false, false},
		{"gitlab", "https://gl.example:8443", "https://gl.example:8443/g/app/uploads/0123456789abcdef/s.png", true, true},
		{"gitlab", "https://gl.example:8443", "https://gl.example/g/app/uploads/0123456789abcdef/s.png", false, false},
		{"gitlab", "https://gl.example/gitlab", "https://gl.example/gitlab/g/app/uploads/0123456789abcdef/s.png", true, true},
		{"gitlab", "https://gl.example", "https://gl.example/other/private/-/raw/main/uploads/0123456789abcdef/x.png", false, false},
		{"gitlab", "https://gl.example", "https://gl.example/api/v4/projects/5/repository/files/uploads/0123456789abcdef/x.png", false, false},
		{"gitlab", "https://gl.example/gitlab", "https://gl.example/notgitlab/uploads/0123456789abcdef/x.png", false, false},
	} {
		u, _ := url.Parse(c.u)
		auth, ok := mediaOrigin(c.kind, c.base, u)
		if auth != c.auth || ok != c.ok {
			t.Errorf("%s: auth %v ok %v, want %v %v", c.u, auth, ok, c.auth, c.ok)
		}
	}
	for u, want := range map[string]bool{
		"https://github-production-user-asset-6210df.s3.amazonaws.com/1/a.png?X-Amz-Signature=s": true,
		"http://github-production-user-asset-6210df.s3.amazonaws.com/1/a.png":                    false,
		"https://github-production-user-asset-6210df.s3.amazonaws.com.evil.example/1/a.png":      false,
		"https://other-bucket.s3.amazonaws.com/1/a.png":                                          false,
	} {
		v, _ := url.Parse(u)
		if githubAssetStore("github", v) != want || githubAssetStore("gitlab", v) {
			t.Errorf("asset store %s: want %v", u, want)
		}
	}
	if MediaType([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")) != "image/png" || MediaType([]byte("<html><script>")) != "" ||
		MediaType([]byte("\x00\x00\x00\x18ftypmp42")) != "video/mp4" || MediaType([]byte("\x00\x00\x00\x1cftypavif")) != "image/avif" ||
		MediaType([]byte("\x00\x00\x00\x18ftypheic")) != "image/heic" {
		t.Error("media types")
	}
}

type previewHost struct {
	head, checks, mergeable, review string
	conclusion                      string // the passing run's conclusion ("": success)
	closedMerged                    bool   // the request was merged on the host
	unresolved                      bool
	merged                          map[string]any
	fail                            string // a path that answers 500
	mergeStatus                     int    // the host's answer to the merge (0: 200)
	mergeMessage                    string // what it says with mergeStatus ("": a missing check)
	commitReads                     int
	signed                          *signedHost // body_html also carries a signed image (a new jwt each read)
}

// signedHost: GitHub's signed media, a new jwt on every description read; the image host
// takes the jwts numbered minValid and up.
type signedHost struct {
	mu               sync.Mutex
	issued, minValid int
	bodyReads        int
	fetched          []string
}

func (h *signedHost) next() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.issued++
	h.bodyReads++
	pay, _ := json.Marshal(map[string]any{"exp": time.Now().Add(5 * time.Minute).Unix(), "n": h.issued})
	return "e30." + base64.RawURLEncoding.EncodeToString(pay) + ".sig"
}

func (h *signedHost) RoundTrip(r *http.Request) (*http.Response, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.fetched = append(h.fetched, r.URL.String())
	status, n := 404, 0
	if r.URL.Host == "private-user-images.githubusercontent.com" && r.URL.Path == "/1/a.png" {
		status = 403
		if parts := strings.Split(r.URL.Query().Get("jwt"), "."); len(parts) == 3 {
			raw, _ := base64.RawURLEncoding.DecodeString(parts[1])
			var c struct{ N int }
			_ = json.Unmarshal(raw, &c)
			if n = c.N; n >= h.minValid && n > 0 {
				status = 200
			}
		}
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(fmt.Sprintf("png %d", n))), Request: r}, nil
}

func (h *signedHost) reads() (int, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.bodyReads, h.issued
}

func (f *previewHost) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.fail != "" && r.URL.Path == f.fail {
			w.WriteHeader(500)
			return
		}
		switch {
		case r.URL.Path == "/repos/me/app/pulls/9" && r.Method == "GET":
			// (the engine's pull request watcher reads it too, as plain JSON: like GitHub, only
			// the html Accept gets body_html, so the description checks prove the preview asks for it)
			body := `"body":"Adds **archive**",`
			if r.Header.Get("Accept") == "application/vnd.github.html+json" {
				img := `<img src=\"https://github.com/user-attachments/assets/abc\">`
				if f.signed != nil { // (an authenticated read: GitHub signs its attachments)
					u := "https://private-user-images.githubusercontent.com/1/a.png?jwt=" + f.signed.next()
					img = `<a href=\"` + u + `\"><img src=\"` + u + `\"></a>` // (as GitHub wraps it)
				}
				body = `"body_html":"<p>Adds <b>archive</b></p>` + img + `<script>x()</script>",`
			}
			state := `"state":"open"`
			if f.closedMerged {
				state = `"state":"closed","merged":true`
			}
			_, _ = w.Write([]byte(`{"number":9,"html_url":"https://github.com/me/app/pull/9","title":"Archive chats",` + state + `,"draft":false,
				` + body + `
				"updated_at":"2026-12-20T10:00:00Z","mergeable":true,"mergeable_state":"` + f.mergeable + `","additions":12,"deletions":3,"changed_files":2,
				"user":{"login":"sb-bot"},"head":{"sha":"` + f.head + `"}}`))
		case r.URL.Path == "/repos/me/app/pulls/9/commits":
			f.commitReads++
			_, _ = w.Write([]byte(`[{"sha":"a41f9c2","commit":{"message":"feat: archive\n\nbody","author":{"name":"Bot","date":"2026-12-20T09:00:00Z"}},"author":{"login":"sb-bot"}}]`))
		case r.URL.Path == "/repos/me/app/pulls/9/files":
			_, _ = w.Write([]byte(`[{"filename":"a.go","status":"modified","additions":10,"deletions":3},{"filename":"b_test.go","status":"added","additions":2,"deletions":0}]`))
		case strings.HasSuffix(r.URL.Path, "/check-runs"):
			if f.checks == "failing" {
				_, _ = w.Write([]byte(`{"total_count":2,"check_runs":[{"id":7,"name":"ui-tests","status":"completed","conclusion":"failure","started_at":"2026-12-20T09:00:00Z","completed_at":"2026-12-20T09:01:30Z","output":{"annotations_count":1}},{"id":8,"name":"lint","status":"completed","conclusion":"success"}]}`))
				return
			}
			if f.checks == "none" {
				_, _ = w.Write([]byte(`{"total_count":0,"check_runs":[]}`))
				return
			}
			if f.checks == "pending" {
				_, _ = w.Write([]byte(`{"total_count":1,"check_runs":[{"id":8,"name":"test","status":"in_progress"}]}`))
				return
			}
			conclusion := f.conclusion
			if conclusion == "" {
				conclusion = "success"
			}
			_, _ = w.Write([]byte(`{"total_count":1,"check_runs":[{"id":8,"name":"test","status":"completed","conclusion":"` + conclusion + `"}]}`))
		case strings.HasSuffix(r.URL.Path, "/status"):
			_, _ = w.Write([]byte(`{"total_count":0,"statuses":[]}`))
		case r.URL.Path == "/repos/me/app/check-runs/7/annotations":
			_, _ = w.Write([]byte(`[{"path":"tst_pulls.qml","start_line":42,"annotation_level":"failure","message":"expected 3 rows"}]`))
		case r.URL.Path == "/repos/me/app/pulls/9/reviews":
			_, _ = w.Write([]byte(`[{"state":"` + f.review + `","body":"","user":{"login":"ann"},"submitted_at":"2026-12-20T09:30:00Z"}]`))
		case r.URL.Path == "/graphql":
			resolved := "true"
			if f.unresolved {
				resolved = "false"
			}
			_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequest":{"reviewThreads":{"nodes":[{"isResolved":` + resolved + `,"path":"a.go","line":3,"comments":{"nodes":[{"author":{"login":"ann"},"body":"nil check","createdAt":"2026-12-20T09:31:00Z"}]}}]}}}}}`))
		case r.URL.Path == "/repos/me/app/pulls/9/merge" && r.Method == "PUT":
			b, _ := io.ReadAll(r.Body)
			if f.mergeStatus != 0 {
				w.WriteHeader(f.mergeStatus)
				b, _ := json.Marshal(map[string]string{"message": cmp.Or(f.mergeMessage, `Required status check "build" is expected.`)})
				_, _ = w.Write(b)
				return
			}
			_ = json.Unmarshal(b, &f.merged)
			_, _ = w.Write([]byte(`{"merged":true,"message":"Merged"}`))
		default:
			w.WriteHeader(404)
		}
	})
}

func previewFixture(t *testing.T, f *previewHost) (*Engine, *store.Project) {
	t.Helper()
	e := newTestEngine(t)
	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)
	old := githubAPI
	githubAPI = srv.URL
	t.Cleanup(func() { githubAPI = old })
	t.Cleanup(e.Close) // (first: a merge's background read ends before the fake host goes)
	conn := &store.Connection{Kind: "github", Name: "GitHub", BaseURL: "https://github.com", Account: "me", Secret: json.RawMessage(`{"auth":"pat","token":"ghp_test"}`)}
	if err := e.st.PutConnection(conn); err != nil {
		t.Fatal(err)
	}
	p := &store.Project{Name: "demo", Repos: []store.Repo{{Name: "api", URL: "https://github.com/me/api", Conn: conn.ID}, {Name: "app", URL: "https://github.com/me/app", Conn: conn.ID}}}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	th := &store.Thread{ProjectID: p.ID, Kind: "sub", Title: "Archive chats", Branch: "sb/a"}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	for _, pr := range []*store.PullRequest{
		{ThreadID: th.ID, Repo: "app", ProjectID: p.ID, Kind: "pull_request", Number: 9, Title: "Archive chats", Branch: "sb/a", Base: "main"},
		{ThreadID: th.ID, Repo: "api", ProjectID: p.ID, Kind: "pull_request", Number: 84, Title: "Archive API", Branch: "sb/a", Base: "main"},
	} {
		if err := e.st.PutPullRequest(pr); err != nil {
			t.Fatal(err)
		}
	}
	return e, p
}

// The preview gathers the host's parts, and a merge goes through only at the head the user
// saw and with every gate green.
func TestPullPreviewAndMerge(t *testing.T) {
	f := &previewHost{head: "abc123", checks: "failing", mergeable: "clean", review: "APPROVED"}
	e, p := previewFixture(t, f)
	ctx := context.Background()
	pv, err := e.PullPreview(ctx, p.ID, "app", 9, false)
	if err != nil {
		t.Fatal(err)
	}
	if pv.Repo != "app" || pv.Title != "Archive chats" || pv.HeadSHA != "abc123" || len(pv.Commits) != 1 || pv.Commits[0].Title != "feat: archive" ||
		len(pv.Files) != 2 || pv.Additions != 12 || pv.Checks.State != "failing" || len(pv.Checks.Runs) != 2 ||
		pv.Checks.Runs[0].Seconds != 90 || len(pv.Checks.Runs[0].Annotations) != 1 || pv.Checks.Runs[0].Annotations[0].Line != 42 ||
		len(pv.Threads) != 1 || pv.Unresolved != 0 || pv.Agent.Advisor != "none" {
		t.Fatalf("preview: %+v", pv)
	}
	if strings.Contains(pv.Description, "script") || !strings.Contains(pv.Description, "/api/v1/projects/"+p.ID+"/pulls/app/9/media?u=https%3A%2F%2Fgithub.com%2Fuser-attachments%2Fassets%2Fabc") {
		t.Errorf("description: %s", pv.Description)
	}
	if len(pv.Related) != 2 || pv.Related[0].Repo != "api" || !pv.Related[1].Current {
		t.Errorf("related: %+v", pv.Related)
	}
	for _, g := range pv.Gates {
		if g.Key == "advisor" && (!g.OK || g.Label != "No advisor set") {
			t.Errorf("advisor gate without an advisor: %+v", g)
		}
	}
	if pv.Mergeable || !strings.Contains(pv.Blocked, "ui-tests") {
		t.Errorf("gates with a failing check: %v %q", pv.Mergeable, pv.Blocked)
	}
	var ref *MergeRefusal
	if _, err := e.MergePull(ctx, p.ID, "app", 9, "abc123", "squash"); !errors.As(err, &ref) || f.merged != nil {
		t.Fatalf("merged with a failing check: %v", err)
	}

	f.checks, f.unresolved = "passing", true
	if _, err := e.MergePull(ctx, p.ID, "app", 9, "abc123", "squash"); !errors.As(err, &ref) || !strings.Contains(ref.Reason, "1 unresolved") {
		t.Fatalf("merged with an unresolved thread: %v", err)
	}
	f.unresolved, f.review = false, "CHANGES_REQUESTED"
	if _, err := e.MergePull(ctx, p.ID, "app", 9, "abc123", "squash"); !errors.As(err, &ref) || !strings.Contains(ref.Reason, "changes") {
		t.Fatalf("merged with changes requested: %v", err)
	}
	f.review = "APPROVED"
	if _, err := e.MergePull(ctx, p.ID, "app", 9, "old999", "squash"); !errors.As(err, &ref) || !strings.Contains(ref.Reason, "moved") {
		t.Fatalf("merged at a head the user didn't see: %v", err)
	}
	pv, err = e.MergePull(ctx, p.ID, "app", 9, "abc123", "squash")
	if err != nil || pv.State != "merged" || f.merged["sha"] != "abc123" || f.merged["merge_method"] != "squash" {
		t.Fatalf("merge: %v %+v", err, f.merged)
	}
	if _, err := e.PullPreview(ctx, p.ID, "app", 10, false); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a request no chat opened: %v", err)
	}
}

// GitLab: the MR's rendered description, pipeline jobs with a failed job's log tail,
// approvals and resolvable discussions.
func TestGitLabPreview(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.EscapedPath()
		switch {
		case strings.HasSuffix(p, "/merge_requests/4") && r.URL.Query().Get("render_html") == "true":
			_, _ = w.Write([]byte(`{"iid":4,"web_url":"https://gl/g/app/-/merge_requests/4","title":"T","state":"opened","sha":"def","updated_at":"u",
				"description_html":"<p>Hi<img data-src=\"/g/app/uploads/a/s.png\" src=\"data:x\"></p>","author":{"username":"bot"},"head_pipeline":{"id":5,"status":"failed"}}`))
		case strings.HasSuffix(p, "/merge_requests/4/commits"):
			_, _ = w.Write([]byte(`[{"id":"c2","title":"second"},{"id":"c1","title":"first"}]`))
		case strings.HasSuffix(p, "/merge_requests/4/diffs"):
			_, _ = w.Write([]byte(`[{"new_path":"a.go","diff":"@@ -1 +1,2 @@\n-x\n+y\n+z\n"}]`))
		case strings.HasSuffix(p, "/pipelines/5/jobs"):
			_, _ = w.Write([]byte(`[{"id":11,"name":"test","status":"failed","duration":12.5},{"id":12,"name":"lint","status":"success"}]`))
		case strings.HasSuffix(p, "/jobs/11/trace"):
			_, _ = w.Write([]byte(strings.Repeat("ok\n", 300) + "\x1b[31mFAIL TestX\x1b[0m\n"))
		case strings.HasSuffix(p, "/approvals"):
			_, _ = w.Write([]byte(`{"approved_by":[{"user":{"username":"ann"}}]}`))
		case strings.HasSuffix(p, "/discussions"):
			_, _ = w.Write([]byte(`[{"notes":[{"body":"fix","resolvable":true,"resolved":false,"author":{"username":"ann"},"position":{"new_path":"a.go","new_line":2}}]},{"notes":[{"body":"assigned","system":true}]}]`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	pv, err := gitlabPreview(context.Background(), srv.URL, srv.URL+"/g/app.git", "glpat", 4, func(string) *PullPreview { return nil },
		func(abs string) string { return "/m?u=" + url.QueryEscape(abs) })
	if err != nil {
		t.Fatal(err)
	}
	if pv.State != "open" || len(pv.Commits) != 2 || pv.Commits[0].SHA != "c1" || len(pv.Files) != 1 || pv.Additions != 2 || pv.Deletions != 1 ||
		pv.Checks.State != "failing" || len(pv.Checks.Runs) != 2 || pv.Checks.Runs[0].Seconds != 12 ||
		len(pv.Reviews) != 1 || pv.Unresolved != 1 || len(pv.Threads) != 1 || pv.Threads[0].Line != 2 {
		t.Fatalf("preview: %+v", pv)
	}
	tail := pv.Checks.Runs[0].LogTail
	if strings.Count(tail, "\n") != prLogTailLines-1 || !strings.HasSuffix(tail, "FAIL TestX") || strings.Contains(tail, "\x1b") {
		t.Errorf("log tail: %d lines, ends %q", strings.Count(tail, "\n")+1, tail[len(tail)-20:])
	}
	if !strings.Contains(pv.Description, "/m?u="+url.QueryEscape(srv.URL+"/g/app/uploads/a/s.png")) {
		t.Errorf("description: %s", pv.Description)
	}
}

// A read that fails fails its gate (never a green from what couldn't be read), and what the
// host blocks on is a gate of its own.
func TestPullPreviewUnreadable(t *testing.T) {
	ctx := context.Background()
	gate := func(pv *PullPreview, key string) PRGate {
		for _, g := range pv.Gates {
			if g.Key == key {
				return g
			}
		}
		return PRGate{Key: key, OK: true}
	}
	for _, c := range []struct{ fail, gate, detail string }{
		{"/repos/me/app/pulls/9/reviews", "changes", "reviews couldn't be read"},
		{"/graphql", "threads", "review threads couldn't be read"},
	} {
		f := &previewHost{head: "abc123", checks: "passing", mergeable: "clean", review: "APPROVED", fail: c.fail}
		e, p := previewFixture(t, f)
		pv, err := e.PullPreview(ctx, p.ID, "app", 9, true)
		if err != nil {
			t.Fatal(err)
		}
		if g := gate(pv, c.gate); g.OK || g.Detail != c.detail || pv.Mergeable {
			t.Errorf("%s failing: gate %+v, mergeable %v", c.fail, g, pv.Mergeable)
		}
	}
	f := &previewHost{head: "abc123", checks: "passing", mergeable: "blocked", review: "APPROVED"}
	e, p := previewFixture(t, f)
	pv, err := e.PullPreview(ctx, p.ID, "app", 9, true)
	if err != nil {
		t.Fatal(err)
	}
	if g := gate(pv, "host"); g.OK || g.Label != "GitHub allows it" || pv.Mergeable {
		t.Errorf("branch rules: %+v", g)
	}
}

// The host's own no to a merge is a refusal with the fresh preview, like the gates'.
func TestMergeHostRefusal(t *testing.T) {
	f := &previewHost{head: "abc123", checks: "passing", mergeable: "clean", review: "APPROVED", mergeStatus: 405}
	e, p := previewFixture(t, f)
	var ref *MergeRefusal
	if _, err := e.MergePull(context.Background(), p.ID, "app", 9, "abc123", "merge"); !errors.As(err, &ref) || ref.Preview == nil || !strings.Contains(ref.Reason, "host refused") {
		t.Fatalf("host refusal: %v", err)
	}
}

// A cache hit keeps the entry's age: the minute runs from the host's read, not the last look.
func TestPullPreviewCacheAge(t *testing.T) {
	f := &previewHost{head: "abc123", checks: "passing", mergeable: "clean", review: "APPROVED"}
	e, p := previewFixture(t, f)
	ctx := context.Background()
	if _, err := e.PullPreview(ctx, p.ID, "app", 9, false); err != nil {
		t.Fatal(err)
	}
	key := p.ID + "/app/9"
	v, _ := prPreviews.Load(key)
	ent := v.(prPreviewEntry)
	ent.at = ent.at.Add(-prPreviewTTL / 2)
	prPreviews.Store(key, ent)
	if _, err := e.PullPreview(ctx, p.ID, "app", 9, false); err != nil {
		t.Fatal(err)
	}
	if v, _ := prPreviews.Load(key); !v.(prPreviewEntry).at.Equal(ent.at) || f.commitReads != 1 {
		t.Fatalf("hit: age reset or host read again (%d reads)", f.commitReads)
	}
	ent.at = ent.at.Add(-prPreviewTTL)
	prPreviews.Store(key, ent)
	if _, err := e.PullPreview(ctx, p.ID, "app", 9, false); err != nil || f.commitReads != 2 {
		t.Fatalf("expired: %v, %d reads", err, f.commitReads)
	}
}

// While GitHub is still working out an open request, nothing is cached: its next answer
// shows at once. A merged request always says "unknown": no host gate, and it caches.
func TestPullPreviewUnknownMergeable(t *testing.T) {
	f := &previewHost{head: "abc123", checks: "passing", mergeable: "unknown", review: "APPROVED"}
	e, p := previewFixture(t, f)
	ctx := context.Background()
	hostGate := func(pv *PullPreview) bool {
		for _, g := range pv.Gates {
			if g.Key == "host" {
				return true
			}
		}
		return false
	}
	pv, err := e.PullPreview(ctx, p.ID, "app", 9, false)
	if err != nil || !hostGate(pv) || pv.Mergeable {
		t.Fatalf("unknown: %v %+v", err, pv)
	}
	if _, ok := prPreviews.Load(p.ID + "/app/9"); ok {
		t.Fatal("an unsettled preview was cached")
	}
	f.mergeable = "clean"
	if pv, err = e.PullPreview(ctx, p.ID, "app", 9, false); err != nil || hostGate(pv) || !pv.Mergeable || f.commitReads != 2 {
		t.Fatalf("clean: %v, %d reads, %+v", err, f.commitReads, pv)
	}
	f.mergeable, f.closedMerged = "unknown", true
	prPreviews.Delete(p.ID + "/app/9")
	for i := 0; i < 2; i++ {
		if pv, err = e.PullPreview(ctx, p.ID, "app", 9, false); err != nil || pv.State != "merged" || hostGate(pv) {
			t.Fatalf("merged: %v %+v", err, pv)
		}
	}
	if f.commitReads != 3 {
		t.Fatalf("merged: %d reads, want the second from the cache", f.commitReads)
	}
}

// Only success passes: a conclusion GitHub adds later (stale, startup_failure) fails.
func TestCheckConclusions(t *testing.T) {
	for conclusion, want := range map[string]string{"success": "passing", "neutral": "passing", "skipped": "passing", "stale": "failing", "startup_failure": "failing"} {
		f := &previewHost{head: "abc123", checks: "passing", mergeable: "clean", review: "APPROVED", conclusion: conclusion}
		e, p := previewFixture(t, f)
		pv, err := e.PullPreview(context.Background(), p.ID, "app", 9, true)
		if err != nil || pv.Checks.State != want {
			t.Errorf("%s: %v, state %q, want %q", conclusion, err, pv.Checks.State, want)
		}
	}
}

// GitLab's head pipeline right after a push is still the last commit's: pending, not its
// green; a merged-results pipeline runs on a merge commit, and counts.
func TestGitLabPipelineOfTheHead(t *testing.T) {
	for _, c := range []struct{ sha, ref, want string }{
		{"def", "sb/a", "passing"},
		{"old", "sb/a", "pending"},
		{"merge1", "refs/merge-requests/4/merge", "passing"},
		{"", "sb/a", "passing"},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p := r.URL.EscapedPath()
			switch {
			case strings.HasSuffix(p, "/merge_requests/4"):
				_, _ = w.Write([]byte(`{"iid":4,"title":"T","state":"opened","sha":"def","updated_at":"u","changes_count":"420",
					"head_pipeline":{"id":5,"status":"success","sha":"` + c.sha + `","ref":"` + c.ref + `"}}`))
			case strings.HasSuffix(p, "/pipelines/5/jobs"):
				_, _ = w.Write([]byte(`[{"id":12,"name":"lint","status":"success"}]`))
			case strings.HasSuffix(p, "/diffs"), strings.HasSuffix(p, "/commits"), strings.HasSuffix(p, "/discussions"):
				_, _ = w.Write([]byte(`[]`))
			default:
				_, _ = w.Write([]byte(`{}`))
			}
		}))
		pv, err := gitlabPreview(context.Background(), srv.URL, srv.URL+"/g/app.git", "glpat", 4, func(string) *PullPreview { return nil }, func(string) string { return "" })
		srv.Close()
		if err != nil || pv.Checks.State != c.want || pv.ChangedFiles != 420 {
			t.Errorf("pipeline of %q (%s): %v, state %q, files %d; want %q", c.sha, c.ref, err, pv.Checks.State, pv.ChangedFiles, c.want)
		}
	}
}

// GitLab has no rebase merge: refused before the host is asked.
func TestGitLabMergeNoRebase(t *testing.T) {
	e := newTestEngine(t)
	conn := &store.Connection{Kind: "gitlab", Name: "GitLab", BaseURL: "https://gl.invalid", Account: "me", Secret: json.RawMessage(`{"auth":"pat","token":"glpat"}`)}
	if err := e.st.PutConnection(conn); err != nil {
		t.Fatal(err)
	}
	p := &store.Project{Name: "demo", Repos: []store.Repo{{Name: "app", URL: "https://gl.invalid/g/app", Conn: conn.ID}}}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	th := &store.Thread{ProjectID: p.ID, Kind: "sub", Title: "x"}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	if err := e.st.PutPullRequest(&store.PullRequest{ThreadID: th.ID, Repo: "app", ProjectID: p.ID, Kind: "merge_request", Number: 4}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.MergePull(context.Background(), p.ID, "app", 4, "abc", "rebase"); err == nil || !strings.Contains(err.Error(), "GitLab") {
		t.Fatalf("rebase on GitLab: %v", err)
	}
}

// A long log keeps its end, however it's sent.
func TestHTTPTextKeepsTail(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for i := 0; i < 2000; i++ {
			_, _ = fmt.Fprintf(w, "line %04d\n", i)
			w.(http.Flusher).Flush() // (chunked: no Content-Length)
		}
	}))
	defer srv.Close()
	got, err := httpText(context.Background(), srv.URL, nil, 100)
	if err != nil || len(got) != 100 || !strings.HasSuffix(got, "line 1999\n") {
		t.Fatalf("tail: %v %d %q", err, len(got), got)
	}
}

// GitLab upload links go through the API's route, which takes the token.
func TestGitLabUploadAPI(t *testing.T) {
	m := prMediaAuth{kind: "gitlab", scope: "https://gl.example/gitlab", project: "g/app"}
	for in, want := range map[string]string{
		"https://gl.example/gitlab/g/app/uploads/0123456789abcdef0123456789abcdef/s%201.png":    "https://gl.example/gitlab/api/v4/projects/g%2Fapp/uploads/0123456789abcdef0123456789abcdef/s%201.png",
		"https://gl.example/gitlab/-/project/42/uploads/0123456789abcdef0123456789abcdef/a.png": "https://gl.example/gitlab/api/v4/projects/42/uploads/0123456789abcdef0123456789abcdef/a.png",
		"https://gl.example/gitlab/other/proj/uploads/0123456789abcdef0123456789abcdef/a.png":   "",
	} {
		u, _ := url.Parse(in)
		got := ""
		if a := gitlabUploadAPI(m, u); a != nil {
			got = a.String()
		}
		if got != want {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
}

// GitLab's token goes only to the request's own project's uploads.
func TestGitLabMediaTokenOwnProject(t *testing.T) {
	m := prMediaAuth{kind: "gitlab", scope: "https://gl.example", project: "g/app"}
	for in, want := range map[string]bool{
		"https://gl.example/g/app/uploads/0123456789abcdef/s.png":       true,
		"https://gl.example/G/App/uploads/0123456789abcdef/s.png":       true,
		"https://gl.example/-/project/5/uploads/0123456789abcdef/s.png": true,
		"https://gl.example/other/proj/uploads/0123456789abcdef/s.png":  false,
	} {
		u, _ := url.Parse(in)
		if auth, ok := m.origin(u); !ok || auth != want {
			t.Errorf("%s: auth %v ok %v, want auth %v", in, auth, ok, want)
		}
	}
}

// An advisor review that ended before the head's commit doesn't count.
func TestAdvisorReviewStale(t *testing.T) {
	head := time.Now().Add(-time.Hour)
	for _, c := range []struct {
		name, status, initiator string
		review, report          bool
		head                    time.Time
		want                    string
	}{
		{"a finished code review after the head", "done", "agent", true, true, head, "reviewed"},
		{"the user's @model review", "done", "", true, true, head, "reviewed"},
		{"a finished code review before the head", "done", "agent", true, true, time.Now().Add(time.Hour), "stale"},
		{"the head's time unknown", "done", "agent", true, true, time.Time{}, "stale"},
		{"a consult that never loaded code-review", "done", "agent", false, true, head, "missing"},
		{"a consult that failed", "error", "agent", true, true, head, "missing"},
		{"a consult that was stopped", "stopped", "agent", true, true, head, "missing"},
		{"a consult with no report", "done", "agent", true, false, head, "missing"},
		{"the advisor's advice", "done", advisorInitiator, true, true, head, "missing"},
		{"a review still working", "running", "agent", false, false, head, "running"},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := newAdvisorSetup(t)
			a.setProject(t, a.advisor)
			k := &store.Thread{ProjectID: a.p.ID, Kind: "sub", ParentID: a.helper.ID, ModelID: a.advisor, Consult: consultEnded, Status: c.status}
			if err := a.e.st.CreateThread(k); err != nil {
				t.Fatal(err)
			}
			if c.review {
				a.e.Emit(a.p.ID, k.ID, "tool_call", map[string]any{"title": "switchboard_skill", "kind": "other", "status": "completed", "input": `{"name":"code-review"}`}, false)
			}
			a.e.Emit(a.p.ID, k.ID, "tool_call", map[string]any{"title": "switchboard_skill", "kind": "other", "status": "completed", "input": `{"name":"plan-format"}`}, false)
			a.e.updateConsult(k.ID, func(r *consultRecord) {
				r.Initiator = c.initiator
				if c.report {
					m := &store.Mail{ThreadID: a.helper.ID, FromThread: k.ID, Kind: "report", Body: "reviewed"}
					if err := a.e.st.PutMail(m); err != nil {
						t.Fatal(err)
					}
					r.Report = m.ID
				}
			})
			if got := a.e.advisorReview(a.helper, c.head); got != c.want {
				t.Errorf("%s, want %s", got, c.want)
			}
		})
	}
}

// GitHub signs a description's media anew on every read: the description stays the same, and
// the media go on loading with the newest signature, read again (once) before it expires.
func TestPullMediaSignedStable(t *testing.T) {
	h := &signedHost{}
	f := &previewHost{head: "abc123", checks: "passing", mergeable: "clean", review: "APPROVED", signed: h}
	e, p := previewFixture(t, f)
	e.mediaRT = h
	ctx := context.Background()
	a, err := e.PullPreview(ctx, p.ID, "app", 9, true)
	if err != nil {
		t.Fatal(err)
	}
	b, err := e.PullPreview(ctx, p.ID, "app", 9, true)
	if err != nil {
		t.Fatal(err)
	}
	stable := "https://private-user-images.githubusercontent.com/1/a.png"
	if a.Description != b.Description || strings.Contains(a.Description, "jwt") || !strings.Contains(a.Description, url.QueryEscape(stable)) {
		t.Fatalf("description changed or kept its jwt:\n%s\n%s", a.Description, b.Description)
	}
	fetch := func() string {
		resp, err := e.PullMedia(ctx, p.ID, "app", 9, stable, "")
		if err != nil {
			return err.Error()
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return string(body)
	}
	if got := fetch(); got != "png 2" {
		t.Fatalf("not the newest signature: %q", got)
	}
	reads, _ := h.reads()

	key := fmt.Sprintf("%s/app/9", p.ID)
	v, _ := prSigned.Load(key)
	prSigned.Store(key, prSignedSet{urls: v.(prSignedSet).urls, until: time.Now().Add(-time.Second)})
	var wg sync.WaitGroup
	got := make([]string, 8)
	for i := range got {
		wg.Add(1)
		go func() { defer wg.Done(); got[i] = fetch() }()
	}
	wg.Wait()
	if r, _ := h.reads(); r != reads+1 || got[0] != "png 3" || got[7] != "png 3" {
		t.Fatalf("expired: %d reads (want %d), %v", r, reads+1, got)
	}

	h.mu.Lock()
	h.minValid = h.issued + 1 // (GitHub stopped taking the one kept)
	h.mu.Unlock()
	if got := fetch(); got != "png 4" {
		t.Fatalf("refused signature not renewed: %q", got)
	}
	if _, err := e.PullMedia(ctx, p.ID, "app", 9, "https://private-user-images.githubusercontent.com/1/gone.png", ""); HostStatus(err) != 404 {
		t.Fatalf("media no longer in the description: %v", err)
	}
	for _, u := range h.fetched {
		if strings.Contains(u, "gone.png") && strings.Contains(u, "jwt") {
			t.Fatalf("another image's signature used: %s", u)
		}
	}
}

// The media client: github.com/user-attachments redirects to GitHub's S3 store, which loads
// without the token; a redirect anywhere else is refused; Range goes through.
func TestPullMediaRedirects(t *testing.T) {
	e, p := previewFixture(t, &previewHost{head: "abc123", checks: "passing", mergeable: "clean", review: "APPROVED"})
	const s3 = "https://github-production-user-asset-6210df.s3.amazonaws.com/2/abc.png?X-Amz-Signature=s"
	var mu sync.Mutex
	seen := map[string]http.Header{}
	e.mediaRT = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		seen[r.URL.Host+r.URL.Path] = r.Header.Clone()
		mu.Unlock()
		resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("\x89PNG\r\n\x1a\n")), Request: r}
		switch r.URL.Path {
		case "/user-attachments/assets/abc":
			resp.StatusCode, resp.Header["Location"] = 302, []string{s3}
		case "/user-attachments/assets/off":
			resp.StatusCode, resp.Header["Location"] = 302, []string{"https://evil.example/x.png"}
		case "/user-attachments/assets/bucket":
			resp.StatusCode, resp.Header["Location"] = 302, []string{"https://other-bucket.s3.amazonaws.com/x.png"}
		case "/user-attachments/assets/ranged":
			resp.StatusCode, resp.Header["Content-Range"] = 206, []string{"bytes 0-7/100"}
		}
		return resp, nil
	})
	ctx := context.Background()
	resp, err := e.PullMedia(ctx, p.ID, "app", 9, "https://github.com/user-attachments/assets/abc", "")
	if err != nil {
		t.Fatalf("through the S3 redirect: %v", err)
	}
	resp.Body.Close()
	gh, st := seen["github.com/user-attachments/assets/abc"], seen["github-production-user-asset-6210df.s3.amazonaws.com/2/abc.png"]
	if gh.Get("Authorization") != "token ghp_test" || st == nil || st.Get("Authorization") != "" {
		t.Fatalf("token: github.com %q, S3 %v", gh.Get("Authorization"), st)
	}
	for _, path := range []string{"off", "bucket"} {
		if _, err := e.PullMedia(ctx, p.ID, "app", 9, "https://github.com/user-attachments/assets/"+path, ""); err == nil || !strings.Contains(err.Error(), "refusing a redirect") {
			t.Fatalf("redirect %s: %v", path, err)
		}
	}
	if len(seen) != 4 {
		t.Fatalf("a refused redirect was followed: %v", seen)
	}
	resp, err = e.PullMedia(ctx, p.ID, "app", 9, "https://github.com/user-attachments/assets/ranged", "bytes=0-7")
	if err != nil || resp.StatusCode != 206 || seen["github.com/user-attachments/assets/ranged"].Get("Range") != "bytes=0-7" {
		t.Fatalf("range: %v %v", resp, err)
	}
	resp.Body.Close()
	if _, err := e.PullMedia(ctx, p.ID, "app", 9, "https://evil.example/x.png", ""); !errors.Is(err, ErrMediaOrigin) {
		t.Fatalf("another origin: %v", err)
	}
}

// A pending gate says why it waits when the host's read knows (no pipeline on the head yet).
func TestChecksGatePendingNote(t *testing.T) {
	for note, want := range map[string]string{"": "still running", "no pipeline has started on the head commit yet": "no pipeline has started on the head commit yet"} {
		p := &PullPreview{State: "open"}
		p.Checks.State, p.Checks.Note = "pending", note
		g, _, _ := prGates(p)
		if g[1].Key != "checks" || g[1].Detail != want {
			t.Errorf("note %q: %+v", note, g[1])
		}
	}
}

// No checks at all don't hold a merge; ones that failed, still run or couldn't be read do,
// and so does the host's own rule.
func TestMergeWithoutChecks(t *testing.T) {
	const statuses = "/repos/me/app/commits/abc123/status"
	for _, c := range []struct{ name, checks, mergeable, fail, blocked string }{
		{"none ran", "none", "clean", "", ""},
		{"one failed", "failing", "unstable", "", "failing: ui-tests"},
		{"still running", "pending", "unstable", "", "still running"},
		{"none ran, one is required", "none", "blocked", "", "the branch's rules block it"},
		{"no runs, statuses unreadable", "none", "clean", statuses, "can't read commit statuses"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &previewHost{head: "abc123", checks: c.checks, mergeable: c.mergeable, review: "APPROVED", fail: c.fail}
			e, p := previewFixture(t, f)
			ctx := context.Background()
			pv, err := e.PullPreview(ctx, p.ID, "app", 9, true)
			if err != nil {
				t.Fatal(err)
			}
			if pv.Mergeable != (c.blocked == "") || !strings.Contains(pv.Blocked, c.blocked) {
				t.Errorf("preview: mergeable %v, blocked %q", pv.Mergeable, pv.Blocked)
			}
			_, err = e.MergePull(ctx, p.ID, "app", 9, "abc123", "squash")
			if c.blocked == "" {
				if err != nil || f.merged["sha"] != "abc123" {
					t.Fatalf("merge: %v %v", err, f.merged)
				}
				return
			}
			var ref *MergeRefusal
			if !errors.As(err, &ref) || !strings.Contains(ref.Reason, c.blocked) || f.merged != nil {
				t.Fatalf("merge: %v %v", err, f.merged)
			}
		})
	}
}

// GitLab: no pipeline (or a skipped one) merges too, unless the project requires one; a
// failed or waiting one doesn't, also when its jobs can't be read.
func TestGitLabMergeByPipeline(t *testing.T) {
	for _, c := range []struct{ status, pipeline, blocked string }{
		{"mergeable", "null", ""},
		{"mergeable", `{"id":5,"status":"skipped","sha":"def"}`, ""},
		{"mergeable", `{"id":5,"status":"manual","sha":"def"}`, "Checks passing: the pipeline waits for a manual job"},
		{"ci_must_pass", "null", "GitLab allows it: the project requires a pipeline that passed"},
		{"ci_must_pass", `{"id":5,"status":"failed","sha":"def"}`, "Checks passing: failing: the pipeline"},
		{"mergeable", `{"id":403,"status":"manual","sha":"def"}`, "Checks passing: the pipeline waits for a manual job"},
		{"mergeable", `{"id":403,"status":"running","sha":"def"}`, "Checks passing: the pipeline is still running"},
		{"mergeable", `{"id":403,"status":"failed","sha":"def"}`, "Checks passing: failing: the pipeline"},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch p := r.URL.EscapedPath(); {
			case strings.HasSuffix(p, "/merge_requests/4"):
				_, _ = w.Write([]byte(`{"iid":4,"title":"T","state":"opened","sha":"def","updated_at":"u","detailed_merge_status":"` + c.status + `","head_pipeline":` + c.pipeline + `}`))
			case strings.HasSuffix(p, "/approvals"):
				_, _ = w.Write([]byte(`{}`))
			case strings.HasSuffix(p, "/pipelines/403/jobs"):
				w.WriteHeader(403)
			default:
				_, _ = w.Write([]byte(`[]`))
			}
		}))
		pv, err := gitlabPreview(context.Background(), srv.URL, srv.URL+"/g/app.git", "glpat", 4, func(string) *PullPreview { return nil }, func(string) string { return "" })
		srv.Close()
		if err != nil {
			t.Fatal(err)
		}
		pv.Kind = "merge_request"
		if _, ok, why := prGates(pv); ok != (c.blocked == "") || !strings.HasPrefix(why, c.blocked) {
			t.Errorf("%s, pipeline %s: mergeable %v, blocked %q", c.status, c.pipeline, ok, why)
		}
	}
}

// A merge GitHub refuses because the request changes a workflow says which permission is missing.
func TestMergePullRefusedForWorkflows(t *testing.T) {
	for _, status := range []int{403, 405, 422} {
		f := &previewHost{head: "abc123", checks: "passing", mergeable: "clean", review: "APPROVED", mergeStatus: status,
			mergeMessage: "refusing to allow a Personal Access Token to create or update workflow `.github/workflows/ci.yml` without `workflow` scope"}
		e, p := previewFixture(t, f)
		_, err := e.MergePull(context.Background(), p.ID, "app", 9, "abc123", "squash")
		if err == nil || !strings.Contains(err.Error(), "the workflow scope at https://github.com/settings/tokens") {
			t.Errorf("%d: got %v", status, err)
		}
	}
}
