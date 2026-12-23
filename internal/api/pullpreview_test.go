package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

type mediaRT func(*http.Request) (*http.Response, error)

func (f mediaRT) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// pullPreviewAPI: a server with one tracked GitHub request (me/app#9, head abc123, checks
// passing) on a fake GitHub, and media answered by media.
func pullPreviewAPI(t *testing.T, media mediaRT) (http.Handler, string) {
	t.Helper()
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/me/app/pulls/9":
			_, _ = w.Write([]byte(`{"number":9,"html_url":"https://github.com/me/app/pull/9","title":"Archive chats","state":"open","draft":false,
				"body_html":"<p>Adds archive</p>","updated_at":"2026-12-20T10:00:00Z","mergeable":true,"mergeable_state":"clean",
				"additions":1,"deletions":0,"changed_files":1,"user":{"login":"sb-bot"},"head":{"sha":"abc123"}}`))
		case strings.HasSuffix(r.URL.Path, "/check-runs"):
			_, _ = w.Write([]byte(`{"total_count":1,"check_runs":[{"id":8,"name":"test","status":"completed","conclusion":"success"}]}`))
		case strings.HasSuffix(r.URL.Path, "/status"):
			_, _ = w.Write([]byte(`{"total_count":0,"statuses":[]}`))
		case r.URL.Path == "/graphql":
			_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequest":{"reviewThreads":{"nodes":[]}}}}}`))
		case r.URL.Path == "/repos/me/app/pulls/9/files":
			_, _ = w.Write([]byte(`[{"filename":"a.go","status":"modified","additions":1,"patch":"@@ -1 +1 @@\n+y"}]`))
		case r.Method == "GET":
			_, _ = w.Write([]byte(`[]`))
		case r.URL.Path == "/repos/me/app/issues/9/comments":
			if b, _ := io.ReadAll(r.Body); strings.Contains(string(b), "locked") {
				w.WriteHeader(403)
				_, _ = w.Write([]byte(`{"message":"This conversation is locked"}`))
				return
			}
			w.WriteHeader(201)
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(500) // (no merge reaches the host in these tests)
		}
	}))
	t.Cleanup(gh.Close)
	t.Cleanup(core.SetGitHubAPIForTest(gh.URL))
	e, h := newTestAPIEngine(t)
	if media != nil {
		e.UseMediaTransportForTests(media)
	}
	st := e.Store()
	conn := &store.Connection{Kind: "github", Name: "GitHub", BaseURL: "https://github.com", Account: "me", Secret: json.RawMessage(`{"auth":"pat","token":"ghp_test"}`)}
	if err := st.PutConnection(conn); err != nil {
		t.Fatal(err)
	}
	p := &store.Project{Name: "demo", Advisor: "off", Repos: []store.Repo{{Name: "app", URL: "https://github.com/me/app", Conn: conn.ID}}}
	if err := st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	th := &store.Thread{ProjectID: p.ID, Kind: "sub", Title: "Archive chats", Branch: "sb/a"}
	if err := st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	if err := st.PutPullRequest(&store.PullRequest{ThreadID: th.ID, Repo: "app", ProjectID: p.ID, Kind: "pull_request", Number: 9, Title: "Archive chats", Branch: "sb/a", Base: "main"}); err != nil {
		t.Fatal(err)
	}
	return h, p.ID
}

// The media route: only the host's origins (403), only images and videos (415), a later
// part of a video typed by the host, a host's refusal as 502, an untracked request as 404.
func TestPullMediaRoute(t *testing.T) {
	const png = "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"
	h, pid := pullPreviewAPI(t, func(r *http.Request) (*http.Response, error) {
		resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(png)), Request: r}
		switch r.URL.Path {
		case "/user-attachments/assets/page":
			resp.Header.Set("Content-Type", "image/png") // (the host's word isn't taken: the bytes are)
			resp.Body = io.NopCloser(strings.NewReader("<html><script>alert(1)</script>"))
		case "/user-attachments/assets/clip":
			resp.StatusCode = 206
			resp.Header.Set("Content-Type", "video/mp4")
			resp.Header.Set("Content-Range", "bytes 4096-4099/9000")
			resp.Body = io.NopCloser(strings.NewReader("\x00\x01\x02\x03"))
		case "/user-attachments/assets/gone":
			resp.StatusCode = 404
		}
		return resp, nil
	})
	get := func(n, u, rng string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/api/v1/projects/"+pid+"/pulls/app/"+n+"/media?u="+url.QueryEscape(u), nil)
		if rng != "" {
			req.Header.Set("Range", rng)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	w := get("9", "https://github.com/user-attachments/assets/img", "")
	if w.Code != 200 || w.Header().Get("Content-Type") != "image/png" || w.Header().Get("X-Content-Type-Options") != "nosniff" || w.Body.String() != png {
		t.Fatalf("image: %d %v %q", w.Code, w.Header(), w.Body.String())
	}
	if w := get("9", "https://evil.example/x.png", ""); w.Code != 403 {
		t.Fatalf("another origin: %d %s", w.Code, w.Body)
	}
	if w := get("9", "https://github.com/user-attachments/assets/page", ""); w.Code != 415 || strings.Contains(w.Body.String(), "script") {
		t.Fatalf("html: %d %s", w.Code, w.Body)
	}
	w = get("9", "https://github.com/user-attachments/assets/clip", "bytes=4096-")
	if w.Code != 206 || w.Header().Get("Content-Type") != "video/mp4" || w.Header().Get("Content-Range") != "bytes 4096-4099/9000" {
		t.Fatalf("a later part of a video: %d %v", w.Code, w.Header())
	}
	if w := get("9", "https://github.com/user-attachments/assets/gone", ""); w.Code != 502 {
		t.Fatalf("the host's 404: %d %s", w.Code, w.Body)
	}
	if w := get("10", "https://github.com/user-attachments/assets/img", ""); w.Code != 404 {
		t.Fatalf("an untracked request: %d %s", w.Code, w.Body)
	}
}

// The diff, and a comment: 201 with what was posted, 502 with the host's words when it
// refuses, 400 for a bad body, 404 for a request no chat opened.
func TestPullDiffAndCommentRoutes(t *testing.T) {
	h, pid := pullPreviewAPI(t, nil)
	at := "/api/v1/projects/" + pid + "/pulls/app/"
	code, out := do(t, h, "GET", at+"9/diff", "", "")
	files, _ := out["files"].([]any)
	if code != 200 || out["head_sha"] != "abc123" || len(files) != 1 || files[0].(map[string]any)["patch"] != "@@ -1 +1 @@\n+y" {
		t.Fatalf("diff: %d %v", code, out)
	}
	if code, out = do(t, h, "POST", at+"9/comments", "", `{"body":"Ship it"}`); code != 201 || out["body"] != "Ship it" || out["author"] != "me" {
		t.Fatalf("comment: %d %v", code, out)
	}
	if code, out = do(t, h, "POST", at+"9/comments", "", `{"body":"locked"}`); code != 502 || !strings.Contains(out["error"].(string), "This conversation is locked") {
		t.Fatalf("the host's refusal: %d %v", code, out)
	}
	if code, out = do(t, h, "POST", at+"9/comments", "", `{"body":`); code != 400 {
		t.Fatalf("a bad body: %d %v", code, out)
	}
	if code, out = do(t, h, "POST", at+"10/comments", "", `{"body":"hi"}`); code != 404 {
		t.Fatalf("an untracked request: %d %v", code, out)
	}
}

// A merge at a head other than the request's: 409 with the reason and the preview, nothing
// sent to the host.
func TestPullMergeRefusedRoute(t *testing.T) {
	h, pid := pullPreviewAPI(t, nil)
	code, out := do(t, h, "POST", "/api/v1/projects/"+pid+"/pulls/app/9/merge", "", `{"sha":"0ld5ha","method":"squash"}`)
	pv, _ := out["preview"].(map[string]any)
	if code != 409 || !strings.Contains(out["error"].(string), "the branch moved") || pv == nil || pv["head_sha"] != "abc123" {
		t.Fatalf("%d %v", code, out)
	}
	if code, out := do(t, h, "POST", "/api/v1/projects/"+pid+"/pulls/app/9/merge", "", `{"sha":"abc123","method":"octopus"}`); code != 400 {
		t.Fatalf("bad method: %d %v", code, out)
	}
}
