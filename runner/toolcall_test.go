package runner

import (
	"encoding/json"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

// shellResult (toolcall.ts), on what OpenCode 2.4.3 sends over ACP (captured): a completed
// shell call's {metadata: {status, truncated, exit}}, timed_out from the agent's plugin, and a
// stopped command's {metadata: {shellID}, error}.
func TestShellExit(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	script := `
import { shellResult } from "./toolcall.ts";
console.log(JSON.stringify([
  shellResult({ metadata: { status: "completed", truncated: false, exit: 3 } }),
  shellResult({ metadata: { status: "completed", truncated: false, exit: 0 } }),
  shellResult({ metadata: { status: "completed", truncated: false, exit: 124, timed_out: true } }),
  shellResult({ metadata: { shellID: "sh_24c4620cc001CPhM51bpKSTHG4" }, error: "All fibers interrupted without error" }),
  shellResult({ metadata: {}, error: "Background shell commands aren't available here" }),
  shellResult({ output: "x" }),
  shellResult(undefined),
]));
`
	cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e", script)
	cmd.Dir = "."
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	want := `[{"exit":3},{"exit":0},{"exit":null,"timed_out":true},{"exit":null,"stopped":true},{},{},{}]`
	if got := strings.TrimSpace(string(out)); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// recordOutput (toolcall.ts): a long output keeps its start and its end around the mark the
// advisor reads (internal/core/advisor.go recordCut: change both together); Switchboard's note
// stays whole after it and never takes the end's place; a surrogate pair is never split.
func TestRecordOutput(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	script := `
import { recordOutput } from "./toolcall.ts";
const body = "START" + "x".repeat(10000) + "--- FAIL: TestZ";
const note = "\n\n<switchboard-note key=\"k\">" + "n".repeat(300) + "</switchboard-note>";
const marker = "\n[showing lines 1-1785 of 2000 (last line cut); full output saved to /tmp/tool_abc]";
console.log(JSON.stringify([
  recordOutput("short", 4000),
  recordOutput(body, 4000),
  recordOutput(body + note, 4000),
  recordOutput("a" + "\u{1F600}".repeat(3000), 4000),
  recordOutput("a" + "\n\n<switchboard-note key=\"k\">" + "n".repeat(5000) + "</switchboard-note>", 4000).length,
  recordOutput(body + marker, 4000),
  recordOutput("a" + "\n\n<switchboard-note key=\"k\">" + "n".repeat(5000) + "</switchboard-note>" + marker, 4000),
]));
`
	cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e", script)
	cmd.Dir = "."
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	var got []any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if got[0] != "short" {
		t.Errorf("a short output changed: %v", got[0])
	}
	mark := regexp.MustCompile(`\n…\((\d+) more chars\)…\n`)
	for i, s := range []string{got[1].(string), got[2].(string)} {
		if !strings.HasPrefix(s, "START") || len(mark.FindAllString(s, -1)) != 1 {
			t.Errorf("%d: no start, or not one mark: %q", i, s)
		}
		body := s
		if j := strings.Index(s, "\n\n<switchboard-note"); j >= 0 {
			body = s[:j]
		}
		if !strings.HasSuffix(body, "--- FAIL: TestZ") {
			t.Errorf("%d: the end (the error) is gone: %q", i, s[len(s)-80:])
		}
		m := mark.FindStringSubmatch(s)
		if kept := len([]rune(strings.Replace(body, m[0], "", 1))); kept+atoi(m[1]) != 10020 {
			t.Errorf("%d: kept %d + left out %s isn't the whole", i, kept, m[1])
		}
	}
	if s := got[2].(string); !strings.HasSuffix(s, "</switchboard-note>") {
		t.Errorf("the note isn't kept whole after the output: %q", s[len(s)-80:])
	}
	if s := got[3].(string); strings.ContainsRune(s, utf8.RuneError) {
		t.Error("a surrogate pair was split")
	}
	if n := got[4].(float64); n > 2100 {
		t.Errorf("a long note isn't bounded: %v characters", n)
	}
	// OpenCode's truncation marker survives at the end, even when the note was clipped.
	const marker = "\n[showing lines 1-1785 of 2000 (last line cut); full output saved to /tmp/tool_abc]"
	for _, i := range []int{5, 6} {
		if s := got[i].(string); !strings.HasSuffix(s, marker) {
			t.Errorf("case %d: the truncation marker was dropped: %q", i, s[max(0, len(s)-120):])
		}
	}
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}
