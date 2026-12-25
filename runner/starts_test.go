package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// startsMCP is mcp.ts on a control socket tool answers. send writes calls in one go, as an
// agent's calls of one step come; answers gives each call's text by its id.
func startsMCP(t *testing.T, tool func(ctx context.Context, name string) map[string]any) (send func(...string), answers func(n int) map[int]string) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	dir := t.TempDir()
	ln, err := net.Listen("unix", filepath.Join(dir, "ctl.sock"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/tool" {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		var body struct {
			Name string `json:"name"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		_ = json.NewEncoder(w).Encode(tool(r.Context(), body.Name))
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "mcp.ts")
	cmd.Env = append(os.Environ(), "SB_GUEST=", "SB_SOCK_DIR="+dir, "SB_WORK_DIR="+dir,
		"SB_RUNNER_FLUSH="+filepath.Join(dir, "flush.sock"), "SB_RUNNER_TOOLS="+filepath.Join(dir, "tools.sock"))
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = in.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	lines := make(chan []byte, 16)
	go func() {
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			lines <- append([]byte(nil), sc.Bytes()...)
		}
		close(lines)
	}()
	return func(msgs ...string) { _, _ = in.Write([]byte(strings.Join(msgs, "\n") + "\n")) }, func(n int) map[int]string {
		t.Helper()
		got := map[int]string{}
		for len(got) < n {
			select {
			case l, ok := <-lines:
				if !ok {
					t.Fatalf("mcp.ts ended; answers so far: %v", got)
				}
				var m struct {
					ID     int `json:"id"`
					Result struct {
						Content []struct {
							Text string `json:"text"`
						} `json:"content"`
					} `json:"result"`
				}
				if json.Unmarshal(l, &m) == nil && len(m.Result.Content) > 0 {
					got[m.ID] = m.Result.Content[0].Text
				}
			case <-time.After(30 * time.Second):
				t.Fatalf("no answer in 30 s; so far: %v", got)
			}
		}
		return got
	}
}

const (
	callStart = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"switchboard","arguments":{}}}`
	callWait  = `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"wait_for_messages","arguments":{"timeout_seconds":30}}}`
	noneWork  = "None of your agents is working"
)

func startCall(name string) string {
	return strings.Replace(callStart, `"switchboard"`, `"`+name+`"`, 1)
}

// A wait sent in one step with a start reaches the server after it: the server knew nothing of
// the start yet, and answered that no agent is working.
func TestWaitGoesAfterStarts(t *testing.T) {
	for _, name := range []string{"request_consult", "spawn_agent", "send_message"} {
		t.Run(name, func(t *testing.T) {
			waited, registered := make(chan struct{}), make(chan struct{})
			send, answers := startsMCP(t, func(_ context.Context, tool string) map[string]any {
				if tool == name {
					select { // (a wait that doesn't hold back gets here first)
					case <-waited:
					case <-time.After(500 * time.Millisecond):
					}
					close(registered)
					return map[string]any{"text": "Started"}
				}
				select {
				case <-registered:
					return map[string]any{"text": "the report"}
				default:
					close(waited)
					return map[string]any{"text": noneWork}
				}
			})
			send(startCall(name), callWait)
			if got := answers(2); got[1] != "Started" || got[2] != "the report" {
				t.Errorf("answers: %v", got)
			}
		})
	}
}

// A start that comes while the server answers a wait that nobody works: the wait asks again.
func TestWaitAsksAgainAfterStart(t *testing.T) {
	started := make(chan struct{})
	waits := 0
	send, answers := startsMCP(t, func(_ context.Context, tool string) map[string]any {
		if tool == "request_consult" {
			close(started)
			return map[string]any{"text": "Started"}
		}
		if waits++; waits > 1 {
			return map[string]any{"text": "the report"}
		}
		<-started
		return map[string]any{"text": noneWork, "idle": true}
	})
	send(callWait, startCall("request_consult"))
	if got := answers(2); got[2] != "the report" {
		t.Errorf("answers: %v", got)
	}

	// with no start, the word that nobody works stands
	send, answers = startsMCP(t, func(context.Context, string) map[string]any {
		return map[string]any{"text": noneWork, "idle": true}
	})
	send(callWait)
	if got := answers(1); got[2] != noneWork {
		t.Errorf("answers: %v", got)
	}
}

// A wait cancelled while it holds back never asks: the messages it took would be lost.
func TestWaitCancelledBehindStart(t *testing.T) {
	inStart, release := make(chan struct{}), make(chan struct{})
	waits := make(chan struct{}, 1)
	send, answers := startsMCP(t, func(_ context.Context, tool string) map[string]any {
		switch tool {
		case "request_consult":
			close(inStart)
			<-release
		case "wait_for_messages":
			waits <- struct{}{}
		}
		return map[string]any{"text": tool}
	})
	send(startCall("request_consult"), callWait, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":2}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_agents","arguments":{}}}`)
	<-inStart
	if got := answers(1); got[3] != "list_agents" { // (the cancel before it was read)
		t.Fatalf("answers: %v", got)
	}
	close(release)
	if got := answers(2); got[1] != "request_consult" || got[2] != "Interrupted." {
		t.Errorf("answers: %v", got)
	}
	if len(waits) != 0 {
		t.Error("a cancelled wait reached the server")
	}
}

// A wait cancelled while the server holds it drops its request: the server keeps the messages.
func TestWaitCancelledAtServer(t *testing.T) {
	inWait, gone := make(chan struct{}), make(chan struct{})
	send, answers := startsMCP(t, func(ctx context.Context, _ string) map[string]any {
		close(inWait)
		<-ctx.Done()
		close(gone)
		return map[string]any{"text": "the report"}
	})
	send(callWait)
	<-inWait
	send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":2}}`)
	if got := answers(1); got[2] != "Interrupted." {
		t.Errorf("answers: %v", got)
	}
	select {
	case <-gone:
	case <-time.After(30 * time.Second):
		t.Error("its request stayed")
	}
}

// A start that hangs holds a wait back only so long, and the wait doesn't say nobody works. The
// hold counts for the wait's time: with it on top, the longest would near the MCP client's limit.
func TestWaitBehindHangingStart(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	script := `
import { Starts } from "./starts.ts";
const s = new Starts(50);
s.track(new Promise(() => {}));
const secs = [];
const post = (idle) => async (args) => { secs.push(args.timeout_seconds); return { status: 200, json: { text: "server", idle } }; };
const idle = await s.wait({ timeout_seconds: 30 }, post(true), new AbortController().signal);
const over = new Starts(50);
let refuse, asks = 0;
const refused = await over.wait({ timeout_seconds: 30 }, async (args) => {
  if (asks++) return { status: 200, json: { text: "nobody, after " + args.timeout_seconds, idle: true } };
  over.track(new Promise((r) => (refuse = r))); // (a start comes, and is refused, as the server waits past the hold)
  await new Promise((r) => setTimeout(r, 80));
  refuse();
  return { status: 200, json: { text: "nobody", idle: true } };
}, new AbortController().signal);
const busy = await s.wait({ timeout_seconds: 30 }, post(false), new AbortController().signal);
const capped = [];
const held = new Starts(1100);
held.track(new Promise(() => {}));
for (const t of [1000, undefined]) {
  await held.wait(t ? { timeout_seconds: t } : {}, async (a) => { capped.push(a.timeout_seconds); return { status: 200, json: {} }; }, new AbortController().signal);
}
console.log(JSON.stringify({ capped: capped[0] <= 239 && capped[1] <= 89, idle: /still starting/.test(idle.json.text), busy: busy.json.text, refused: refused.json.text, secs: secs.every((n) => n > 0 && n <= 30) }));
process.exit(0);
`
	out, err := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e", script).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if got, want := strings.TrimSpace(string(out)), `{"capped":true,"idle":true,"busy":"server","refused":"nobody, after 1","secs":true}`; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}
