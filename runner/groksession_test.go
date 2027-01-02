package runner

import (
	"os/exec"
	"strings"
	"testing"
)

// A conversation on the Grok plan (groksession.ts) over an SDK the test drives: each case prints
// what OpenCode got and what the SDK was asked.
func TestGrokConversation(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	script := `
import { Conversation, opening, outcomeOf } from "./groksession.ts";

// the SDK: each send is a run the test speaks for
const sent = [];
const sdk = { Agent: { async create(o) {
  const agent = { o, closed: false, close() { agent.closed = true; }, async send(text, so) {
    let end;
    const wait = new Promise((r) => (end = r));
    const run = { text, so, agent, cancelled: false, end, wait: () => wait, async cancel() { run.cancelled = true; end({ status: "cancelled" }); } };
    sent.push(run);
    arrived?.(run);
    return run;
  } };
  return agent;
} } };
let arrived;
const nextRun = (act) => new Promise((r) => { arrived = (x) => { arrived = null; setImmediate(() => r(x)); }; act(); });
const say = (run, text) => run.so.onDelta({ update: { type: "text-delta", text } });

const chat = new Conversation(sdk, { local: {} });
let n = 0;
function ask(messages, over = {}) {
  const got = { text: "", calls: [], id: "s" + ++n };
  got.done = new Promise((r) => (got.over = r));
  const sink = {
    chunk(c) {
      const d = c.choices[0]?.delta ?? {};
      got.text += d.content ?? "";
      for (const t of d.tool_calls ?? []) got.calls.push(t);
      got.reason = c.choices[0]?.finish_reason ?? got.reason;
      if (c.usage) Object.assign(got, { usage: c.usage, used: c.sb_usage, finished: c.sb_finished });
    },
    end: () => got.over(got),
    fail: (outcome, message) => got.over(Object.assign(got, { outcome, message })),
  };
  void chat.answer({ id: got.id, model: "grok", params: [{ id: "effort", value: "high" }], body: { messages, tools }, ...over }, sink);
  return got;
}
const tools = ["read", "shell"].map((name) => ({ type: "function", function: { name, parameters: { type: "object" } } }));
const assistant = (g) => ({ role: "assistant", content: g.text, ...(g.calls.length ? { tool_calls: g.calls } : {}) });
const result = (c, content) => ({ role: "tool", tool_call_id: c.id, content });
const out = (name, v) => console.log(name + ": " + JSON.stringify(v));

// a plain answer
let h = [{ role: "system", content: "Be brief." }, { role: "user", content: "hi" }];
let g;
let run = await nextRun(() => (g = ask(h)));
say(run, "Hel"); say(run, "lo");
run.end({ status: "finished", usage: { inputTokens: 9, outputTokens: 2, cacheReadTokens: 4, cacheWriteTokens: 1 } });
await g.done;
out("plain", [g.text, g.reason, g.used, g.finished, run.agent.o.tools, run.agent.o.model, Object.keys(run.so.local.customTools)]);
out("opening", run.text.includes("<instructions>\nBe brief.\n</instructions>") && run.text.endsWith("\n\nhi"));

// the next message goes to the same agent, alone
h = [...h, assistant(g), { role: "user", content: "read a" }];
const first = run.agent;
run = await nextRun(() => (g = ask(h)));
out("follow-up", [run.text, run.agent === first]);

// two tool calls at once: the first ends the request, the second is the next one's
say(run, "Reading.");
const t = run.so.local.customTools;
const a = t.read.execute({ path: "a" }), b = t.shell.execute({ command: "ls" });
await g.done;
out("call", [g.text, g.reason, g.calls.map((c) => [c.function.name, c.function.arguments]), g.finished ?? null, g.used ?? null]);
h = [...h, assistant(g), result(g.calls[0], "A!")];
g = ask(h);
await g.done;
out("second call", [await a, g.reason, g.calls.map((c) => c.function.name)]);
h = [...h, assistant(g), result(g.calls[0], "files")];
g = ask(h);
out("resumed", [await b, sent.length]);
say(run, "Done.");
run.end({ status: "finished" });
await g.done;
out("after tools", [g.text, g.reason, g.used ?? null]);

// another history (a compaction): a new agent, told the conversation
run = await nextRun(() => (g = ask([h[0], { role: "user", content: "summary" }, { role: "assistant", content: "ok", tool_calls: [{ id: "x", function: { name: "read", arguments: "{}" } }] }, { role: "tool", tool_call_id: "x", content: "A!" }])));
out("restarted", [first.closed, run.agent !== first, run.text.includes("<result of read>\nA!\n</result of read>"), run.text.endsWith("Carry on from where the conversation stops.")]);

// stopped while it answers
chat.cancel(g.id);
await new Promise(setImmediate);
out("stopped", run.cancelled);

// the turn ends with a tool call open: the run is let go, its call answered
run = await nextRun(() => (g = ask(h)));
const open = run.so.local.customTools.read.execute({});
await g.done;
chat.idle();
out("idle", [await open, run.cancelled]);

// another history while a tool call is open: the call is answered once its run is cancelled
run = await nextRun(() => (g = ask(h)));
const order = [];
const old = run, cancel = run.cancel;
old.cancel = async () => { await new Promise(setImmediate); await cancel(); order.push("cancelled"); };
const left = old.so.local.customTools.read.execute({}).then(() => order.push("answered"));
await g.done;
run = await nextRun(() => (g = ask([{ role: "user", content: "summary" }])));
await left;
run.end({ status: "finished" });
await g.done;
out("let go", [order, g.reason]);

// a limit: before the answer begins, and after
for (const begun of [false, true]) {
  run = await nextRun(() => (g = ask(h)));
  if (begun) say(run, "I");
  run.end({ status: "error", error: { message: "Usage limit exceeded", code: "resource_exhausted" } });
  await g.done;
  out("limit", [g.text, g.outcome, g.message]);
}

// a run that fails while OpenCode runs a tool: the next request starts over from the history
run = await nextRun(() => (g = ask(h)));
void run.so.local.customTools.read.execute({});
await g.done;
run.end({ status: "error", error: { code: "unavailable" } });
await new Promise(setImmediate);
const later = [...h, assistant(g), result(g.calls[0], "A!")];
run = await nextRun(() => (g = ask(later)));
out("died", run.text.includes("A!"));
out("outcomes", [{ name: "AuthenticationError" }, { status: 503 }, { code: "permission_denied" }, { code: "internal" }, null].map(outcomeOf));
process.exit(0);
`
	cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e", script)
	cmd.Dir = "."
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	want := `plain: ["Hello","stop",{"input":9,"cached":4,"cache_write":1,"output":2},true,["mcp"],{"id":"grok","params":[{"id":"effort","value":"high"}]},["read","shell"]]
opening: true
follow-up: ["read a",true]
call: ["Reading.","tool_calls",[["read","{\"path\":\"a\"}"]],null,null]
second call: ["A!","tool_calls",["shell"]]
resumed: ["files",2]
after tools: ["Done.","stop",null]
restarted: [true,true,true,true]
stopped: true
idle: ["The call was cancelled.",true]
let go: [["cancelled","answered"],"stop"]
limit: ["","limit","Usage limit exceeded"]
limit: ["I","limit","Usage limit exceeded"]
died: true
outcomes: ["auth","unavailable","refused","error","error"]`
	if got := strings.TrimSpace(string(b)); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}
