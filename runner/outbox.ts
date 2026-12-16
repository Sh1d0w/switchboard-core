// The runner's events on their way to the server (swbctl serve): batched (every 60 ms), in
// order. An event can wait for more of its payload (a tool call for the work tree's
// fingerprint), and the events after it wait for it, so they keep their order.
//
// The Switchboard tools that read those events on the server (report: its run line and its
// check, which read the agent's tool calls) come through the MCP server (mcp.ts), another
// process: a report sent right after a test run could get there before that run's event,
// still waiting for its fingerprint or the next batch. So before such a tool the MCP server
// asks the runner to flush (flushRunner): the runner sends all it holds, the fingerprints
// included, then answers; the MCP server waits at most FLUSH_WAIT_MS, then goes on anyway.
import fs from "node:fs";
import net from "node:net";
import os from "node:os";
import path from "node:path";
import { listenUnix } from "./listeners.ts";

export type Ev = { type: string; payload: unknown; ephemeral?: boolean; ready?: Promise<void> };

export const FLUSH_WAIT_MS = 4000;
// (one per runner: a consult agent's runner has its own, main.ts. Resolved on call: the path
// follows TMPDIR, which ensureScratch may have repointed)
export function flushSock(): string {
  return process.env.SB_RUNNER_FLUSH || path.join(os.tmpdir(), "sb-runner-flush.sock");
}

export class Outbox {
  private outbox: Ev[] = [];
  private timer: NodeJS.Timeout | null = null;
  private flushing: Promise<void> = Promise.resolve();
  private send: (batch: Ev[]) => Promise<void>;
  private retryMs: number;

  constructor(send: (batch: Ev[]) => Promise<void>, retryMs = 1000) {
    this.send = send;
    this.retryMs = retryMs;
  }

  emit(type: string, payload: unknown, ephemeral = false) {
    this.outbox.push({ type, payload, ephemeral });
    this.schedule();
  }

  // emitWith: an event whose payload gets more fields when they come (an error adds nothing).
  emitWith(type: string, payload: Record<string, unknown>, more: Promise<Record<string, unknown>>) {
    const ev: Ev = { type, payload };
    ev.ready = more.then(
      (m) => {
        Object.assign(payload, m);
        ev.ready = undefined;
      },
      () => {
        ev.ready = undefined;
      },
    );
    this.outbox.push(ev);
    this.schedule();
  }

  private schedule() {
    if (!this.timer) this.timer = setTimeout(() => void this.flush(), 60);
  }

  // flush sends everything held, waiting for the payloads still to come.
  flush(): Promise<void> {
    if (this.timer) {
      clearTimeout(this.timer);
      this.timer = null;
    }
    this.flushing = this.flushing.then(async () => {
      while (this.outbox.length) {
        if (this.outbox[0].ready) {
          await this.outbox[0].ready;
          continue;
        }
        const wait = this.outbox.findIndex((e) => e.ready);
        const batch = wait < 0 ? this.outbox : this.outbox.slice(0, wait);
        this.outbox = wait < 0 ? [] : this.outbox.slice(wait);
        try {
          await this.send(batch);
        } catch {
          this.outbox = batch.filter((e) => !e.ephemeral).concat(this.outbox); // keep durable events
          await new Promise((r) => setTimeout(r, this.retryMs));
        }
      }
    });
    return this.flushing;
  }

  // serveFlush answers the MCP server's flushRunner on a local socket: a connection is a request,
  // closed once all that was held then is sent. The tool call that just finished may still be
  // in the agent's output, unread: a moment first lets it arrive.
  serveFlush(sock = flushSock()): net.Server {
    try {
      fs.rmSync(sock, { force: true });
    } catch {}
    const srv = net.createServer((c) => {
      c.on("error", () => {});
      void (async () => {
        await new Promise((r) => setTimeout(r, 30));
        await Promise.race([this.flush(), new Promise((r) => setTimeout(r, FLUSH_WAIT_MS))]);
        c.end("ok\n");
      })();
    });
    srv.on("error", () => {}); // (no socket: the MCP server goes on without it)
    listenUnix(srv, sock);
    return srv;
  }
}

// flushRunner asks the runner to send its events now (Outbox.serveFlush), at most waitMs; it
// never fails: without the runner's answer the tool goes on as before.
export function flushRunner(sock = flushSock(), waitMs = FLUSH_WAIT_MS + 500): Promise<boolean> {
  return new Promise((resolve) => {
    let done = false;
    let got = "";
    const finish = (ok: boolean) => {
      if (done) return;
      done = true;
      clearTimeout(timer);
      c.destroy();
      resolve(ok);
    };
    const timer = setTimeout(() => finish(false), waitMs);
    const c = net.connect(sock);
    c.on("data", (d) => (got += d.toString()));
    c.on("end", () => finish(got.startsWith("ok")));
    c.on("error", () => finish(false));
  });
}
