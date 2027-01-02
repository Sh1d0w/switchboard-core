// The Grok bridge: a process of its own beside OpenCode in a chat that runs on the user's Grok
// plan. It takes OpenCode's requests from the gateway (internal/core/grokrelay.go), answers them
// with the Grok Build SDK (groksession.ts), and has the SDK reach xAI through the gateway alone,
// which signs its calls: nothing here knows the user's key.
import fs from "node:fs";
import http from "node:http";
import os from "node:os";
import path from "node:path";
import readline from "node:readline";
import { Conversation, type Sdk, type Sink, type Step } from "./groksession.ts";

const SDK = process.env.SB_GROK_SDK || "/usr/lib/switchboard/grok/node_modules/@cursor/sdk/dist/esm/index.js";
const GATEWAY = process.env.SB_GROK_GATEWAY!; // http://127.0.0.1:4000, a consult agent's with /consult/<id>

const home = fs.mkdtempSync(path.join(os.tmpdir(), "sb-grok-"));
process.on("exit", () => fs.rmSync(home, { recursive: true, force: true }));
process.env.HOME = home;
process.env.CURSOR_BACKEND_URL = process.env.CURSOR_API_BASE_URL = `${GATEWAY}/grok/sdk`;

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const log = (m: string) => process.stderr.write(`grok: ${m}\n`);

const answers = new Map<string, () => void>(); // the answers under way: how to drop each
const held = new Set<string>(); // the steps taken and not answered to the end

// answer is one step's sink: a request to the gateway whose body is the answer, opened by its
// first chunk.
function answer(id: string): Sink {
  let req: http.ClientRequest | null = null;
  const over = () => {
    answers.delete(id);
    held.delete(id);
  };
  const open = (headers: Record<string, string>) => {
    req = http.request(`${GATEWAY}/grok/steps/${id}`, { method: "POST", headers, agent: false }, (res) => {
      res.resume();
      over();
    });
    req.on("error", over);
    answers.set(id, () => req!.destroy());
    return req;
  };
  const write = (data: unknown) => (req ?? open({ "content-type": "text/event-stream" })).write(`data: ${JSON.stringify(data)}\n\n`);
  return {
    chunk: write,
    end: () => void req!.end("data: [DONE]\n\n"),
    fail(outcome, message) {
      log(`${outcome}: ${message}`);
      if (!req) return void open({ "content-type": "text/plain", "x-sb-outcome": outcome }).end(message);
      write({ error: { message }, sb_outcome: outcome });
      req.end();
    },
  };
}

// next waits for what to do. With lost (no poll yet, or the last one failed) it says what it has,
// so the gateway gives up what never arrived.
function next(lost: boolean): Promise<(Step & { cancel?: boolean; fail?: { outcome: string; message: string } }) | null> {
  return new Promise((resolve, reject) => {
    const req = http.get(`${GATEWAY}/grok/next${lost ? `?have=${[...held].join()}` : ""}`, { agent: false }, (res) => {
      const chunks: Buffer[] = [];
      res.on("data", (c: Buffer) => chunks.push(c));
      res.on("error", reject);
      res.on("end", () => {
        if (res.statusCode === 204) return resolve(null);
        if (res.statusCode !== 200) return reject(new Error(`the gateway answered ${res.statusCode}`));
        try {
          resolve(JSON.parse(Buffer.concat(chunks).toString("utf8")));
        } catch (e) {
          reject(e);
        }
      });
    });
    req.on("error", reject);
  });
}

async function main() {
  const sdk = await import(SDK);
  sdk.Cursor.configure({ local: { useHttp1ForAgent: true, store: new sdk.JsonlLocalAgentStore(path.join(home, "store")) } });
  // (the key is a placeholder: the gateway has the real one)
  const options = { apiKey: "switchboard", local: { cwd: process.cwd(), settingSources: [], enableAgentRetries: false } };
  const chat = new Conversation(sdk as Sdk, options);
  const sides = new Map<string, Conversation>(); // summaries: an agent each

  // the runner says when OpenCode's turn is over, and ends this process by closing the pipe
  readline.createInterface({ input: process.stdin }).on("line", (line) => line === "idle" && chat.idle()).on("close", () => process.exit(0));

  for (let lost = true; ; ) {
    let step;
    try {
      step = await next(lost);
      lost = false;
    } catch {
      lost = true;
      await sleep(1000);
      continue;
    }
    if (!step) continue;
    if (step.cancel) {
      answers.get(step.id)?.();
      answers.delete(step.id);
      held.delete(step.id);
      chat.cancel(step.id);
      sides.get(step.id)?.cancel(step.id);
      sides.delete(step.id);
      continue;
    }
    if (step.fail) {
      (sides.get(step.id) ?? chat).fail(step.id, step.fail.outcome, step.fail.message);
      continue;
    }
    held.add(step.id);
    let to = chat;
    if (step.side) sides.set(step.id, (to = new Conversation(sdk as Sdk, options)));
    const sink = answer(step.id);
    const done = () => {
      if (!sides.delete(step.id)) return;
      to.close();
    };
    void to.answer(step, { chunk: sink.chunk, end: () => (sink.end(), done()), fail: (o, m) => (sink.fail(o, m), done()) });
  }
}

// (the SDK's own stray rejections must not end the conversations it holds)
process.on("unhandledRejection", (e: any) => log(`unhandled: ${e?.message ?? e}`));

main().catch((e) => {
  log(String(e?.stack ?? e));
  process.exit(1);
});
