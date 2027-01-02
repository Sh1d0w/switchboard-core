// A conversation on the Grok plan: OpenCode's requests (OpenAI chat completions, each with the
// whole history) answered by agents of the Grok Build SDK, whose runs go on across several of
// them. OpenCode keeps the loop and runs every tool: its tools are the SDK's custom tools, and a
// call of one ends OpenCode's request with that call and waits; the next request brings the
// result and the same run goes on.
//
// Whenever the history isn't what the run has seen (a compaction, an edited message, a restart,
// a run that ended meanwhile), the run is cancelled and a new agent starts from the history,
// written out as text. Only the SDK's documented API is used.

type Json = any;

// The part of @cursor/sdk used here.
export interface Sdk {
  Agent: { create(options: Json): Promise<SdkAgent> };
}
export interface SdkAgent {
  send(text: string, options?: Json): Promise<SdkRun>;
  close(): void;
}
export interface SdkRun {
  wait(): Promise<{ status: string; error?: { message?: string; code?: string }; usage?: Json }>;
  cancel(): Promise<void>;
}

export interface Step {
  id: string;
  model: string;
  params?: { id: string; value: string }[];
  side?: boolean;
  body: Json;
}

// Where a step's answer goes: fail before any chunk is an answer of its own, after one the
// stream's last event.
export interface Sink {
  chunk(data: Json): void;
  end(): void;
  fail(outcome: string, message: string): void;
}

type Event =
  | { type: "text" | "thinking"; text: string }
  | { type: "call"; id: string; name: string; args: string; resolve: (result: string) => void }
  | { type: "end"; usage?: Json }
  | { type: "fail"; outcome: string; message: string };

// outcomeOf is what a failed run means for the chat: limit, auth and refused stop it,
// unavailable passes, error is this request's own.
export function outcomeOf(e: Json): string {
  const code = String(e?.code ?? "").toLowerCase();
  const status = Number(e?.status ?? 0);
  const name = String(e?.name ?? "");
  if (name === "RateLimitError" || status === 429 || code === "resource_exhausted") return "limit";
  if (name === "AuthenticationError" || status === 401 || code === "unauthenticated") return "auth";
  if (name === "NetworkError" || status >= 500 || code === "unavailable" || code === "deadline_exceeded") return "unavailable";
  if (name === "ConfigurationError" || status === 403 || code === "permission_denied") return "refused";
  return "error";
}

// textOf is a message's content as text (no Grok model is known to see images yet).
export function textOf(content: Json): string {
  if (typeof content === "string") return content;
  if (!Array.isArray(content)) return "";
  return content.map((p) => (typeof p?.text === "string" ? p.text : p?.type ? `[${p.type} left out]` : "")).join("\n");
}

const TOOLS_NOTE =
  "You run inside Switchboard. These are your instructions; they come before any other you were given about " +
  "your role, tools and style. Your tools are the ones of the MCP server custom-user-tools, and only those.";

const fence = (tag: string, text: string) => `<${tag}>\n${text}\n</${tag}>`;

// opening is a new agent's first message: the instructions, and the conversation so far.
export function opening(messages: Json[]): string {
  const system = messages.filter((m) => m.role === "system" || m.role === "developer").map((m) => textOf(m.content)).join("\n\n");
  const rest = messages.filter((m) => m.role !== "system" && m.role !== "developer");
  const out = system ? [TOOLS_NOTE, fence("instructions", system)] : [];
  let from = rest.length;
  while (from > 0 && rest[from - 1].role === "user") from--;
  if (from > 0) {
    const names = new Map<string, string>();
    const lines = rest.slice(0, from).map((m) => {
      if (m.role === "tool") return fence(`result of ${names.get(m.tool_call_id) ?? "a tool"}`, textOf(m.content));
      const said = textOf(m.content);
      const calls = (m.tool_calls ?? []).map((c: Json) => {
        names.set(c.id, c.function?.name);
        return fence(`call of ${c.function?.name}`, c.function?.arguments ?? "");
      });
      return [said && fence(m.role === "assistant" ? "you" : m.role, said), ...calls].filter(Boolean).join("\n");
    });
    out.push("The conversation so far (what you said, the tools you called and their results):", fence("conversation", lines.join("\n")));
  }
  const last = rest.slice(from).map((m) => textOf(m.content)).join("\n\n");
  out.push(last || "Carry on from where the conversation stops.");
  return out.join("\n\n");
}

// estimate: about four bytes to a token, as OpenCode's own. The SDK counts tokens once a turn,
// over every model call in it, which says nothing of how full the context is.
const estimate = (v: Json) => Math.ceil(Buffer.byteLength(typeof v === "string" ? v : JSON.stringify(v ?? "")) / 4);

const CANCEL_MS = 2000; // (the SDK may wait for its tool calls first)

export class Conversation {
  private sdk: Sdk;
  private options: Json; // Agent.create's, but for the model and the tools
  private agent: SdkAgent | null = null;
  private run: SdkRun | null = null;
  private live = 0; // which run's events count
  private running = false;
  private seen: string[] = []; // the messages the agent knows, before its own last answer
  private waiting = new Map<string, (result: string) => void>(); // the tool calls OpenCode works on
  private queue: Event[] = [];
  private step: { s: Step; sink: Sink; began: boolean; out: number } | null = null;
  private calls = 0;

  constructor(sdk: Sdk, options: Json) {
    this.sdk = sdk;
    this.options = options;
  }

  async answer(s: Step, sink: Sink): Promise<void> {
    if (this.step) this.reset(); // (OpenCode asks one at a time: the last one was given up)
    const messages: Json[] = s.body?.messages ?? [];
    this.step = { s, sink, began: false, out: 0 };
    const added = this.added(messages);
    const results = new Map<string, string>(added?.filter((m) => m.role === "tool").map((m) => [m.tool_call_id, textOf(m.content)]));
    if (added && this.running && results.size === added.length && results.size === this.waiting.size && [...this.waiting.keys()].every((id) => results.has(id))) {
      this.seen = messages.map((m) => JSON.stringify(m));
      const waiting = [...this.waiting];
      this.waiting.clear();
      for (const [id, resolve] of waiting) resolve(results.get(id)!);
      return this.pump();
    }
    const followUp = added && this.agent && !this.running && added.length > 0 && added.every((m) => m.role === "user");
    if (!followUp) this.reset(true);
    this.seen = messages.map((m) => JSON.stringify(m));
    await this.start(s, followUp ? added.map((m) => textOf(m.content)).join("\n\n") : opening(messages));
  }

  // cancel ends the run whose answer nobody reads any more.
  cancel(id: string): void {
    if (this.step?.s.id === id) this.reset();
  }

  // fail ends a step whose run can't go on: xAI refused a call the SDK may say nothing of.
  fail(id: string, outcome: string, message: string): void {
    if (this.step?.s.id !== id) return;
    void this.run?.cancel().catch(() => {});
    this.push(this.live, { type: "fail", outcome, message });
  }

  // idle: OpenCode's turn is over, so a tool call still waited for never gets its result.
  idle(): void {
    if (!this.step && this.waiting.size) this.reset();
  }

  close(): void {
    this.reset();
  }

  // added is what follows the agent's last answer (null: not the conversation it knows).
  private added(messages: Json[]): Json[] | null {
    const n = this.seen.length;
    if (!this.agent || n === 0 || messages.length <= n || messages[n].role !== "assistant") return null;
    for (let i = 0; i < n; i++) if (JSON.stringify(messages[i]) !== this.seen[i]) return null;
    return messages.slice(n + 1);
  }

  private reset(keepStep = false): void {
    this.live++;
    const { run, agent, waiting, queue, running } = this;
    this.run = this.agent = null;
    this.running = false;
    this.waiting = new Map();
    this.queue = [];
    this.seen = [];
    if (!keepStep) this.step = null;
    void (async () => {
      if (running) await Promise.race([run?.cancel(), new Promise((r) => setTimeout(r, CANCEL_MS).unref())]);
    })()
      .catch(() => {})
      .finally(() => {
        // (only now: a result sent to xAI for a run still going would count as the next step's)
        for (const resolve of waiting.values()) resolve("The call was cancelled.");
        for (const e of queue) if (e.type === "call") e.resolve("The call was cancelled.");
        agent?.close();
      });
  }

  private tools(s: Step, live: number): Json {
    const out: Json = {};
    for (const t of s.body?.tools ?? []) {
      const f = t?.function;
      if (!f?.name) continue;
      out[f.name] = {
        description: f.description ?? "",
        inputSchema: f.parameters ?? { type: "object" },
        execute: (args: Json) =>
          new Promise<string>((resolve) => {
            if (live !== this.live) return resolve("The call was cancelled.");
            const id = `call_${live}_${++this.calls}`;
            this.push(live, { type: "call", id, name: f.name, args: JSON.stringify(args ?? {}), resolve });
          }),
      };
    }
    return out;
  }

  private async start(s: Step, text: string): Promise<void> {
    const live = ++this.live;
    this.running = true;
    const model = { id: s.model, ...(s.params?.length ? { params: s.params } : {}) };
    try {
      const customTools = s.side ? {} : this.tools(s, live);
      const tools = Object.keys(customTools).length ? ["mcp"] : [];
      const agent = (this.agent ??= await this.sdk.Agent.create({ ...this.options, model, tools, local: { ...this.options.local, customTools } }));
      if (live !== this.live) return agent.close();
      const run = await agent.send(text, {
        model,
        local: { customTools },
        onDelta: ({ update }: Json) => {
          if (update?.type === "text-delta") this.push(live, { type: "text", text: update.text });
          else if (update?.type === "thinking-delta") this.push(live, { type: "thinking", text: update.text });
        },
      });
      if (live !== this.live) return void run.cancel().catch(() => {});
      this.run = run;
      const r = await run.wait();
      if (r.status === "finished") this.push(live, { type: "end", usage: r.usage });
      else this.push(live, { type: "fail", outcome: outcomeOf(r.error), message: r.error?.message ?? `the run ended: ${r.status}` });
    } catch (e: any) {
      this.push(live, { type: "fail", outcome: outcomeOf(e), message: String(e?.message ?? e) });
    }
  }

  private push(live: number, e: Event): void {
    if (live !== this.live) return;
    if (e.type === "end" || e.type === "fail") this.running = false;
    this.queue.push(e);
    this.pump();
  }

  // pump writes what the run said to the request being answered. A request ends with the first
  // tool call and those that had come by then; one that comes later is the next request's.
  private pump(): void {
    while (this.step && this.queue.length) {
      const e = this.queue.shift()!;
      switch (e.type) {
        case "text":
          this.delta({ content: e.text }, e.text);
          break;
        case "thinking":
          this.delta({ reasoning_content: e.text }, e.text);
          break;
        case "call": {
          const calls = [e];
          while (this.queue[0]?.type === "call") calls.push(this.queue.shift() as typeof e);
          calls.forEach((c, index) => {
            this.waiting.set(c.id, c.resolve);
            this.delta({ tool_calls: [{ index, id: c.id, type: "function", function: { name: c.name, arguments: c.args } }] }, c.args);
          });
          this.finish("tool_calls");
          break;
        }
        case "end":
          this.finish("stop", e.usage);
          break;
        case "fail": {
          const { sink } = this.step;
          this.reset();
          sink.fail(e.outcome, e.message);
        }
      }
    }
  }

  private delta(delta: Json, text: string): void {
    const st = this.step!;
    st.out += estimate(text);
    st.sink.chunk(this.frame({ choices: [{ index: 0, delta: st.began ? delta : { role: "assistant", ...delta }, finish_reason: null }] }));
    st.began = true;
  }

  private finish(reason: string, usage?: Json): void {
    const st = this.step!;
    st.sink.chunk(this.frame({ choices: [{ index: 0, delta: {}, finish_reason: reason }] }));
    const input = estimate(st.s.body?.messages) + estimate(st.s.body?.tools);
    st.sink.chunk(
      this.frame({
        choices: [],
        usage: { prompt_tokens: input, completion_tokens: st.out, total_tokens: input + st.out },
        ...(reason === "stop" ? { sb_finished: true } : {}),
        ...(usage ? { sb_usage: { input: usage.inputTokens, cached: usage.cacheReadTokens, cache_write: usage.cacheWriteTokens, output: usage.outputTokens } } : {}),
      }),
    );
    st.sink.end();
    this.step = null;
  }

  private frame(rest: Json): Json {
    return { id: this.step!.s.id, object: "chat.completion.chunk", created: 0, model: this.step!.s.model, ...rest };
  }
}
