package runner

import (
	"os/exec"
	"strings"
	"testing"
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
