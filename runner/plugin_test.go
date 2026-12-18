package runner

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
)

// The agent's plugin takes mail into a tool result only when the result leaves room for the
// server's largest handover: a near-cap result (bytes or lines) gets no /interject call, so
// its mail stays pending for the next result or the next turn (OpenCode re-bounds after
// execute.after).
func TestPluginSkipsInterjectOnNearCapResult(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	script := `
import http from "node:http";
import plugin from "./opencode-plugin/index.ts";
const sock = process.env.SB_SOCK_DIR + "/ctl.sock";
let calls = 0;
const urls = [];
const srv = http.createServer((req, res) => {
  calls++;
  urls.push(req.url);
  res.setHeader("Content-Type", "application/json");
  res.end(JSON.stringify({ text: "\n\n<switchboard-note key=\"k\">MAIL</switchboard-note>" }));
});
await new Promise((r) => srv.listen(sock, r));
let hook;
const ctx = { tool: { transform: async () => {}, hook: async (name, fn) => { if (name === "execute.after") hook = fn; } }, shell: { hook: async () => {} } };
await plugin.setup(ctx);
const bigEvent = { id: "big", status: "completed", result: { content: [{ type: "text", text: "x".repeat(40000) }] } };
await hook(bigEvent);
const bigCalls = calls, bigLen = bigEvent.result.content.length, bigHasMail = JSON.stringify(bigEvent.result.content).includes("MAIL");
const smallEvent = { id: "small", status: "completed", result: { content: [{ type: "text", text: "ok" }] } };
await hook(smallEvent);
const smallText = smallEvent.result.content.map((x) => x.text || "").join("\n"), smallCalls = calls;
const lineEvent = { id: "lines", status: "completed", result: { content: [{ type: "text", text: Array(1900).fill("x").join("\n") }] } };
await hook(lineEvent);
const lineCalls = calls, lineHasMail = JSON.stringify(lineEvent.result.content).includes("MAIL");
const midEvent = { id: "mid", status: "completed", result: { content: [{ type: "text", text: Array(1000).fill("x").join("\n") }] } };
await hook(midEvent);
const midCalls = calls, midHasMail = JSON.stringify(midEvent.result.content).includes("MAIL");
const hugeEvent = { id: "huge", status: "completed", result: { content: [{ type: "text", text: "x".repeat(50500) }] } };
await hook(hugeEvent);
const hugeCalls = calls, hugeHasMail = JSON.stringify(hugeEvent.result.content).includes("MAIL");
console.log(JSON.stringify({ bigCalls, bigLen, bigHasMail, smallText, smallCalls, lineCalls, lineHasMail, midCalls, midHasMail, hugeCalls, hugeHasMail, urls }));
srv.close();
`
	cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e", script)
	cmd.Dir = "."
	cmd.Env = append(cmd.Environ(), "SB_SOCK_DIR="+t.TempDir())
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	var got struct {
		BigCalls, BigLen, BigHasMail, SmallCalls, LineCalls, LineHasMail, MidCalls, MidHasMail, HugeCalls, HugeHasMail any
		SmallText                                                                                                      string
		URLs                                                                                                           []string
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if got.BigCalls != float64(1) || got.BigHasMail != true {
		t.Errorf("40 KB result (room ~11 KB) should take a handover bounded by room: calls=%v mail=%v", got.BigCalls, got.BigHasMail)
	}
	if got.SmallCalls != float64(2) || !strings.Contains(got.SmallText, "MAIL") {
		t.Errorf("small result didn't get the interjection: calls=%v text=%q", got.SmallCalls, got.SmallText)
	}
	if got.LineCalls != float64(2) || got.LineHasMail != false {
		t.Errorf("near-cap lines result got mail appended: calls=%v mail=%v", got.LineCalls, got.LineHasMail)
	}
	if got.MidCalls != float64(3) || got.MidHasMail != true {
		t.Errorf("medium lines result didn't get the interjection: calls=%v mail=%v", got.MidCalls, got.MidHasMail)
	}
	if got.HugeCalls != float64(3) || got.HugeHasMail != false {
		t.Errorf("near-cap bytes result got mail appended: calls=%v mail=%v", got.HugeCalls, got.HugeHasMail)
	}
	if len(got.URLs) == 0 || !strings.Contains(got.URLs[0], "/interject?room=") || !strings.Contains(got.URLs[0], "&lines=") {
		t.Errorf("/interject didn't carry the room: %v", got.URLs)
	}
}
