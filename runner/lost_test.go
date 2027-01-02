package runner

import (
	"encoding/json"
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

func runLost(t *testing.T, script string, args ...string) []string {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	out, err := exec.Command(node, append([]string{"--experimental-strip-types", "--no-warnings", "--input-type=module", "-e", script, "--"}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	var got []string
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return got
}

// ExitWatch (lost.ts) on a stand-in process and a clock the test moves: the reason comes with
// the exit or with the deadline, never later.
func TestLostReason(t *testing.T) {
	got := runLost(t, `
import { EventEmitter } from "node:events";
import { PassThrough } from "node:stream";
import { mock } from "node:test";
import { EXIT_WAIT_MS, ExitWatch } from "./lost.ts";
mock.timers.enable({ apis: ["setTimeout"] });
const turn = () => new Promise((r) => setImmediate(r)); // (not mocked: streams and promises go on)
const LINE = "opencode acp: server exited unexpectedly (signal SIGKILL)\n";
const out = [];
async function run(steps) {
  const p = Object.assign(new EventEmitter(), { stderr: new PassThrough() });
  const w = new ExitWatch(p);
  const io = { p, err: async (s) => (p.stderr.write(s), await turn()), tick: async (ms) => (mock.timers.tick(ms), await turn()), w };
  let said = "(waiting)";
  io.ask = () => void w.reason().then((r) => (said = r));
  io.said = () => said;
  await steps(io);
  await turn();
  out.push(said);
}
// printed and gone after the request failed
await run(async ({ p, err, ask, tick }) => { await err("a warning\n"); ask(); await tick(40); await err(LINE); p.emit("exit", 1, null); p.emit("close"); });
// gone before it was asked
await run(async ({ p, err, ask }) => { await err(LINE); p.emit("exit", 1, null); p.emit("close"); await turn(); ask(); });
// the exit is seen before its last line is read
await run(async ({ p, err, ask }) => { ask(); p.emit("exit", 1, null); await err(LINE); p.emit("close"); });
// something it left holds its stderr open
await run(async ({ p, err, ask, tick }) => { ask(); await err(LINE); p.emit("exit", 1, null); await turn(); await tick(200); });
// no line: how it exited
await run(async ({ p, ask }) => { ask(); p.emit("exit", null, "SIGKILL"); p.emit("close"); });
// it stays: waited for to the deadline, no longer, and an older line isn't the reason
await run(async ({ err, ask, tick, said }) => { await err("a warning\n"); ask(); await tick(EXIT_WAIT_MS - 1); out.push(said()); await tick(1); });
// it stays, but said why
await run(async ({ err, ask, tick }) => { await err("a warning\n"); ask(); await err(LINE); await tick(EXIT_WAIT_MS); });
// killed, with only an older line to show: how it exited tells
await run(async ({ p, err, ask }) => { await err("a warning\n"); ask(); p.emit("exit", null, "SIGKILL"); p.emit("close"); });
// a stack trace, in colour: the error, not its last frame
await run(async ({ p, err, ask }) => { ask(); await err("\x1b[31mError: no space left\x1b[0m\r\n    at foo (a.js:1:1)\n    at bar (a.js:2:2)\n"); p.emit("exit", 1, null); p.emit("close"); });
// still running, and only the frames came during the wait
await run(async ({ err, ask, tick }) => { await err("Error: boom\n"); ask(); await err("    at foo (a.js:1:1)\n"); await tick(EXIT_WAIT_MS); });
// an error printed with its properties, after progress redrawn on one line
await run(async ({ p, err, ask }) => { ask(); await err("at 50%\rat 100%\r\u202eError: boom {\n  code: 1\n}\n"); p.emit("exit", 1, null); p.emit("close"); });
// two requests failed at once: both hear
await run(async ({ p, w, err, ask }) => { ask(); const two = w.reason(); await err(LINE); p.emit("exit", 1, null); p.emit("close"); out.push(await two); });
console.log(JSON.stringify([...out, String(EXIT_WAIT_MS)]));
`)
	const wrote = "; its last line: opencode acp: server exited unexpectedly (signal SIGKILL)"
	const line, running = "opencode exited (1)" + wrote, "opencode is still running"
	want := []string{line, line, line, line, "opencode exited (SIGKILL)", "(waiting)", running, running + wrote,
		"opencode exited (SIGKILL); its last line: a warning", "opencode exited (1); its last line: Error: no space left", running, "opencode exited (1); its last line: Error: boom {", line, line, "1000"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

// containerNote (lost.ts) on copies of a container's cgroup and /proc.
func TestContainerNote(t *testing.T) {
	dir := t.TempDir()
	write := func(files map[string]string) string {
		t.Helper()
		root, err := os.MkdirTemp(dir, "")
		if err != nil {
			t.Fatal(err)
		}
		for name, text := range files {
			p := filepath.Join(root, name)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return root
	}
	cgroup := func(pids, pidsHit, oom, oomKill string) string {
		return write(map[string]string{
			"pids.current": pids + "\n", "pids.max": "2048\n", "pids.events": "max " + pidsHit + "\n",
			"memory.current": "8482560410\n", "memory.max": "8589934592\n",
			"memory.events":       "low 0\nhigh 0\nmax 31\noom " + oom + "\noom_kill " + oomKill + "\noom_group_kill 0\n",
			"memory.stat":         "anon 7000000000\nfile 1288490188\ninactive_file 1000000000\nactive_file 288490188\n",
			"memory.swap.current": "536870912\n", "memory.swap.max": "2147483648\n",
			"io.pressure":     "some avg10=82.10 avg60=74.51 avg300=26.52 total=476373421\nfull avg10=0.26 avg60=3.60 avg300=25.75 total=468365927\n",
			"memory.pressure": "some avg10=0.00 avg60=0.02 avg300=1.85 total=40604846\nfull avg10=0.00 avg60=0.02 avg300=1.82 total=40246799\n",
		})
	}
	proc := write(map[string]string{
		"1/status":   "Name:\tdocker-init\nVmRSS:\t     704 kB\nThreads:\t1\n",
		"7/status":   "Name:\tMainThread\nVmRSS:\t  102400 kB\nThreads:\t7\n",
		"90/status":  "Name:\tjava\nVmPeak:\t 9000000 kB\nVmRSS:\t 4718592 kB\nThreads:\t210\n",
		"91/status":  "Name:\tjava\nVmRSS:\t  512000 kB\nThreads:\t1602\n",
		"92/status":  "Name:\ta b;[x]\nVmRSS:\t  2048 kB\nThreads:\t1\n",
		"93/status":  "Name:\tdefunct\nState:\tZ (zombie)\nThreads:\t1\n",
		"94/cmdline": "", // (it ended as it was read)
		"self/x":     "",
	})
	if err := os.Symlink("/usr/local/bin/node (deleted)", filepath.Join(proc, "7", "exe")); err != nil {
		t.Fatal(err)
	}
	got := runLost(t, `
import { containerNote, counters } from "./lost.ts";
const [start, full, oom, outside, bare, empty, proc] = process.argv.slice(1);
const before = counters(start);
console.log(JSON.stringify([
  containerNote(before, full, proc),
  containerNote(before, oom, empty),
  containerNote(before, outside, empty),
  containerNote(before, start, empty),
  containerNote(undefined, oom, empty),
  containerNote(before, bare, empty),
  containerNote(before, empty, proc + "/none"),
  String(counters(empty)),
]));
`, cgroup("70", "2", "1", "1"), cgroup("2048", "16", "1", "1"), cgroup("300", "2", "2", "2"), cgroup("300", "2", "1", "4"),
		write(map[string]string{"pids.current": "70\n", "pids.max": "max\n"}), write(nil), proc)
	const mem = "; memory 7.9 GiB of 8.0 GiB (1.2 GiB of it file cache, swap 512 MiB of 2.0 GiB); time some work waited in the last minute: disk 75%, memory 0%."
	want := []string{
		"Container: 2,048 of 2,048 processes and threads (limit hit 14 times this turn); none killed for memory this turn" + mem +
			"\nBiggest of 6 processes: java 4.5 GiB (210 threads), java 500 MiB (1,602 threads), node 100 MiB (7 threads), a_b__x_ 2 MiB (1 thread), docker-init 1 MiB (1 thread)." +
			"\nMost threads: java, 1,812 in 2 processes.",
		"Container: 300 of 2,048 processes and threads (limit not hit this turn); 1 process killed for memory this turn" + mem,
		"Container: 300 of 2,048 processes and threads (limit not hit this turn); 3 processes killed for memory this turn, by a limit outside the container" + mem,
		"Container: 70 of 2,048 processes and threads (limit not hit this turn); none killed for memory this turn" + mem,
		"Container: 300 of 2,048 processes and threads (limit hit 2 times since the container started); 2 processes killed for memory since the container started" + mem,
		"Container: 70 processes and threads.",
		"",
		"undefined",
	}
	for i := range want {
		if i >= len(got) || got[i] != want[i] {
			t.Errorf("%d: got  %q\n   want %q", i, got[min(i, len(got)-1)], want[i])
		}
	}
}

// A stand-in "opencode acp", as the real one behaves when its server ends (held to it by
// internal/core TestACPSaysWhyItsServerEnded). FAKE: the process, counted from 1, and the method
// that finds the server gone, "1 session/prompt"; "stays" after it: it never exits.
const fakeOpenCode = `#!/usr/bin/env node
const fs = require("fs");
const n = fs.existsSync(process.env.FAKE_N) ? Number(fs.readFileSync(process.env.FAKE_N, "utf8")) + 1 : 1;
fs.writeFileSync(process.env.FAKE_N, String(n));
const send = (m) => process.stdout.write(JSON.stringify({ jsonrpc: "2.0", ...m }) + "\n");
require("readline").createInterface({ input: process.stdin }).on("line", (line) => {
  const m = JSON.parse(line);
  if (m.id === undefined) return;
  const fail = process.env.FAKE.split(",").find((f) => f.startsWith(n + " " + m.method));
  if (!fail) return send({ id: m.id, result: { sessionId: "s1", stopReason: "end_turn" } });
  send({ id: m.id, error: { code: -32603, message: "Internal error: OpenCode server is unavailable", data: { errorName: "ServerUnavailable" } } });
  if (fail.endsWith("stays")) return;
  setTimeout(() => {
    process.stderr.write("opencode acp: server exited unexpectedly (signal SIGKILL)\n");
    process.exit(1);
  }, 40);
});
`

// The runner itself (main.ts): a turn whose OpenCode is lost says why and how the container
// stood, and the next message is answered in the same session.
func TestRunnerSaysWhyOpenCodeEnded(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	const lost = "Internal error: OpenCode server is unavailable"
	const why = lost + ": opencode exited (1); its last line: opencode acp: server exited unexpectedly (signal SIGKILL)"
	for _, tc := range []struct {
		name, fake string
		wait       string   // ms, in place of the runner's second: no case races the clock
		want       []string // the events, an error's first line
	}{
		{"in the turn", "1 session/prompt", "60000", []string{"agent error: " + why, "error", "resumed", "end_turn"}},
		{"as it resumes", "1 session/prompt,2 session/load", "60000", []string{"agent error: " + why, "error", "runner: " + why, "resumed", "end_turn"}},
		{"it never exits", "1 session/prompt stays", "1", []string{"agent error: " + lost + ": opencode is still running", "error"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, err := os.MkdirTemp("", "sbl") // (short: a socket's path is limited)
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(dir)
			if err := os.WriteFile(filepath.Join(dir, "opencode"), []byte(fakeOpenCode), 0o755); err != nil {
				t.Fatal(err)
			}
			l, err := net.Listen("unix", filepath.Join(dir, "ctl.sock"))
			if err != nil {
				t.Fatal(err)
			}
			type event struct {
				Type    string
				Payload struct {
					Message, State string
					StopReason     string `json:"stop_reason"`
				}
			}
			events, prompts := make(chan event, 100), make(chan string, 2)
			prompts <- `{"type":"prompt","text":"one"}`
			prompts <- `{"type":"prompt","text":"two"}`
			srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch p := strings.TrimPrefix(r.URL.Path, "/consult/tl1"); {
				case p == "/hello":
					_, _ = w.Write([]byte(`{}`))
				case p == "/events":
					var batch []event
					_ = json.NewDecoder(r.Body).Decode(&batch)
					for _, ev := range batch {
						events <- ev
					}
				case p == "/next" && r.URL.Query().Get("idle") == "1":
					select {
					case m := <-prompts:
						_, _ = w.Write([]byte(m))
					case <-r.Context().Done():
					}
				case p == "/next": // (a turn is under way: nothing for it)
					<-r.Context().Done()
				default:
					w.WriteHeader(http.StatusNoContent)
				}
			})}
			go func() { _ = srv.Serve(l) }()
			defer srv.Close()

			// (/sb/cfg and /work are the container's)
			cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e", `
import cp from "node:child_process";
import fs from "node:fs";
import { syncBuiltinESMExports } from "node:module";
const dir = process.env.HOME;
const { spawn } = cp;
const { readFileSync } = fs;
const { setTimeout } = globalThis;
globalThis.setTimeout = (f, ms, ...a) => setTimeout(f, new Error().stack.includes("/lost.ts") ? Number(process.env.FAKE_WAIT) : ms, ...a);
cp.spawn = (c, a, o) => spawn(c, a, { ...o, cwd: dir });
fs.readFileSync = (p, ...a) => (p === "/sb/cfg/mounts.json" ? JSON.stringify([{ src: "../.." + dir, path: dir }]) : readFileSync(p, ...a));
syncBuiltinESMExports();
await import("./main.ts");`)
			cmd.Env = append(os.Environ(), "SB_GUEST=tl1", "SB_SOCK_DIR="+dir, "SB_RUNNER_FLUSH="+filepath.Join(dir, "flush.sock"),
				"SB_RUNNER_TOOLS="+filepath.Join(dir, "tools.sock"), "SB_REPOS=[]", "HOME="+dir, "TMPDIR="+dir,
				"PATH="+dir+":"+os.Getenv("PATH"), "FAKE="+tc.fake, "FAKE_WAIT="+tc.wait, "FAKE_N="+filepath.Join(dir, "n"))
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			out := &strings.Builder{}
			cmd.Stdout, cmd.Stderr = out, out
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			stop := func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); _ = cmd.Wait() }
			defer stop()

			var got []string
			for late := time.After(30 * time.Second); len(got) < len(tc.want); {
				select {
				case ev := <-events:
					said := ev.Payload.StopReason
					switch {
					case ev.Type == "error":
						first, note, _ := strings.Cut(ev.Payload.Message, "\n")
						if !strings.Contains(note, "Biggest of ") {
							t.Errorf("no container note: %q", ev.Payload.Message)
						}
						said = first
					case ev.Type == "runner" && ev.Payload.State == "resumed":
						said = "resumed"
					}
					if said != "" {
						got = append(got, said)
					}
				case <-late:
					stop()
					t.Fatalf("got %q, want %q: %s", got, tc.want, out)
				}
			}
			if strings.Join(got, "|") != strings.Join(tc.want, "|") {
				t.Errorf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
}
