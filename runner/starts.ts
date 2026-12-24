// A wait_for_messages goes to the server after the calls of its step that start an agent: they
// read the branch first, and a wait that overtook them heard that no agent is at work.
import type { CtlResponse } from "./ctl.ts";

// (each gives an agent work: a new one, or a message to one that was idle)
export const STARTS = new Set(["request_consult", "spawn_agent", "send_message"]);

const HOLD_MS = 45_000;
const DEFAULT_WAIT = 90, MAX_WAIT = 240; // (seconds, as the server's: core/helperwork.go)

const text = (s: string): CtlResponse => ({ status: 200, json: { text: s } });

type Args = Record<string, unknown>;

export class Starts {
  private open = new Set<Promise<unknown>>();
  private count = 0;
  private holdMs: number;

  constructor(holdMs = HOLD_MS) {
    this.holdMs = holdMs;
  }

  track(call: Promise<unknown>): void {
    this.count++;
    this.open.add(call);
    void call.finally(() => this.open.delete(call));
  }

  // wait ends within the call's own timeout, the hold included (and a second for a last look).
  async wait(args: Args, post: (args: Args) => Promise<CtlResponse>, signal: AbortSignal): Promise<CtlResponse> {
    const began = Date.now();
    const asked = Number(args.timeout_seconds);
    const total = Math.min(asked > 0 ? asked : DEFAULT_WAIT, MAX_WAIT);
    const hold = Math.min(this.holdMs, total * 1000);
    for (let last = false; ; ) {
      const seen = this.count; // (before the hold: one that comes during it isn't held for)
      await this.settled(began + hold - Date.now());
      if (signal.aborted) return text("Interrupted."); // (the server would hand it messages nobody reads)
      const left = last ? 1 : Math.max(1, Math.ceil(total - (Date.now() - began) / 1000));
      const r = await post({ ...args, timeout_seconds: left }).catch((e) => {
        if (signal.aborted) return text("Interrupted.");
        throw e;
      });
      if (!r.json?.idle || (!this.open.size && (last || this.count === seen))) return r;
      if (Date.now() - began < hold) continue;
      if (this.open.size) return text("No new messages yet. What you just started is still starting. Its messages reach you when they come: wait again, or end your turn.");
      last = true; // (one more look, and it ends)
    }
  }

  // settled: the starts under way are answered, or ms went by.
  private async settled(ms: number): Promise<void> {
    if (!this.open.size || ms <= 0) return;
    let timer: NodeJS.Timeout | undefined;
    await Promise.race([Promise.allSettled([...this.open]), new Promise((r) => (timer = setTimeout(r, ms)))]);
    clearTimeout(timer);
  }
}
