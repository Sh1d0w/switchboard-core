package runner

import (
	"os/exec"
	"strings"
	"testing"
)

func TestTurnEnd(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	script := `
import { turnEnd } from "./turnend.ts";
console.log([
  turnEnd("cancelled", false), // (the plugin's interrupt)
  turnEnd("cancelled", true), // (a Stop, a restart, a refused call)
  turnEnd("end_turn", true), turnEnd("refusal", false), turnEnd(undefined, false),
].join(" "));
`
	out, err := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e", script).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if got, want := strings.TrimSpace(string(out)), "end_turn cancelled end_turn refusal end_turn"; got != want {
		t.Errorf("turnEnd: %q, want %q", got, want)
	}
}
