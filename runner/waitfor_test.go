package runner

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// wait_for (waitfor.ts), run by Node: a log line written later, a port that opens later, a
// process that ends, a timeout with the log's last lines, a message that ends the wait, and
// arguments it refuses.
func TestWaitFor(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "build.log")
	script := `
import fs from "node:fs";
import net from "node:net";
import { spawn } from "node:child_process";
import { waitFor } from "./waitfor.ts";
const log = ` + "`" + log + "`" + `;
const no = async () => false;
const out = {};
fs.writeFileSync(log, "> Task :compile\n");
// (each on its own files, side by side: the waits are real)
const oneLog = async () => {
  setTimeout(() => fs.appendFileSync(log, "> Task :test\nBUILD SUCCESSFUL in 3s\n"), 1500);
  out.file = await waitFor({ file: log, pattern: "BUILD (SUCCESSFUL|FAILED)", timeout_seconds: 10 }, no);
  // a job still writing the log (it holds it open): the wait runs to its timeout, or a message
  const writer = spawn("sh", ["-c", "exec 3>>" + log + "; exec sleep 30"]);
  await new Promise((r) => setTimeout(r, 300));
  setTimeout(() => fs.appendFileSync(log, "> Task :slow\n"), 200); // (then quiet for longer than a job that ended is)
  out.timeout = await waitFor({ file: log, pattern: "never-there", timeout_seconds: 7 }, no);
  out.mail = await waitFor({ file: log, pattern: "never-there", timeout_seconds: 60 }, async () => true);
  writer.kill();
};
// a port that opens while the wait runs: find a free one, close it, open it again later
const onePort = async () => {
  const probe = net.createServer();
  await new Promise((r) => probe.listen(0, "127.0.0.1", r));
  const port = probe.address().port;
  await new Promise((r) => probe.close(r));
  const srv = net.createServer();
  setTimeout(() => srv.listen(port, "127.0.0.1"), 1500);
  out.port = await waitFor({ port, timeout_seconds: 10 }, no);
  srv.close();
};
// a line already in a log written with >> (an earlier run): found, and said to be old
const oldLine = async () => {
  const old = log + ".old";
  fs.writeFileSync(old, "BUILD FAILED in 9s\n");
  out.old = await waitFor({ file: old, pattern: "BUILD (SUCCESSFUL|FAILED)", timeout_seconds: 5 }, no);
};
// a progress bar's carriage returns: the line still matches
const returns = async () => {
  const cr = log + ".cr";
  fs.writeFileSync(cr, "");
  setTimeout(() => fs.appendFileSync(cr, "10%\r50%\r100%\r\nDONE\r\n"), 1200);
  out.cr = await waitFor({ file: cr, pattern: "^DONE$", timeout_seconds: 5 }, no);
};
// a FIFO isn't waited on
const aFifo = async () => {
  const fifo = log + ".fifo";
  await new Promise((r) => spawn("mkfifo", [fifo]).on("exit", r));
  out.fifo = await waitFor({ file: fifo, pattern: "x", timeout_seconds: 3 }, no);
};
const aProcess = async () => {
  const p = spawn("sleep", ["1.5"]);
  out.pid = await waitFor({ pid: p.pid, timeout_seconds: 10 }, no);
};
// a job that ended before the wait, without the line (its ERROR: in capitals, a pattern in
// lower case): said after 10 s, with its last lines and the case hint, as what's seen
const endedBefore = async () => {
  const ended = log + ".ended";
  fs.writeFileSync(ended, "linuxdeploy\nERROR: No such file or directory: false\n");
  out.ended = await waitFor({ file: ended, pattern: "error|failed", timeout_seconds: 60 }, no);
  out.icase = await waitFor({ file: ended, pattern: "error|failed", ignore_case: true, timeout_seconds: 5 }, no);
};
// a job that writes the log during the wait and ends without the line: 3 s after its end
const endsDuring = async () => {
  const during = log + ".during";
  fs.writeFileSync(during, "");
  spawn("sh", ["-c", "exec >>" + during + "; echo compiling; sleep 2; echo ERROR: boom"]);
  out.during = await waitFor({ file: during, pattern: "BUILD", timeout_seconds: 60 }, no);
};
// a stale log whose job opens it only later ((a && b > log) &): not taken for ended
const opensLate = async () => {
  const late = log + ".late";
  fs.writeFileSync(late, "old run: BUILD FAILED\n");
  spawn("sh", ["-c", "sleep 4; echo 'new run: BUILD SUCCESSFUL' > " + late]);
  out.late = await waitFor({ file: late, pattern: "new run", timeout_seconds: 60 }, no);
};
await Promise.all([oneLog, onePort, oldLine, returns, aFifo, aProcess, endedBefore, endsDuring, opensLate].map((f) => f()));
out.none = await waitFor({}, no);
out.two = await waitFor({ port: 80, pid: 5 }, no);
out.nopattern = await waitFor({ file: log }, no);
out.badre = await waitFor({ file: log, pattern: "(" }, no);
console.log(JSON.stringify(out));
`
	cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e", script)
	cmd.Dir = "."
	raw, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	var out map[string]struct {
		Text    string
		IsError bool
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	check := func(k string, isErr bool, want ...string) {
		t.Helper()
		r := out[k]
		if r.IsError != isErr {
			t.Errorf("%s: error=%v: %s", k, r.IsError, r.Text)
		}
		for _, w := range want {
			if !strings.Contains(r.Text, w) {
				t.Errorf("%s: no %q in %q", k, w, r.Text)
			}
		}
	}
	check("file", false, "Matched after ", "s: BUILD SUCCESSFUL in 3s", "Last lines of", "> Task :test")
	check("port", false, "accepts connections (after ")
	if strings.Contains(out["port"].Text, "after 0s") {
		t.Error("the port was open before the wait: closed-to-open isn't tested")
	}
	check("old", false, "Matched after 0s (already in the log when the wait started; the log last changed 0s before", "BUILD FAILED in 9s")
	check("cr", false, "Matched after", ": DONE")
	check("fifo", true, "isn't a regular file")
	if strings.Contains(out["file"].Text, "before the wait started") {
		t.Error("a line written during the wait was called old")
	}
	check("pid", false, "has ended")
	check("timeout", false, "Timed out after 7s: no line matching /never-there/", "BUILD SUCCESSFUL in 3s")
	check("ended", false, "hasn't changed since", "before this wait started, and nothing in this container has it open for writing", "(the pattern is case-sensitive", "if it hasn't opened its log yet, call wait_for again", "ERROR: No such file")
	check("during", false, "nothing in this container has", "most likely ended, without a line matching /BUILD/", "ERROR: boom")
	check("late", false, "Matched after", ": new run: BUILD SUCCESSFUL")
	// (stopped on its own, not before its quiet time and not at the 60 s timeout; how soon after
	// depends on the machine's load)
	for k, min := range map[string]int{"ended": 10, "during": 3} {
		var secs int
		if _, err := fmt.Sscanf(out[k].Text, "Stopped after %ds", &secs); err != nil || secs < min || secs >= 60 {
			t.Errorf("%s: %q, want a stop after %ds or more, before the timeout", k, out[k].Text, min)
		}
	}
	check("icase", false, "Matched after 0s", ": ERROR: No such file")
	check("mail", false, "Stopped waiting after", "a message is waiting for you")
	check("none", true, "exactly one of")
	check("two", true, "exactly one of")
	check("nopattern", true, "needs a pattern")
	check("badre", true, "isn't a regular expression")
	if strings.Contains(out["mail"].Text, "after 60") {
		t.Error("the message didn't end the wait early")
	}
}

// The log's last lines that come with every wait_for answer stay short, whatever the output
// looks like: a progress bar's thousands of \r redraws, or very long lines (the agent pays for
// this text on every call).
func TestWaitForTailStaysShort(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	log := filepath.Join(t.TempDir(), "build.log")
	script := `
import fs from "node:fs";
import { waitFor } from "./waitfor.ts";
const log = ` + "`" + log + "`" + `;
const bar = Array.from({ length: 400 }, (_, i) => "progress " + i + "% " + "#".repeat(i)).join("\r");
fs.writeFileSync(log, "> Task :compile\n" + bar + "\nwarning: " + "w".repeat(5000) + "\n");
const r = await waitFor({ file: log, pattern: "NEVER", timeout_seconds: 1 }, async () => false);
console.log(JSON.stringify({ len: r.text.length, last: r.text.includes("progress 399%"), clipped: r.text.includes("w…") }));
`
	cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e", script)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	var got struct {
		Len           int
		Last, Clipped bool
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if got.Len > 2600 || !got.Last || !got.Clipped {
		t.Errorf("tail: %s", out)
	}
}
