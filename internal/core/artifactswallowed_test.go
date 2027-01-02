package core

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A sub-agent saves a built canvas by file and by content through the runner's MCP server, also with them run into another parameter.
func TestMCPArtifactSwallowedParameters(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	a := newAdvisorSetup(t)
	e := a.e
	agent, err := e.st.Thread(a.helper.ID)
	if err != nil || agent.Kind != "sub" || agent.ParentID == "" {
		t.Fatalf("not a sub-agent: %+v %v", agent, err)
	}
	dir := t.TempDir()
	sock, work := filepath.Join(dir, "sock"), filepath.Join(dir, "work")
	for _, d := range []string{sock, filepath.Join(work, ".scratch")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ln, err := net.Listen("unix", filepath.Join(sock, "ctl.sock"))
	if err != nil {
		t.Fatal(err)
	}
	rt := &threadRT{id: agent.ID, ch: make(chan struct{})}
	srv := &http.Server{Handler: e.consultRoute(rt, e.ctlHandler(rt), false)}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "mcp.ts")
	cmd.Dir = "../../runner"
	cmd.Env = append(os.Environ(), "SB_GUEST=", "SB_SOCK_DIR="+sock, "SB_WORK_DIR="+work)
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

	var boards strings.Builder
	for _, l := range []string{"A", "B", "C", "D"} {
		fmt.Fprintf(&boards, `<section class="artboard" data-artboard="%s" data-title="%s · Leaderboard"><div data-region="%s1" data-label="Table">%s</div></section>`+"\n",
			l, l, l, strings.Repeat("<p>Speaker & score</p>", 90))
	}
	canvas := `<!doctype html><html><head><meta name="switchboard-canvas" content="1"><title>Speakers</title><style id="design">p{margin:0}</style></head><body>` + "\n" + boards.String() + `</body></html>`
	const file = "/work/.scratch/canvas.built.html"
	if err := os.WriteFile(filepath.Join(work, ".scratch", "canvas.built.html"), []byte(canvas), 0o644); err != nil {
		t.Fatal(err)
	}
	saved := func(text string) *store.Artifact {
		t.Helper()
		f := strings.Fields(text)
		if len(f) < 3 {
			t.Fatalf("the answer: %s", text)
		}
		ar, err := e.st.Artifact(f[2], 0)
		if err != nil {
			t.Fatalf("%v: %s", err, text)
		}
		return ar
	}

	want, isErr := call("artifact_create", map[string]any{"title": "Speakers", "kind": "html", "file": file})
	if isErr || strings.Contains(want, "malformed") {
		t.Fatalf("a well-formed call: %s", want)
	}
	page := saved(want).Content
	if text, _ := call("artifact_create", map[string]any{"title": "Speakers</title><parameter name=\"kind\">html", "file": file + "</file><parameter name=\"content\">"}); !strings.Contains(text, "kind inside title, content inside file") {
		t.Errorf("which parameter was where: %s", text)
	}

	const title = "Speakers</title>\n"
	for name, args := range map[string]map[string]any{
		"content":                  {"title": "Speakers", "kind": "html", "content": canvas},
		"file in title":            {"kind": "html", "title": title + `<atem:parameter name="file">` + file},
		"file in title, no prefix": {"kind": "html", "title": "Speakers</parameter>\n<parameter name=\"file\">" + file + "</file>"},
		"content in title":         {"kind": "html", "title": title + `<atem:parameter name="content">` + canvas},
		"content in title, closed": {"kind": "html", "title": title + `<atem:parameter name="content">` + canvas + "</content>\n"},
		"content, the call's end":  {"kind": "html", "title": title + `<atem:parameter name="content">` + canvas + "</content>\n</atem:invoke>\n"},
		"file, the call's end":     {"kind": "html", "title": title + `<atem:parameter name="file">` + file + "</atem:parameter>\n</atem:invoke>\n</atem:function_calls>"},
		"file, more attributes":    {"kind": "html", "title": title + `<atem:parameter name="file" string="true">` + file},
		"kind and file in title":   {"title": title + `<atem:parameter name="kind">html</kind>` + "\n" + `<atem:parameter name="file">` + file},
		"file in kind":             {"title": "Speakers", "kind": "html</kind>\n" + `<atem:parameter name="file">` + file},
		"title in file":            {"kind": "html", "file": file + "</file>\n" + `<atem:parameter name="title">Speakers`},
	} {
		text, isErr := call("artifact_create", args)
		if isErr {
			t.Errorf("%s: %.300s", name, text)
			continue
		}
		ar := saved(text)
		if ar.Title != "Speakers" || ar.Kind != "html" || ar.Canvas == 0 || ar.Content != page || ar.ThreadID != agent.ID {
			t.Errorf("%s: saved as %q, %s, canvas %d, %d bytes (want %d)", name, ar.Title, ar.Kind, ar.Canvas, len(ar.Content), len(page))
		}
		if name != "content" && !strings.Contains(text, "malformed") {
			t.Errorf("%s: the agent isn't told: %s", name, text)
		}
	}

	art := saved(want).ID
	if text, isErr := call("artifact_update", map[string]any{"id": art, "title": title + `<atem:parameter name="base_version">1</base_version>` + "\n" + `<atem:parameter name="file">` + file}); isErr {
		t.Errorf("artifact_update: %s", text)
	} else if ar, _ := e.st.Artifact(art, 0); ar.Version != 2 || ar.Title != "Speakers" || ar.Content != page {
		t.Errorf("artifact_update: version %d of %q, %d bytes", ar.Version, ar.Title, len(ar.Content))
	}

	// what can be read in two ways, or leads out of the workspace, is refused and nothing is saved
	_, before, _ := e.st.ListArtifacts(agent.ProjectID, store.ArtifactFilter{})
	for name, c := range map[string]struct {
		args map[string]any
		want string
	}{
		"content given too":    {map[string]any{"kind": "html", "content": canvas, "title": title + `<atem:parameter name="content">other`}, "content twice"},
		"file, content given":  {map[string]any{"kind": "html", "content": canvas, "title": title + `<atem:parameter name="file">` + file}, "both file and content"},
		"file and content":     {map[string]any{"kind": "html", "title": title + `<atem:parameter name="file">` + file + `</file><atem:parameter name="content">` + canvas}, "both file and content"},
		"kind after content":   {map[string]any{"title": title + `<atem:parameter name="content">` + canvas + `</content><atem:parameter name="kind">html`}, "inside content"},
		"no kind anywhere":     {map[string]any{"title": title + `<atem:parameter name="file">` + file}, "no kind"},
		"outside the sandbox":  {map[string]any{"kind": "html", "title": title + `<atem:parameter name="file">/etc/passwd`}, "workspace"},
		"nothing was given":    {map[string]any{"kind": "html", "title": "Speakers"}, "no content"},
		"an empty file's name": {map[string]any{"kind": "html", "title": title + `<atem:parameter name="file">`}, "no content"},
	} {
		if text, isErr := call("artifact_create", c.args); !isErr || !strings.Contains(text, c.want) {
			t.Errorf("%s: %v %.300s", name, isErr, text)
		}
	}
	if _, after, _ := e.st.ListArtifacts(agent.ProjectID, store.ArtifactFilter{}); after != before {
		t.Errorf("a refused call saved something: %d artifacts, then %d", before, after)
	}

	// content that writes about such markup is the agent's text: saved as given
	about := "Close it: </title>\n<atem:parameter name=\"file\">/work/x"
	if text, isErr := call("artifact_create", map[string]any{"title": "Tool calls", "kind": "markdown", "content": about}); isErr || saved(text).Content != about {
		t.Errorf("content about markup: %s", text)
	}
	for _, doc := range []string{"<feed><content>a</content>", "Write <invoke name=\"x\">\n</invoke>"} {
		if text, isErr := call("artifact_create", map[string]any{"kind": "markdown", "title": title + `<atem:parameter name="content">` + doc}); isErr || saved(text).Content != doc {
			t.Errorf("a document that ends in a tag of its own: %s", text)
		}
	}
	// a model stuck repeating itself: only a call's own end goes
	const stuck = 20000
	if text, isErr := call("artifact_create", map[string]any{"kind": "markdown", "title": title + `<atem:parameter name="content">x` + strings.Repeat("</invoke>", stuck)}); isErr || saved(text).Content != "x"+strings.Repeat("</invoke>", stuck-3) {
		t.Errorf("a run of closing tags: %.300s", text)
	}
	mention := `How <parameter name="file"> works`
	if text, isErr := call("artifact_create", map[string]any{"title": mention, "kind": "markdown", "content": "x"}); isErr || saved(text).Title != mention {
		t.Errorf("a title that mentions a parameter: %s", text)
	}
}
