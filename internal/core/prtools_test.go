package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func TestUpdatePRAndUploadGitHub(t *testing.T) {
	var patched map[string]any
	var uploadQuery, uploadAuth string
	var uploaded []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		b, _ := io.ReadAll(r.Body)
		switch {
		case r.Method == "PATCH" && r.URL.Path == "/repos/me/app/pulls/7":
			_ = json.Unmarshal(b, &patched)
			_, _ = w.Write([]byte(`{"html_url":"https://github.com/me/app/pull/7"}`))
		case r.Method == "GET" && (r.URL.Path == "/repos/me/app" || r.URL.Path == "/repos/me/other"):
			_, _ = w.Write([]byte(`{"id":4242}`))
		case r.Method == "POST" && r.URL.Path == "/user-attachments/assets" && r.Header.Get("Authorization") == "token refused-user":
			w.WriteHeader(404)
		case r.Method == "POST" && r.URL.Path == "/user-attachments/assets":
			uploadQuery, uploadAuth, uploaded = r.URL.RawQuery, r.Header.Get("Authorization"), b
			w.WriteHeader(201)
			_, _ = w.Write([]byte(`{"url":"https://github.com/user-attachments/assets/abc-123"}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	oldAPI, oldUp := githubAPI, githubUploads
	githubAPI, githubUploads = srv.URL, srv.URL
	defer func() { githubAPI, githubUploads = oldAPI, oldUp }()
	ctx := context.Background()
	h := ghHeaders("tok", "token")

	out, err := githubUpdatePR(ctx, srv.URL+"/repos/me/app", h, 7, "", "new body")
	if err != nil || !strings.Contains(out, "pull/7") {
		t.Fatalf("update: %v %q", err, out)
	}
	if patched["body"] != "new body" || patched["title"] != nil || patched["state"] != nil {
		t.Fatalf("patch body: %v", patched)
	}

	name, data, err := mediaFile("/work/.scratch/My Shot!.png", testPNG)
	if err != nil || !strings.HasSuffix(name, "-My-Shot.png") {
		t.Fatalf("mediaFile: %v %q", err, name)
	}
	out, err = githubUploadMedia(ctx, "me", "app", h, name, data)
	if err != nil || !strings.Contains(out, "![") || !strings.Contains(out, "(https://github.com/user-attachments/assets/abc-123)") {
		t.Fatalf("upload: %v %q", err, out)
	}
	if !bytes.Equal(uploaded, testPNG) || uploadAuth == "" || !strings.Contains(uploadQuery, "repository_id=4242") || !strings.Contains(uploadQuery, "content_type=image%2Fpng") {
		t.Fatalf("upload request: %q %q %q", uploadQuery, uploadAuth, uploaded)
	}
	// a video: its type, and its bare URL on a paragraph of its own (GitHub plays nothing else)
	for ext, ct := range map[string]string{".mp4": "video%2Fmp4", ".MOV": "video%2Fquicktime", ".webm": "video%2Fwebm"} {
		vname, vdata, err := mediaFile("/work/.scratch/flow"+ext, mediaSample[strings.ToLower(ext)])
		if err != nil {
			t.Fatalf("%s: %v", ext, err)
		}
		out, err = githubUploadMedia(ctx, "me", "app", h, vname, vdata)
		if err != nil || !strings.Contains(out, "\n\nhttps://github.com/user-attachments/assets/abc-123\n") || strings.Contains(out, "](https") || !strings.Contains(uploadQuery, "content_type="+ct) {
			t.Fatalf("%s upload: %v %q (query %q)", ext, err, out, uploadQuery)
		}
	}
	// refused (an app token, say): a clear error, nothing else tried
	githubUploads = srv.URL + "/nope"
	if _, err := githubUploadMedia(ctx, "me", "app", h, name, data); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("refusal: %v", err)
	}
	// refused for good (404): later uploads to that repository fail at once, without a request;
	// another repository still tries
	e := newTestEngine(t)
	if _, err := e.uploadGitHub(ctx, "me", "app", "tok", h, name, data); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("first refusal: %v", err)
	}
	githubUploads = srv.URL // (it would work now: it isn't asked)
	uploaded = nil
	if _, err := e.uploadGitHub(ctx, "Me", "App", "tok", h, name, data); err == nil || !strings.Contains(err.Error(), "don't try again") || uploaded != nil {
		t.Fatalf("second try: %v (uploaded %q)", err, uploaded)
	}
	if out, err := e.uploadGitHub(ctx, "me", "other", "tok", h, name, data); err != nil || !strings.Contains(out, "![") {
		t.Fatalf("another repository: %v %q", err, out)
	}
	if out, err := e.uploadGitHub(ctx, "me", "app", "new-token", h, name, data); err != nil || !strings.Contains(out, "![") {
		t.Fatalf("another token (GitHub reconnected): %v %q", err, out)
	}
	// the project's own GitHub token (a chat-scope GH_TOKEN, as gh reads it) is used when it
	// has one, even where the connection's token was refused; without one, a refusal says how
	// to make uploads work
	p := &store.Project{Name: "demo"}
	_ = e.st.CreateProject(p)
	githubUploads = srv.URL + "/nope"
	if _, err := e.uploadToGitHub(ctx, p.ID, "me", "other", "app-tok", name, data); err == nil || !strings.Contains(err.Error(), "project secret GH_TOKEN") {
		t.Fatalf("refused without a project token: %v", err)
	}
	githubUploads = srv.URL
	_ = e.st.PutSecret(p.ID, "GH_TOKEN", "build-only", "build") // (not the agents': not used)
	uploadAuth = ""
	if _, err := e.uploadToGitHub(ctx, p.ID, "me", "app", "tok", name, data); err == nil || uploadAuth != "" {
		t.Fatalf("a build secret was used: %v %q", err, uploadAuth)
	}
	_ = e.st.PutSecret(p.ID, "GH_TOKEN", "users-own", "chat")
	if out, err := e.uploadToGitHub(ctx, p.ID, "me", "app", "tok", name, data); err != nil || !strings.Contains(out, "![") || uploadAuth != "token users-own" {
		t.Fatalf("with the project's token: %v %q (auth %q)", err, out, uploadAuth)
	}
	// the project's token refused: the connection's is tried (a personal-token connection works)
	_ = e.st.PutSecret(p.ID, "GH_TOKEN", "refused-user", "chat")
	if out, err := e.uploadToGitHub(ctx, p.ID, "me", "other", "conn-tok", name, data); err != nil || !strings.Contains(out, "![") || uploadAuth != "token conn-tok" {
		t.Fatalf("fallback to the connection's token: %v %q (auth %q)", err, out, uploadAuth)
	}
	// a rate limit or a bad file isn't remembered
	if (&uploadRefusal{code: 403}).permanent() || (&uploadRefusal{code: 422}).permanent() || strings.Contains((&uploadRefusal{code: 502}).Error(), "don't try again") {
		t.Fatal("a passing refusal taken for good")
	}
}

func TestUpdateMRAndUploadGitLab(t *testing.T) {
	var putIn map[string]any
	var gotFile string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("PRIVATE-TOKEN") != "tok" {
			w.WriteHeader(401)
			return
		}
		switch {
		case r.Method == "PUT" && strings.HasSuffix(r.URL.Path, "/merge_requests/5"):
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &putIn)
			_, _ = w.Write([]byte(`{"web_url":"https://gl/me/app/-/merge_requests/5"}`))
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/uploads"):
			f, hdr, err := r.FormFile("file")
			if err != nil {
				w.WriteHeader(400)
				return
			}
			b, _ := io.ReadAll(f)
			gotFile = hdr.Filename + ":" + string(b)
			w.WriteHeader(201)
			_, _ = w.Write([]byte(`{"markdown":"![x](/uploads/s3cr3t/x.png)"}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	ctx := context.Background()
	h := map[string]string{"PRIVATE-TOKEN": "tok"}
	base := srv.URL + "/api/v4/projects/me%2Fapp"
	out, err := gitlabUpdateMR(ctx, base, h, 5, "T", "D")
	if err != nil || putIn["title"] != "T" || putIn["description"] != "D" || putIn["state_event"] != nil {
		t.Fatalf("update: %v %q %v", err, out, putIn)
	}
	out, err = gitlabUploadMedia(ctx, base, h, "x.png", []byte("PNG"))
	if err != nil || !strings.Contains(out, "/uploads/s3cr3t/x.png") || gotFile != "x.png:PNG" {
		t.Fatalf("upload: %v %q %q", err, out, gotFile)
	}
	// a video goes the same way: GitLab's own markdown for it shows a player
	name, data, err := mediaFile("/work/flow.webm", mediaSample[".webm"])
	if err != nil {
		t.Fatal(err)
	}
	if out, err = gitlabUploadMedia(ctx, base, h, name, data); err != nil || !strings.HasSuffix(gotFile, "-flow.webm:"+string(mediaSample[".webm"])) || !strings.Contains(out, "![x](/uploads/") {
		t.Fatalf("video upload: %v %q %q", err, out, gotFile)
	}
}

// the first bytes of each kind of file upload_media takes
var mediaSample = map[string][]byte{
	".png": testPNG, ".jpg": fakeJPEG(1), ".jpeg": fakeJPEG(2), ".gif": []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;"),
	".webp": []byte("RIFF\x1a\x00\x00\x00WEBPVP8 \x0e\x00\x00\x00"), ".mp4": fakeMP4(3, 10),
	".mov": append([]byte{0, 0, 0, 8, 'w', 'i', 'd', 'e'}, fakeMP4(4, 10)...), ".webm": {0x1a, 0x45, 0xdf, 0xa3, 0x9f, 0x42, 0x86, 0x81, 0x01},
}

func TestMediaFileValidation(t *testing.T) {
	for _, p := range []string{"/work/a.png", "/work/a.JPG", "/work/a.jpeg", "/work/a.gif", "/work/a.webp", "/work/a.mp4", "/work/a.mov", "/work/a.webm"} {
		if _, _, err := mediaFile(p, mediaSample[strings.ToLower(path.Ext(p))]); err != nil {
			t.Errorf("%s refused: %v", p, err)
		}
	}
	// the bytes say what it is, not only the name (the host is told the name's type)
	for p, data := range map[string][]byte{"/work/a.png": fakeMP4(1, 10), "/work/a.mp4": testPNG, "/work/a.webm": fakeMP4(1, 10), "/work/a.gif": []byte("x")} {
		if _, _, err := mediaFile(p, data); err == nil || !strings.Contains(err.Error(), "isn't the") {
			t.Errorf("%s with other bytes: %v", p, err)
		}
	}
	for _, p := range []string{"/work/a.svg", "/work/a.mkv", "/work/a.avi", "/work/a"} {
		if _, _, err := mediaFile(p, []byte("x")); err == nil || !strings.Contains(err.Error(), "mp4, mov and webm") {
			t.Errorf("%s accepted: %v", p, err)
		}
	}
	if _, _, err := mediaFile("/work/a.png", nil); err == nil {
		t.Fatal("empty accepted")
	}
	big := make([]byte, maxPRMedia+1)
	if _, _, err := mediaFile("/work/a.png", big); err == nil || !strings.Contains(err.Error(), "image too large") {
		t.Fatalf("oversized image: %v", err)
	}
	if _, _, err := mediaFile("/work/a.mp4", big); err == nil || !strings.Contains(err.Error(), "video too large (max 10 MB)") {
		t.Fatalf("oversized video: %v", err)
	}
	copy(big, fakeMP4(5, 0))
	if _, _, err := mediaFile("/work/a.mp4", big[:maxPRMedia]); err != nil {
		t.Fatalf("10 MB exactly: %v", err)
	}
}

// upload_media takes a file this chat's runner streamed out (PUT /blob): not another chat's,
// not one over 10 MB, and not an old runner's call without it; the file's hold goes with the
// call whatever its outcome, and the file with it when nothing else refers to it.
func TestUploadMediaStreamed(t *testing.T) {
	e := newTestEngine(t)
	a, b := twoChats(t, e)
	up := func(th *store.Thread, args map[string]any) string {
		t.Helper()
		out, isErr := ctlTool(t, e, th, "upload_media", args)
		if !isErr {
			t.Fatalf("%v: no error: %s", args, out)
		}
		return out
	}
	if got := up(a, map[string]any{"path": "/work/flow.mp4"}); !strings.Contains(got, "runner") {
		t.Errorf("an old runner's call: %s", got)
	}
	vid := putBlob(t, e, a, "flow.mp4", fakeMP4(7, 100))
	if got := up(b, map[string]any{"path": "/work/flow.mp4", "sha": vid}); !strings.Contains(got, "send it again") {
		t.Errorf("another chat's file: %s", got)
	}
	if got := up(a, map[string]any{"path": "/work/flow.mkv", "sha": vid}); !strings.Contains(got, "mp4, mov and webm") {
		t.Errorf("mkv: %s", got)
	}
	if e.st.HeldBy(a.ID, vid) {
		t.Error("a refused upload left its hold")
	}
	if _, err := os.Stat(e.BlobPath(vid)); !os.IsNotExist(err) {
		t.Error("a refused upload's file stayed")
	}
	// read and checked, then the repository (not connected here) refuses: the file goes all the same
	vid = putBlob(t, e, a, "flow.mp4", fakeMP4(8, 100))
	if got := up(a, map[string]any{"path": "/work/big.mov", "upload_name": "big.mp4", "sha": vid}); !strings.Contains(got, "repositor") {
		t.Errorf("a good file: %s", got)
	}
	if e.st.HeldBy(a.ID, vid) {
		t.Error("the upload left its hold")
	}
	big := putBlob(t, e, a, "big.mp4", fakeMP4(9, maxPRMedia))
	if _, _, err := e.mediaUpload(a, "/work/big.mp4", big); err == nil || !strings.Contains(err.Error(), "video too large") {
		t.Errorf("over 10 MB: %v", err)
	}
	// the same bytes attached in the chat stay when the upload lets go of them
	shot := putBlob(t, e, a, "shot.png", testPNG)
	if out, isErr := ctlTool(t, e, a, "attach", map[string]any{"sha": shot, "path": "/work/shot.png"}); isErr {
		t.Fatal(out)
	}
	_ = putBlob(t, e, a, "shot.png", testPNG)
	_, data, err := e.mediaUpload(a, "/work/shot.png", shot)
	if err != nil || len(data) != len(testPNG) {
		t.Fatalf("attached and uploaded: %v", err)
	}
	e.dropUploadHold(a, shot)
	if _, err := os.Stat(e.BlobPath(shot)); err != nil {
		t.Error("an attached file went with the upload's hold")
	}
}

// A pull request tool with no repository named takes the chat's only one, or the only one its
// branch has commits in (the runner says which: branch_repos); otherwise the error lists them.
func TestPRToolDefaultRepo(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "demo", Repos: []store.Repo{{Name: "app", URL: "https://github.com/me/app"}, {Name: "web", URL: "https://github.com/me/web"}}}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	h := &store.Thread{ProjectID: p.ID, Kind: "chat"}
	_ = e.st.CreateThread(h)
	upd := func(th *store.Thread, extra string) string {
		_, err := call(t, e, th, "update_pull_request", `{"number":3,"title":"x"`+extra+`}`)
		if err == nil {
			t.Fatalf("%s: no error", extra)
		}
		return err.Error()
	}
	for extra, want := range map[string]string{
		``:                                     "say which repository with repo: this chat works on app, web",
		`,"branch_repos":["web"]`:              "web is not connected to GitHub or GitLab", // (taken: the tool goes on with it)
		`,"branch_repos":["app","web"]`:        "this chat works on app, web; your branch has commits in app, web",
		`,"branch_repos":[]`:                   "your branch has no commits of its own in any of them yet",
		`,"branch_repos":["elsewhere"]`:        "your branch has no commits of its own in any of them yet",
		`,"repo":"app","branch_repos":["web"]`: "app is not connected",
	} {
		if got := upd(h, extra); !strings.Contains(got, want) {
			t.Errorf("%s: %q, want %q", extra, got, want)
		}
	}
	one := &store.Thread{ProjectID: p.ID, Kind: "sub", Repos: []string{"web"}}
	_ = e.st.CreateThread(one)
	if got := upd(one, ``); !strings.Contains(got, "web is not connected") {
		t.Errorf("a chat on one repository: %q", got)
	}
	// an upload refused before it reaches the tool (which repository?) lets go of its file too
	vid := putBlob(t, e, h, "flow.mp4", fakeMP4(6, 100))
	if _, err := call(t, e, h, "upload_media", `{"path":"/work/flow.mp4","sha":"`+vid+`","branch_repos":["app","web"]}`); err == nil || !strings.Contains(err.Error(), "say which repository") {
		t.Errorf("upload_media in a chat on two: %v", err)
	}
	if e.st.HeldBy(h.ID, vid) {
		t.Error("an upload refused before the tool left its hold")
	}
	if _, err := findRepo(p, ""); err == nil || !strings.Contains(err.Error(), "say which repository with repo: this project has app, web") {
		t.Errorf("findRepo: %v", err)
	}
	// a request named by its number says nothing of its repository: in a chat on several,
	// repo is needed (the branch's hint doesn't pick it; nor does a coordinator get a guess);
	// in a chat on one, that one
	lead := &store.Thread{ProjectID: p.ID, Kind: "orchestrator"}
	_ = e.st.CreateThread(lead)
	for _, th := range []*store.Thread{h, lead} {
		for _, tool := range []string{"merge_pull_request", "comment_pull_request", "read_pull_request", "set_pull_request_state"} {
			_, err := call(t, e, th, tool, `{"number":3,"body":"x","state":"closed","branch_repos":["web"]}`)
			if err == nil || !strings.Contains(err.Error(), "say which repository with repo: a request's number doesn't tell which, and this chat works on app, web") {
				t.Errorf("%s in a %s on two repositories: %v", tool, th.Kind, err)
			}
		}
	}
	if _, err := call(t, e, one, "merge_pull_request", `{"number":3}`); err == nil || !strings.Contains(err.Error(), "web is not connected") {
		t.Errorf("merge in a chat on one repository: %v", err)
	}
	// list_pull_requests with no repository lists each one
	// (neither repository is connected here: each says so, and with no list at all it's an error)
	if _, err := call(t, e, h, "list_pull_requests", `{}`); err == nil || !strings.Contains(err.Error(), "## app\nError: app is not connected") || !strings.Contains(err.Error(), "## web\n") {
		t.Errorf("list in a chat on two repositories: %v", err)
	}
	// a request Switchboard knows: its repository. To change its state, an open one of the
	// chat's own (or, for its coordinator, its agents'); to read or comment, any of theirs, then
	// anyone's in the project; a merge, or a number known in two repositories, still needs repo
	agent := &store.Thread{ProjectID: p.ID, ParentID: lead.ID, Kind: "sub"}
	_ = e.st.CreateThread(agent)
	other := &store.Thread{ProjectID: p.ID, Kind: "chat"}
	_ = e.st.CreateThread(other)
	agent2 := &store.Thread{ProjectID: p.ID, ParentID: lead.ID, Kind: "sub"}
	_ = e.st.CreateThread(agent2)
	for _, pr := range []store.PullRequest{
		{ThreadID: agent.ID, Repo: "web", ProjectID: p.ID, Number: 3, State: "open"},
		{ThreadID: other.ID, Repo: "app", ProjectID: p.ID, Number: 4, State: "open"},
		{ThreadID: agent.ID, Repo: "app", ProjectID: p.ID, Number: 5, State: "open"},
		{ThreadID: other.ID, Repo: "web", ProjectID: p.ID, Number: 5, State: "open"},
		{ThreadID: agent2.ID, Repo: "web", ProjectID: p.ID, Number: 6, State: "closed"}, // (one request per chat and repository)
	} {
		if err := e.st.PutPullRequest(&pr); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		th   *store.Thread
		tool string
		num  int
		want string
	}{
		{agent, "set_pull_request_state", 3, "web is not connected"},
		{lead, "set_pull_request_state", 3, "web is not connected"},
		{lead, "merge_pull_request", 3, "a request's number doesn't tell which"}, // (a merge always names it)
		{h, "merge_pull_request", 3, "a request's number doesn't tell which"},
		{h, "read_pull_request", 3, "web is not connected"},
		{agent, "comment_pull_request", 4, "app is not connected"},
		{agent, "merge_pull_request", 4, "a request's number doesn't tell which"},
		{agent, "set_pull_request_state", 5, "app is not connected"},
		{agent2, "set_pull_request_state", 6, "a request's number doesn't tell which"}, // (closed: a state change takes open ones)
		{agent2, "read_pull_request", 6, "web is not connected"},
		{h, "read_pull_request", 5, "#5 is a request in "},
	} {
		_, err := call(t, e, c.th, c.tool, fmt.Sprintf(`{"number":%d,"body":"x","state":"closed"}`, c.num))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s #%d from a %s: %v, want %q", c.tool, c.num, c.th.Kind, err, c.want)
		}
	}
}
