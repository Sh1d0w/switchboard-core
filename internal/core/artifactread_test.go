package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// artifact_read with save hands the runner a canvas's whole source, any version: the CSS and
// images byte for byte, which saved again give the same page. Without save it's compacted as
// ever, and the server's own text never claims a file.
func TestArtifactReadSave(t *testing.T) {
	e := newTestEngine(t)
	th, other := twoChats(t, e)
	css := func(color string) string {
		return ".card{color:" + color + "}\n" + strings.Repeat(".pad > a{margin:1px 2px}\n", 500) + `.i{background:url("data:image/svg+xml,<svg></svg>")} .e::after{content:"<\/style>"}`
	}
	img := "data:image/png;base64," + strings.Repeat("QUJD", 300)
	src := func(color string) string {
		return `<!doctype html><html><head><meta name="switchboard-canvas" content="1"><title>T &amp; U</title><style id="design">` + css(color) + `</style></head><body>
<section class="artboard" data-artboard="A" data-title="A · One"><div class="card" data-region="A1" data-label="Card">Hi<img alt="logo" src="` + img + `"></div></section></body></html>`
	}
	out, isErr := ctlTool(t, e, th, "artifact_create", map[string]any{"kind": "html", "title": "C", "content": src("red")})
	if isErr {
		t.Fatal(out)
	}
	id := strings.Fields(out)[2]
	if out, isErr := ctlTool(t, e, th, "artifact_update", map[string]any{"id": id, "base_version": 1, "content": src("blue")}); isErr {
		t.Fatal(out)
	}
	read := func(args map[string]any) (string, *fileToSave) {
		t.Helper()
		args["id"] = id
		b, _ := json.Marshal(map[string]any{"name": "artifact_read", "args": args})
		var res struct {
			Text    string
			IsError bool `json:"is_error"`
			Save    *fileToSave
		}
		if err := json.Unmarshal(ctlDo(t, e, th, "POST", "/tool", b).Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		if res.IsError {
			return res.Text, nil
		}
		return res.Text, res.Save
	}

	text, save := read(map[string]any{})
	if save != nil || !strings.Contains(text, "data-kept") || !strings.Contains(text, "data:kept/") || !strings.Contains(text, "save: true") ||
		strings.Contains(text, ".pad > a") || strings.Contains(text, "saved to a file") || !strings.Contains(text, "\nversion: 2\n") {
		t.Fatalf("a normal read (save %v): %.900s", save != nil, text)
	}
	for v, color := range map[int]string{1: "red", 2: "blue"} {
		text, save := read(map[string]any{"version": v, "save": true})
		if save == nil {
			t.Fatalf("version %d: nothing to save: %.300s", v, text)
		}
		design := save.Content[strings.Index(save.Content, `<style id="design">`)+len(`<style id="design">`):]
		design = design[:strings.Index(design, "</style>")]
		if design != css(color) {
			t.Errorf("version %d: the CSS isn't the one stored (%d bytes, want %d)", v, len(design), len(css(color)))
		}
		if !strings.Contains(save.Content, img) || strings.Contains(save.Content, "data-kept") || strings.Contains(save.Content, "data:kept/") {
			t.Errorf("version %d: an image or a rule is still a placeholder", v)
		}
		if save.Name != fmt.Sprintf("%s-v%d.html", id, v) || !strings.Contains(save.Note, "base_version 2") {
			t.Errorf("version %d: %q %q", v, save.Name, save.Note)
		}
		if !strings.Contains(text, "saved to a file: no, nothing was written") || !strings.Contains(text, "data-kept") {
			t.Errorf("version %d: what an older runner passes on: %.300s", v, text)
		}
		// saved again, over any version, it is the same page
		ar, _ := e.st.Artifact(id, v)
		newest, _ := e.st.Artifact(id, 0)
		if page, err := e.shapeArtifact(th, "html", save.Content, newest.Content); err != nil || page != ar.Content {
			t.Errorf("version %d saved again: %v, the same page: %v", v, err, page == ar.Content)
		}
	}
	if text, _ := read(map[string]any{"version": 1}); !strings.Contains(text, "version: 1 (the newest is 2)") || !strings.Contains(text, "from version 2, not from this one") {
		t.Errorf("an older version: %.500s", text)
	}
	for _, v := range []any{9, -1, 1.5, "two", true} {
		if text, save := read(map[string]any{"version": v, "save": true}); save != nil || !strings.HasPrefix(text, "Error: ") {
			t.Errorf("version %v: %.200s", v, text)
		}
	}

	// a blank design tag has no CSS to say anything of
	blank := strings.Replace(strings.Replace(src("red"), css("red"), "\n\n", 1), `class="card"`, `style="color:red"`, 1)
	if out, isErr := ctlTool(t, e, th, "artifact_update", map[string]any{"id": id, "base_version": 2, "content": blank}); isErr {
		t.Fatal(out)
	}
	if _, save := read(map[string]any{"save": true}); save == nil || strings.Contains(save.Note, "canvas's own") {
		t.Errorf("a blank design tag: %+v", save)
	}

	// another kind: exactly as stored
	md := &store.Artifact{ProjectID: th.ProjectID, ThreadID: th.ID, Kind: "markdown", Title: "N", Content: "# N\n\n  text\n\n", Author: th.ID}
	if err := e.st.CreateArtifact(md); err != nil {
		t.Fatal(err)
	}
	id = md.ID
	if _, save := read(map[string]any{"save": "true"}); save == nil || save.Content != md.Content || save.Name != md.ID+"-v1.md" {
		t.Errorf("markdown: %+v", save)
	}
	if out, isErr := ctlTool(t, e, other, "artifact_read", map[string]any{"id": id, "save": true}); (th.ProjectID != other.ProjectID) != isErr {
		t.Errorf("the other chat: %v %s", isErr, out)
	}
}

// save needs a workspace to write in.
func TestArtifactReadSaveNeedsAWorkspace(t *testing.T) {
	a := newAdvisorSetup(t)
	lead, _ := a.e.st.Thread(a.lead.ID)
	ar := &store.Artifact{ProjectID: lead.ProjectID, ThreadID: lead.ID, Kind: "markdown", Title: "N", Content: "text", Author: lead.ID}
	if err := a.e.st.CreateArtifact(ar); err != nil {
		t.Fatal(err)
	}
	guest := guestIn(t, a.e, a.helper, a.helper, advisorInitiator, "")
	for name, c := range map[string]struct {
		th   *store.Thread
		want string
	}{"a coordinator": {lead, "this chat has none"}, "the advisor": {guest, "you only read here"}} {
		raw := json.RawMessage(`{"id":"` + ar.ID + `","save":true}`)
		if _, err := a.e.callTool(context.Background(), &threadRT{id: c.th.ID, ch: make(chan struct{})}, c.th, "artifact_read", raw); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The whole way, through the runner's own MCP server: artifact_read with save writes the file,
// design_kit builds it and artifact_update saves the built copy, twice, with the design's CSS
// there once and unchanged. An edited file is never overwritten, and a file that can't be
// written is an error, not a success.
func TestMCPArtifactSave(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	e := newTestEngine(t)
	th, _ := twoChats(t, e)
	dir := t.TempDir()
	sock, work := filepath.Join(dir, "sock"), filepath.Join(dir, "work")
	for _, d := range []string{sock, filepath.Join(work, ".scratch"), filepath.Join(work, "app", "src")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(work, "app", "package.json"), []byte(`{"dependencies":{"react":"19.0.0"}}`), 0o644)
	_ = os.WriteFile(filepath.Join(work, "app", "src", "app.css"), []byte(".app-btn { color: teal }\n"), 0o644)
	ln, err := net.Listen("unix", filepath.Join(sock, "ctl.sock"))
	if err != nil {
		t.Fatal(err)
	}
	rt := &threadRT{id: th.ID, ch: make(chan struct{})}
	srv := &http.Server{Handler: e.consultRoute(rt, e.ctlHandler(rt), false)}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "mcp.ts")
	cmd.Dir = "../../runner"
	cmd.Env = append(os.Environ(), "SB_GUEST=", "SB_SOCK_DIR="+sock, "SB_WORK_DIR="+work, "SB_GOOGLE_FONTS=http://127.0.0.1:1")
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	answers := json.NewDecoder(out)
	id := 0
	call := func(name string, args map[string]any) (string, bool) {
		t.Helper()
		id++
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
		_, _ = in.Write(append(b, '\n'))
		for {
			var res struct {
				ID     int
				Result struct {
					Content []struct{ Text string }
					IsError bool
				}
			}
			if err := answers.Decode(&res); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if res.ID == id && len(res.Result.Content) > 0 { // (not a notification)
				return res.Result.Content[0].Text, res.Result.IsError
			}
		}
	}
	must := func(name string, args map[string]any) string {
		t.Helper()
		text, isErr := call(name, args)
		if isErr {
			t.Fatalf("%s: %s", name, text)
		}
		return text
	}
	savedRe := regexp.MustCompile(`(?m)^saved to a file: (/work/\.scratch/artifacts/\S+) \([\d.]+ KB\)$`)
	save := func(args map[string]any) (path, content string) {
		t.Helper()
		args["save"] = true
		text := must("artifact_read", args)
		m := savedRe.FindStringSubmatch(text)
		if m == nil || strings.Contains(text, "nothing was written") || strings.Contains(text, "data-artboard") {
			t.Fatalf("the answer: %.600s", text)
		}
		b, err := os.ReadFile(filepath.Join(work, strings.TrimPrefix(m[1], "/work/")))
		if err != nil {
			t.Fatal(err)
		}
		return m[1], string(b)
	}

	own := ".mine{color:#123456;transition:opacity 180ms}\n" + strings.Repeat(".pad > a{margin:1px 2px}\n", 500) + ".last{x:y}"
	img := "data:image/png;base64," + strings.Repeat("QUJD", 300)
	_ = os.WriteFile(filepath.Join(work, ".scratch", "c.html"), []byte(`<!doctype html><html><head><meta name="switchboard-canvas" content="1"><title>T</title><style id="design">`+own+`</style></head><body>
<section class="artboard" data-artboard="A" data-title="A · One"><div class="mine" data-region="A1" data-label="Card">Hi<img alt="logo" src="`+img+`"></div></section></body></html>`), 0o644)
	art := strings.Fields(must("artifact_create", map[string]any{"kind": "html", "title": "C", "file": "/work/.scratch/c.html"}))[2]

	f, content := save(map[string]any{"id": art})
	if !strings.Contains(content, `<style id="design">`+own+`</style>`) || !strings.Contains(content, img) {
		t.Fatal("the file doesn't hold the CSS and the image as they were saved")
	}
	var sizes []int
	for v := 1; v <= 3; v++ {
		must("design_kit", map[string]any{"repo": "app", "html": f})
		must("artifact_update", map[string]any{"id": art, "base_version": v, "file": strings.TrimSuffix(f, ".html") + ".built.html"})
		f, content = save(map[string]any{"id": art})
		if n := strings.Count(content, own); n != 1 || strings.Count(content, ".app-btn") != 1 || strings.Count(content, `<style id="design"`) != 1 || !strings.Contains(content, img) {
			t.Fatalf("round %d: the design's CSS is there %d times, the repository's %d", v, n, strings.Count(content, ".app-btn"))
		}
		sizes = append(sizes, len(content))
	}
	if sizes[0] != sizes[2] {
		t.Errorf("the source grew: %v", sizes)
	}

	// a canvas with no CSS of its own: the repository's is there once, as it is now
	sheet := filepath.Join(work, "app", "src", "app.css")
	teal := ".app-btn { color: teal }\n" + strings.Repeat(".app-pad > a { margin: 1px }\n", 400)
	_ = os.WriteFile(sheet, []byte(teal), 0o644)
	_ = os.WriteFile(filepath.Join(work, ".scratch", "plain.html"), []byte(`<!doctype html><html><head><meta name="switchboard-canvas" content="1"><title>P</title><style id="design">/* design_kit fills this in */</style></head><body>
<section class="artboard" data-artboard="A" data-title="A · One"><div class="app-btn" data-region="A1" data-label="Button">Go</div></section></body></html>`), 0o644)
	must("design_kit", map[string]any{"repo": "app", "html": "/work/.scratch/plain.html"})
	plain := strings.Fields(must("artifact_create", map[string]any{"kind": "html", "title": "P", "file": "/work/.scratch/plain.built.html"}))[2]
	pf, source := save(map[string]any{"id": plain})
	_ = os.WriteFile(sheet, []byte(strings.Replace(teal, "teal", "red", 1)), 0o644)
	must("design_kit", map[string]any{"repo": "app", "html": pf})
	must("artifact_update", map[string]any{"id": plain, "base_version": 1, "file": strings.TrimSuffix(pf, ".html") + ".built.html"})
	if _, again := save(map[string]any{"id": plain}); strings.Count(again, ".app-btn") != 1 || !strings.Contains(again, "color: red") {
		t.Errorf("no CSS of its own: the repository's is there %d times", strings.Count(again, ".app-btn"))
	}
	// where rules go is said; for a canvas without the mark, that all its CSS counts as its own
	if text := must("artifact_read", map[string]any{"id": plain, "save": true}); !strings.Contains(text, "Write your rules after the last /* the canvas's own */ line") {
		t.Errorf("a canvas with the mark: %s", text)
	}
	_ = os.WriteFile(filepath.Join(work, ".scratch", "old.html"), []byte(strings.Replace(source, "/* the canvas's own */", "", 1)), 0o644)
	old := strings.Fields(must("artifact_create", map[string]any{"kind": "html", "title": "O", "file": "/work/.scratch/old.html"}))[2]
	if text := must("artifact_read", map[string]any{"id": old, "save": true}); !strings.Contains(text, "has no /* the canvas's own */ line") {
		t.Errorf("a canvas without the mark: %s", text)
	}

	// an older version again: the same file; edited since: another one, the edit left alone
	first, content := save(map[string]any{"id": art, "version": 1})
	if strings.Contains(content, ".app-btn") || first != "/work/.scratch/artifacts/"+art+"-v1.html" {
		t.Errorf("version 1 at %s", first)
	}
	local := filepath.Join(work, strings.TrimPrefix(first, "/work/"))
	_ = os.WriteFile(local, []byte("edited"), 0o644)
	if second, again := save(map[string]any{"id": art, "version": 1}); second != "/work/.scratch/artifacts/"+art+"-v1-2.html" || again != content {
		t.Errorf("after an edit: %s", second)
	}
	if b, _ := os.ReadFile(local); string(b) != "edited" {
		t.Error("the edited file was overwritten")
	}
	if text := must("artifact_read", map[string]any{"id": art}); !strings.Contains(text, "data-kept") || strings.Contains(text, "saved to a file") {
		t.Errorf("a normal read: %.400s", text)
	}

	if left, _ := filepath.Glob(filepath.Join(work, ".scratch", "artifacts", ".*.tmp")); len(left) > 0 {
		t.Errorf("temporary files stayed: %v", left)
	}

	// nowhere to write
	_ = os.RemoveAll(filepath.Join(work, ".scratch", "artifacts"))
	_ = os.WriteFile(filepath.Join(work, ".scratch", "artifacts"), nil, 0o644)
	if text, isErr := call("artifact_read", map[string]any{"id": art, "save": true}); !isErr || !strings.Contains(text, "nothing was saved") {
		t.Errorf("a file that can't be written: %v %.300s", isErr, text)
	}
}
