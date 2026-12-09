package runner

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fixShellAll(t *testing.T, cmds []string) []map[string]any {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	in, _ := json.Marshal(cmds)
	script := `import { fixShell } from "./shellfix.ts";
const cmds = ` + string(in) + `;
console.log(JSON.stringify(cmds.map((c) => fixShell(c))));`
	cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e", script)
	cmd.Dir = "."
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	var res []map[string]any
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return res
}

// The commands agents wrote (from the live server's logs), and what runs instead.
func TestFixShell(t *testing.T) {
	cases := []struct{ in, want string }{
		// a backgrounded list whose last command writes to a file: grouped, detached
		{`cd /work/app && setsid nohup ./gradlew assembleDebug --console=plain > /work/.scratch/a.log 2>&1 < /dev/null & disown; sleep 3; echo started`,
			`( cd /work/app && setsid nohup ./gradlew assembleDebug --console=plain > /work/.scratch/a.log 2>&1 < /dev/null ) > /dev/null 2>&1 < /dev/null & disown; sleep 3; echo started`},
		{`PATH=~/jdk/bin:$PATH && nohup ./gradlew test > /work/.scratch/b.log 2>&1 &`,
			`( PATH=~/jdk/bin:$PATH && nohup ./gradlew test > /work/.scratch/b.log 2>&1 ) > /dev/null 2>&1 < /dev/null &`},
		{"echo hi; cd build && make -j4 >> make.log 2>&1 &\ntail -1 make.log",
			"echo hi; ( cd build && make -j4 >> make.log 2>&1 ) > /dev/null 2>&1 < /dev/null &\ntail -1 make.log"},
		{`cd srv && npm run dev &> /tmp/dev.log & sleep 5; curl -s localhost:3000`,
			`( cd srv && npm run dev &> /tmp/dev.log ) > /dev/null 2>&1 < /dev/null & sleep 5; curl -s localhost:3000`},
		// left alone: a single command, already grouped, output meant for the result, waited for, a pipeline, a here-document
		{`setsid nohup ./gradlew test > b.log 2>&1 < /dev/null &`, ""},
		{`(cd app && make > m.log 2>&1) > /dev/null 2>&1 &`, ""},
		{`cd app && go test ./... &`, ""},
		{`cd a && go test ./... > a.log & cd b && go test ./... > b.log & wait; cat a.log b.log`, ""},
		{`cd app && make 2>&1 | grep -v warn > m.log &`, ""},
		{"cd app && cat > x.sh <<'EOF'\nrun &\nEOF", ""},
		{`echo "a && b > c &"`, ""},
		{`go build ./... 2>&1 >/dev/null && echo ok`, ""},
		// left alone (from a review): output to /dev/stderr, loops and conditions, a substitution in double quotes
		{`cd x && make > /dev/stderr &`, ""},
		{`for i in 1 2; do a && b > log & done`, ""},
		{`if x; then cd a && b > log & fi`, ""},
		{`echo "$(echo "x; cd d && make > log &")"`, ""},
		// pkill / pgrep -f: left as written (the plugin runs commands from a file: wrapCommand)
		{`pkill -f "GradleDaemon" ; sleep 1; echo done`, ""},
		{`pgrep -af switchboardd | head`, ""},
		// a list whose last command sends only its standard output to the log: its errors join it
		{`cd . && npm run build > build.log &`, `( cd . && npm run build > build.log 2>&1 ) > /dev/null 2>&1 < /dev/null &`},
		{`cd . && make > m.log 2> err.log &`, `( cd . && make > m.log 2> err.log ) > /dev/null 2>&1 < /dev/null &`},
	}
	var ins []string
	for _, c := range cases {
		ins = append(ins, c.in)
	}
	res := fixShellAll(t, ins)
	for i, c := range cases {
		got, _ := res[i]["command"].(string)
		notes, _ := res[i]["notes"].([]any)
		want := c.want
		if want == "" {
			want = c.in
			if len(notes) != 0 {
				t.Errorf("%q: notes %v", c.in, notes)
			}
		} else if len(notes) != 1 || !strings.Contains(notes[0].(string), "(Note: `") {
			t.Errorf("%q: notes %v", c.in, notes)
		}
		if got != want {
			t.Errorf("%q\n got  %q\n want %q", c.in, got, want)
		}
	}
}

// What the fixes are for, run the way the shell tool runs a command (bash -c, its output
// piped, waiting until the pipes close): the backgrounded list holds the call until the job
// ends, the fixed one returns at once with the job still running; pkill -f kills the shell
// running it as bash -c, and not as the plugin runs it (wrapCommand: from a file), in every
// form the old rewrite couldn't read.
func TestFixShellRuns(t *testing.T) {
	if testing.Short() {
		t.Skip("runs commands for seconds")
	}
	dir := t.TempDir()
	build := filepath.Join(dir, "build.sh")
	_ = os.WriteFile(build, []byte("#!/bin/bash\nsleep 3\necho built\n"), 0o755)
	_ = os.Mkdir(filepath.Join(dir, "d"), 0o755)
	run := func(cmd string) (string, time.Duration) {
		t0 := time.Now()
		out, _ := exec.Command("bash", "-c", cmd).Output() // (Output waits for the pipe to close, as the tool does)
		return string(out), time.Since(t0)
	}
	bg := "cd " + dir + "/d && setsid nohup " + build + " > " + dir + "/b.log 2>&1 < /dev/null & echo started"
	pk := "pkill -f sleeper77; echo after"
	sleeper := func() *exec.Cmd { // (started by an earlier command: its name isn't in this one)
		c := exec.Command("bash", "-c", "exec -a sleeper77 sleep 30")
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		until(t, "sleeper77 running under its name", func() bool { // (pkill -f finds it only then)
			b, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", c.Process.Pid))
			return strings.HasPrefix(string(b), "sleeper77\x00")
		})
		return c
	}
	res := fixShellAll(t, []string{bg})
	if _, took := run(bg); took < 2500*time.Millisecond {
		t.Fatalf("the original returned in %v: no hang to fix", took)
	}
	out, took := run(res[0]["command"].(string))
	if took > time.Second || !strings.Contains(out, "started") {
		t.Fatalf("fixed: %q in %v", out, took)
	}
	until(t, "the detached job to finish", func() bool {
		b, _ := os.ReadFile(filepath.Join(dir, "b.log"))
		return strings.Contains(string(b), "built")
	})
	s1 := sleeper()
	defer func() { _ = s1.Process.Kill(); _, _ = s1.Process.Wait() }()
	if out, _ := run(pk); strings.Contains(out, "after") {
		t.Fatalf("pkill -f didn't kill its own shell here: %q", out)
	}
	for _, c := range []struct{ cmd, want string }{
		{pk, "after"},
		{"pgrep -f sleeper77 >/dev/null && echo running; pkill -f sleeper77; echo sleeper77 gone", "running\nsleeper77 gone"}, // (a redirect, the pattern again later)
		{"cat <<'EOF' >/dev/null\nx\nEOF\nfor i in 1; do kill $(pgrep -f sleeper77); done; echo after", "after"},              // (a here-document, $(pgrep) in a loop)
	} {
		s2 := sleeper()
		out, _ := run(wrapped(t, c.cmd, dir))
		if strings.TrimSpace(out) != c.want {
			_ = s2.Process.Kill()
			t.Fatalf("%q from a file: %q, want %q", c.cmd, out, c.want)
		}
		if st, _ := s2.Process.Wait(); st == nil || st.Exited() { // (and it still killed what it was meant to: by a signal)
			t.Fatalf("%q left the process running: %v", c.cmd, st)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".sb-shell-*")); len(left) != 0 {
		t.Errorf("script files left behind: %v", left)
	}
}

// wrapped is the line the plugin runs for cmd (wrapCommand), its script file in dir.
func wrapped(t *testing.T, cmd, dir string) string {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	plugin, _ := filepath.Abs("opencode-plugin/index.ts")
	c := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e",
		`import { wrapCommand } from "`+plugin+`"; process.stdout.write(wrapCommand(process.argv[1], "bash", 30, process.argv[2]))`, cmd, dir)
	out, err := c.Output()
	if err != nil || !strings.Contains(string(out), dir) {
		t.Fatalf("wrapCommand: %v: %s", err, out)
	}
	return string(out)
}

// A piped check whose pipelines all end in tail, tee or cat gets pipefail, without a note: its
// exit is then its own. Anything else stays as written.
func TestFixShellPipefail(t *testing.T) {
	const pf = "set -o pipefail; "
	cases := []struct{ in, want string }{
		{`cd /work/app && go test ./... 2>&1 | tail -20`, pf + `cd /work/app && go test ./... 2>&1 | tail -20`},
		{`  npm test |& tee /work/.scratch/t.log | tail -5`, pf + `npm test |& tee /work/.scratch/t.log | tail -5`},
		{`make 2>&1 | cat; echo finished`, pf + `make 2>&1 | cat; echo finished`},
		// left alone: head or grep (SIGPIPE, no match), a pipe it can't see whole, pipefail set, no pipe, a loop
		{`go test ./... | head -40`, ""},
		{`go test ./... 2>&1 | grep FAIL`, ""},
		{`yes | head -1 && go test ./... | tail`, ""},
		{`(yes | head -1) && go test ./... | tail`, ""},
		{`echo $(ls | head -1) | tail`, ""},
		{`set -o pipefail; go test | tail`, ""},
		{`set -e; grep x f | tail -1; go build`, ""},
		{`set -eu; go test | tail`, ""},
		{`go test ./...`, ""},
		{`grep -rn TODO . | tail -5 && go build ./...`, ""}, // (a grep that finds nothing would skip the build)
		{`go test ./... | tail -3 || echo failed`, ""},
		{`for d in a b; do go test ./$d | tail -3; done`, ""},
		{`echo "a | b" && go vet`, ""},
	}
	var ins []string
	for _, c := range cases {
		ins = append(ins, c.in)
	}
	res := fixShellAll(t, ins)
	for i, c := range cases {
		got, _ := res[i]["command"].(string)
		if notes, _ := res[i]["notes"].([]any); len(notes) != 0 {
			t.Errorf("%q: notes %v", c.in, notes)
		}
		want := c.want
		if want == "" {
			want = c.in
		}
		if got != want {
			t.Errorf("%q\n got  %q\n want %q", c.in, got, want)
		}
	}
	// run: the failing check's exit is its own now, and what follows a pipe with ; still runs
	res = fixShellAll(t, []string{`false | tail -1`, `false | tail -1; echo after`})
	for i, want := range []string{"exit 1:", "exit 0:after"} {
		cmd, _ := res[i]["command"].(string)
		out, err := exec.Command("bash", "-c", cmd).Output()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
		if got := fmt.Sprintf("exit %d:%s", code, strings.TrimSpace(string(out))); got != want {
			t.Errorf("%q: %s, want %s", cmd, got, want)
		}
	}
}

// until polls cond until it holds, failing the test after 10 s.
func until(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}
