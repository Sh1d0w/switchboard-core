package runner

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The outbox (outbox.ts), run by Node as the runner is: events keep their order, one waiting
// for its fingerprint holds those after it; and the MCP server's flushRunner, before a
// report, gets its answer only once every event held then is sent, the fingerprint the tool
// call was waiting for included (else the report's run line could miss the latest run).
// Without the runner's socket it goes on at once.
func TestOutboxFlushBeforeReport(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	sock := filepath.Join(t.TempDir(), "flush.sock")
	script := `
import { Outbox, flushRunner } from "./outbox.ts";
const sent = [];
const ob = new Outbox(async (batch) => { sent.push(batch.map((e) => e.type + (e.payload.tree ? ":" + e.payload.tree : ""))); });
const srv = ob.serveFlush(process.argv[1]);
await new Promise((r) => setTimeout(r, 50));
ob.emit("tool_call", { title: "go test" });
// a test run whose fingerprint takes 400 ms: the report comes right after it
ob.emitWith("tool_call", { title: "npm test" }, new Promise((r) => setTimeout(() => r({ tree: "t2" }), 400)));
ob.emit("assistant_text", { text: "done" });
const t0 = Date.now();
const ok = await flushRunner(process.argv[1]);
const waited = Date.now() - t0;
const atReport = JSON.stringify(sent);
const none = await flushRunner(process.argv[1] + ".missing", 300);
srv.close();
console.log(JSON.stringify({ ok, atReport, none, waited: waited >= 300 && waited < 3000 }));
process.exit(0);
`
	cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e", script, sock)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	want := `{"ok":true,"atReport":"[[\"tool_call\"],[\"tool_call:t2\",\"assistant_text\"]]","none":false,"waited":true}`
	if got := strings.TrimSpace(string(out)); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}
