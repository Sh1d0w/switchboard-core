package runner

import (
	"encoding/json"
	"net/url"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The agent's plugin passes /interject the room a tool's result leaves under OpenCode's cap
// (51,200 B / 2,000 lines, measured in UTF-8 bytes as OpenCode does), so the server hands over
// only what fits; it calls it after every result, near the cap too (with what room there is),
// so Switchboard's notes keep coming; a result OpenCode doesn't bound again (metadata.truncated,
// the shell's) leaves the whole cap; and the plugin's own notes (the timeout) always come.
func TestPluginInterjectRoom(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	script := `
import http from "node:http";
import plugin from "./opencode-plugin/index.ts";
const sock = process.env.SB_SOCK_DIR + "/ctl.sock";
const urls = [];
const srv = http.createServer((req, res) => {
  urls.push(req.url);
  res.setHeader("Content-Type", "application/json");
  res.end(JSON.stringify({ text: "\n\n<switchboard-note key=\"k\">MAIL</switchboard-note>" }));
});
await new Promise((r) => srv.listen(sock, r));
let after, before, create;
const session = {}, interrupts = [];
const ctx = {
  tool: { transform: async () => {}, hook: async (name, fn) => { if (name === "execute.after") after = fn; if (name === "execute.before") before = fn; } },
  shell: { hook: async (name, fn) => { if (name === "create.before") create = fn; } },
  session: { hook: async (name, fn) => { session[name] = fn; }, interrupt: async (x) => { interrupts.push(x.sessionID); return { interrupted: false }; } },
};
await plugin.setup(ctx);
const text = (ev) => typeof ev.result.content === "string" ? ev.result.content : ev.result.content.map((x) => x.text || "").join("\n");
const out = {};
const run = async (name, result) => {
  const ev = { id: name, status: "completed", result };
  const n = urls.length;
  await after(ev);
  out[name] = { url: urls.length > n ? urls[urls.length - 1] : "", text: text(ev) };
};
await run("small", { content: [{ type: "text", text: "ok" }] });
await run("big", { content: [{ type: "text", text: "x".repeat(40000) }] });
await run("utf8", { content: [{ type: "text", text: "é".repeat(20000) }] });
await run("lines", { content: [{ type: "text", text: Array(1990).fill("x").join("\n") }] });
await run("full", { content: [{ type: "text", text: "x".repeat(51300) }] });
await run("selfbound", { content: [{ type: "text", text: "x".repeat(51000) }], metadata: { truncated: true } });
// a shell call that ran past its timeout, with a near-cap (self-bounded) result
const bev = { tool: "shell", id: "sh", input: { command: "echo hi", timeout: 1000 } };
await before(bev);
const cev = { command: bev.input.command, shell: "bash", env: {} };
await create(cev);
await run("sh", { content: [{ type: "text", text: "y".repeat(51000) }], metadata: { truncated: true }, output: { exitCode: 124 } });
// a timeout past the 10 minutes OpenCode allows a foreground call: set again where it isn't cut
const lev = { tool: "shell", id: "long", input: { command: "make", timeout: 1200000 } };
await before(lev);
const lcev = { command: lev.input.command, shell: "bash", env: {}, timeout: 600000 };
await create(lcev);
await run("long", { content: [{ type: "text", text: "ok" }], metadata: { truncated: false }, output: { exitCode: 0 } });
out.long.timeout = lcev.timeout;
// OpenCode's defaults for a shell command: the project's own value wins, an unset one keeps OpenCode's,
// but not git's editors (they'd win over EDITOR and core.editor)
const eev = { command: "env", shell: "bash", env: { GIT_EDITOR: "false", GIT_SEQUENCE_EDITOR: "false", GH_PAGER: "cat", PAGER: "cat" } };
await create(eev);
out.env = { text: [eev.env.GIT_EDITOR, String(eev.env.GIT_SEQUENCE_EDITOR), eev.env.GH_PAGER, eev.env.PAGER].join(" ") };
// OpenCode's message after a reply with no text: the turn is interrupted, and no request carries it
const say = (role, text) => ({ role, content: [{ type: "text", text }] });
const nudge = say("user", "Your previous response had no visible output. Continue and produce a visible response.");
const turn = async (hook, sessionID, ...messages) => {
  const ev = { sessionID, messages };
  await session[hook](ev);
  return ev.messages.map((m) => m.content[0].text).join(",");
};
out.quiet = { text: [
  await turn("context", "ends", say("user", "a"), nudge), await turn("context", "next", say("user", "a"), nudge, say("user", "b")),
  await turn("compaction", "sum", say("user", "a"), nudge, say("user", "c")), "interrupted: " + interrupts].join(" | ") };
// a compaction's checkpoint keeps a copy of it: left out too, and one made on the reply with no text ends the turn
const checkpoint = (recent) => say("user", "<conversation-checkpoint>\n<recent-context>\n[User]: a" + recent + "\n</recent-context>\n</conversation-checkpoint>");
const copied = checkpoint("\n\n[Synthetic context]: " + nudge.content[0].text);
interrupts.length = 0;
const clean = [await turn("context", "copied", copied), await turn("context", "later", copied, say("user", "b")), await turn("compaction", "again", copied, say("user", "ask"))];
await turn("compaction", "summed", say("user", "a"), nudge);
await turn("context", "summed", checkpoint(""));
await turn("context", "summed", checkpoint("")); // (said once: this one goes on)
// the user's next prompt brings the compaction: it is answered, also when one for the silent end was stopped before
await turn("compaction", "prompted", say("user", "a"), nudge);
await turn("compaction", "prompted", say("user", "a"), nudge, say("user", "b"));
await turn("context", "prompted", checkpoint("\n\n[User]: b"));
// a system update (changed instructions) can come after it
const update = say("system", "changed");
await turn("context", "updated", say("user", "a"), nudge, update);
await turn("compaction", "updated2", say("user", "a"), nudge, update);
await turn("context", "updated2", checkpoint(""), update);
out.checkpoint = { text: [clean.some((x) => x.includes("no visible output")), clean.every((x) => x.includes("[User]: a")), interrupts].join(" ") };
console.log(JSON.stringify(out));
srv.close();
`
	cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e", script)
	cmd.Dir = "."
	cmd.Env = append(cmd.Environ(), "SB_SOCK_DIR="+t.TempDir(), "SB_GUEST=", "GIT_EDITOR=true", "GH_PAGER=less")
	cmd.Env = slices.DeleteFunc(cmd.Env, func(kv string) bool {
		return strings.HasPrefix(kv, "PAGER=") || strings.HasPrefix(kv, "GIT_SEQUENCE_EDITOR=")
	})
	raw, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	var got map[string]struct {
		URL, Text string
		Timeout   int
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	room := func(name string) (int, int) {
		t.Helper()
		u, err := url.Parse(got[name].URL)
		if err != nil || u.Path != "/interject" {
			t.Fatalf("%s: /interject not called: %q", name, got[name].URL)
		}
		b, err1 := strconv.Atoi(u.Query().Get("room"))
		l, err2 := strconv.Atoi(u.Query().Get("lines"))
		if err1 != nil || err2 != nil {
			t.Fatalf("%s: room not passed: %q", name, got[name].URL)
		}
		return b, l
	}
	for _, c := range []struct {
		name        string
		bytes, line int
	}{
		{"small", 51200 - 2 - 2, 2000 - 1 - 2},
		{"big", 51200 - 40000 - 2, 2000 - 1 - 2},
		{"utf8", 51200 - 40000 - 2, 2000 - 1 - 2}, // (é is two bytes: OpenCode counts bytes)
		{"lines", 51200 - 3979 - 2, 2000 - 1990 - 2},
		{"full", 0, 2000 - 1 - 2},
		{"selfbound", 51200, 2000},
	} {
		if b, l := room(c.name); b != c.bytes || l != c.line {
			t.Errorf("%s: room=%d lines=%d, want %d %d", c.name, b, l, c.bytes, c.line)
		}
		if !strings.Contains(got[c.name].Text, "MAIL") {
			t.Errorf("%s: the answer wasn't appended", c.name)
		}
	}
	if want := "a | a,b | a,c | interrupted: ends"; got["quiet"].Text != want {
		t.Errorf("replies with no text: %q, want %q", got["quiet"].Text, want)
	}
	if want := "false true copied,summed,updated,updated2"; got["checkpoint"].Text != want {
		t.Errorf("a checkpoint after a reply with no text: %q, want %q", got["checkpoint"].Text, want)
	}
	b, _ := room("sh")
	sh := got["sh"].Text
	if !strings.Contains(sh, "ran past its timeout of 1 s") || !strings.Contains(sh, "MAIL") || b >= 51200 || b < 50500 {
		t.Errorf("a timed-out shell call near the cap: room %d, text end %q", b, sh[max(0, len(sh)-300):])
	}
	if got["long"].Timeout != 1_230_000 {
		t.Errorf("a 20 minute shell call: OpenCode's timeout %d ms, want 1230000 (after ours)", got["long"].Timeout)
	}
	if want := "true undefined less cat"; got["env"].Text != want {
		t.Errorf("a shell command's GIT_EDITOR, GIT_SEQUENCE_EDITOR, GH_PAGER, PAGER: %q, want %q", got["env"].Text, want)
	}
}
