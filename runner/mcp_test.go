package runner

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The runner's MCP server (mcp.ts) answers design_kit in the container and reads an artifact's
// content from file for artifact_create, so the server gets the text, never the path; a file
// outside the workspace is refused there.
func TestMCPDesignKitAndFile(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	dir := t.TempDir()
	sock, work := filepath.Join(dir, "sock"), filepath.Join(dir, "work")
	for _, d := range []string{sock, filepath.Join(work, ".scratch"), filepath.Join(work, "app", "src")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(work, "app", "package.json"), []byte(`{"dependencies":{"react":"19.0.0"}}`), 0o644)
	_ = os.WriteFile(filepath.Join(work, "app", "src", "app.css"), []byte(`:root { --brand: #0fa489; }`), 0o644)
	page := "<!doctype html><html><head><title>A long page</title></head><body>" + strings.Repeat("<p>Hello</p>", 2000) + "</body></html>"
	_ = os.WriteFile(filepath.Join(work, ".scratch", "page.html"), []byte(page), 0o644)

	// the chat's control socket, as the server (swbctl serve) serves it: the tools it got, as it got them
	got := make(chan map[string]any, 4)
	ln, err := net.Listen("unix", filepath.Join(sock, "ctl.sock"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/tool" {
			var body map[string]any
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &body)
			got <- body
			_, _ = w.Write([]byte(`{"text":"Created artifact ar_1 (version 1)."}`))
			return
		}
		_, _ = w.Write([]byte(`{}`))
	})}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "mcp.ts")
	cmd.Dir = "."
	cmd.Env = append(os.Environ(), "SB_SOCK_DIR="+sock, "SB_WORK_DIR="+work)
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	lines := bufio.NewScanner(out)
	lines.Buffer(make([]byte, 1<<20), 8<<20)
	call := func(id int, name string, args map[string]any) (string, bool) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
		_, _ = in.Write(append(b, '\n'))
		done := make(chan bool, 1)
		var res struct {
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
				IsError bool `json:"isError"`
			} `json:"result"`
		}
		go func() { done <- lines.Scan() }()
		select {
		case ok := <-done:
			if !ok {
				t.Fatalf("%s: no answer", name)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("%s: no answer in 30 s", name)
		}
		if err := json.Unmarshal(lines.Bytes(), &res); err != nil || len(res.Result.Content) == 0 {
			t.Fatalf("%s: %v %s", name, err, lines.Bytes())
		}
		return res.Result.Content[0].Text, res.Result.IsError
	}

	// design_kit: answered in the container, never sent to the server
	if text, isErr := call(1, "design_kit", map[string]any{"repo": "/work/app"}); isErr || !strings.Contains(text, "--brand: #0fa489") {
		t.Fatalf("design_kit: %v %s", isErr, text)
	}
	// artifact_create with file: the server gets the content, and the agent is told the artifact is the copy that counts
	if text, isErr := call(2, "artifact_create", map[string]any{"title": "Page", "kind": "html", "file": "/work/.scratch/page.html"}); isErr || !strings.Contains(text, "Created") ||
		!strings.Contains(text, "The user sees the artifact, not /work/.scratch/page.html: a later change reaches them only through artifact_update") {
		t.Fatalf("artifact_create: %v %s", isErr, text)
	}
	select {
	case body := <-got:
		args, _ := body["args"].(map[string]any)
		if body["name"] != "artifact_create" || args["content"] != page || args["file"] != nil {
			t.Fatalf("the server got %v with content %d bytes and file %v", body["name"], len(args["content"].(string)), args["file"])
		}
	default:
		t.Fatal("design_kit or artifact_create didn't reach the server as it should")
	}
	if len(got) != 0 {
		t.Fatal("design_kit went to the server")
	}
	// a file outside the workspace is refused in the container
	if text, isErr := call(3, "artifact_create", map[string]any{"title": "x", "kind": "html", "file": "/etc/passwd"}); !isErr || !strings.Contains(text, "workspace") {
		t.Fatalf("outside: %v %s", isErr, text)
	}
	if text, isErr := call(4, "artifact_create", map[string]any{"title": "x", "kind": "html", "file": "../../etc/passwd"}); !isErr || !strings.Contains(text, "workspace") {
		t.Fatalf("outside, relative: %v %s", isErr, text)
	}
	// a file in a repository linked into the workspace is the workspace's
	linked := t.TempDir()
	_ = os.WriteFile(filepath.Join(linked, "p.html"), []byte(page), 0o644)
	_ = os.WriteFile(filepath.Join(linked, "package.json"), []byte(`{}`), 0o644) // (a repository)
	_ = os.Symlink(linked, filepath.Join(work, "repo"))
	if text, isErr := call(7, "artifact_create", map[string]any{"title": "x", "kind": "html", "file": "/work/repo/p.html"}); isErr {
		t.Fatalf("a linked repository's file: %s", text)
	}
	<-got
	// a link in the workspace that leads out, and a pipe (its read would block), are refused
	_ = os.Symlink("/etc/hostname", filepath.Join(work, ".scratch", "out.html"))
	if text, isErr := call(5, "artifact_create", map[string]any{"title": "x", "kind": "html", "file": "/work/.scratch/out.html"}); !isErr || !strings.Contains(text, "workspace") {
		t.Fatalf("a link out: %v %s", isErr, text)
	}
	if err := syscall.Mkfifo(filepath.Join(work, ".scratch", "pipe.html"), 0o644); err != nil {
		t.Fatal(err)
	}
	if text, isErr := call(6, "artifact_create", map[string]any{"title": "x", "kind": "html", "file": "/work/.scratch/pipe.html"}); !isErr || !strings.Contains(text, "isn't a file") {
		t.Fatalf("a pipe: %v %s", isErr, text)
	}
}
