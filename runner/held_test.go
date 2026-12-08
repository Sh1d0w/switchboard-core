package runner

import (
	"os/exec"
	"strings"
	"testing"
)

// holdAfterTurn (held.ts), run by Node as the runner is: what a turn's end does, for the
// /compact and /clear that arrived during it.
func TestHoldAfterTurn(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	script := `
import { holdAfterTurn } from "./held.ts";
const run = (...types) => { const held = []; for (const type of types) holdAfterTurn(held, { type }); return held.map((c) => c.type).join(",") || "-"; };
console.log([
  run("compact", "compact"),
  run("clear", "clear"),
  run("compact", "clear"),
  run("clear", "compact"),
  run("compact", "clear", "compact", "clear"),
].join(" "));
`
	cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e", script)
	cmd.Dir = "."
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	// twice: once; compact then clear: the clear only; clear then compact: the clear only
	want := "compact clear clear clear clear"
	if got := strings.TrimSpace(string(out)); got != want {
		t.Errorf("held %q, want %q", got, want)
	}
}
