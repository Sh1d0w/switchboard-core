package runner

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The tool list's sync (toolsync.ts), run by Node as the MCP server is: nothing is announced
// before OpenCode's first list, nor when the list stands still; a changed list is announced
// and the sync (the runner's syncTools over the socket too) ends only once OpenCode has read
// it again, or after its wait when it never does (not waited for again for that list); a sync
// that throws doesn't break the next one. Without the MCP server's socket the runner
// goes on at once.
func TestToolSyncRelist(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	sock := filepath.Join(t.TempDir(), "tools.sock")
	script := `
import { ToolSync, syncTools } from "./toolsync.ts";
let tools = [{ name: "a" }];
let notes = 0, lists = 0, opencodeRelists = true;
const ts = new ToolSync(async () => tools, () => {
  notes++;
  if (opencodeRelists) setTimeout(() => { lists++; void ts.list(); }, 100); // (OpenCode: debounced, then relisted)
}, 600);
const out = {};
await ts.sync();
out.beforeList = notes;
await ts.list();
await ts.sync();
out.unchanged = notes;
tools = [{ name: "a" }, { name: "record" }];
const srv = ts.serve(process.argv[1]);
await new Promise((r) => setTimeout(r, 50));
out.viaSocket = await syncTools(process.argv[1]);
out.announced = notes;
out.relistedFirst = lists === 1;
await ts.sync();
out.again = notes;
opencodeRelists = false;
tools = [{ name: "a" }];
const t0 = Date.now();
await ts.sync();
out.gaveUp = Date.now() - t0 >= 550 && notes === 2;
const t1 = Date.now();
await ts.sync();
out.notAgain = Date.now() - t1 < 300 && notes === 2;
const broken = new ToolSync(async () => tools, () => { throw new Error("stdout closed"); }, 100);
await broken.list();
tools = [{ name: "a" }, { name: "video" }];
await broken.sync();
tools = [{ name: "b" }];
await broken.sync();
out.survivesThrow = true;
out.missing = await syncTools(process.argv[1] + ".missing", 300);
srv.close();
console.log(JSON.stringify(out));
process.exit(0);
`
	cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e", script, sock)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	want := `{"beforeList":0,"unchanged":0,"viaSocket":true,"announced":1,"relistedFirst":true,"again":1,"gaveUp":true,"notAgain":true,"survivesThrow":true,"missing":false}`
	if got := strings.TrimSpace(string(out)); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}
