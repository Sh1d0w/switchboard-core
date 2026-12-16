// A port on the container's loopback joined to one of the chat's sockets, while the socket is
// there: adb's (adbrelay.ts) and the chat's browser's debugging port (cdprelay.ts). Switchboard
// serves the socket and connects each connection through; these ports are Switchboard's own,
// refused to the chat's browser (listeners.ts).
import fs from "node:fs";
import net from "node:net";
import { sleep } from "./ctl.ts";
import { listenTCP } from "./listeners.ts";

// RESTART_WAIT is how long a new connection to the browser's port waits for its socket to
// answer again: Switchboard serves it from its own process, so while that restarts (an update,
// a crash) the socket is there but refuses for a moment (a stopping Switchboard leaves it in
// place). A client connecting then waits instead of failing (cdprelay.ts; adb, whose server
// tries again by itself, doesn't wait). A socket that's gone (the chat's browser was switched
// off) is waited for only as long as a new one takes to replace it (GONE_WAIT, from when it was
// first found gone: the server that comes back removes the old socket just before it makes its
// own, which a connection that has waited a while may happen to see). At most MAX_WAITING
// connections wait at once; one more fails as it would have without the wait.
export const RESTART_WAIT = 20_000;
const GONE_WAIT = 1_000;
const RETRY_EVERY = 250;
const MAX_WAITING = 64;
let waiting = 0;

// join connects c to the socket, trying again while it refuses (for wait ms) or is gone (at
// most GONE_WAIT), and then relays both ways. Either side's end ends the other's: one that
// closes (a server's restart cuts its side) never leaves the other open and waiting.
function join(c: net.Socket, sock: string, wait: number) {
  c.pause();
  const start = Date.now();
  const until = start + wait;
  let gone = false;
  let goneAt = 0; // when the socket was first found gone (0: it is there)
  let waits = false;
  const waited = () => {
    if (waits) waiting--;
    waits = false;
  };
  let up: net.Socket | undefined;
  c.on("error", () => {
    gone = true;
    c.destroy();
    up?.destroy();
  });
  c.on("close", () => {
    gone = true;
    waited();
    up?.destroy();
  });
  const attempt = () => {
    if (gone) return;
    const u = net.connect({ path: sock, allowHalfOpen: true });
    u.on("error", (e: any) => {
      u.destroy();
      if (up === u) return c.destroy(); // (after it was joined)
      const now = Date.now();
      let end = 0;
      if (e?.code === "ECONNREFUSED") {
        goneAt = 0;
        end = until;
      } else if (e?.code === "ENOENT") {
        goneAt ||= now;
        end = Math.min(until, goneAt + GONE_WAIT);
      }
      if (now + RETRY_EVERY >= end || (!waits && waiting >= MAX_WAITING)) return c.destroy();
      if (!waits) {
        waits = true;
        waiting++;
      }
      setTimeout(attempt, RETRY_EVERY);
    });
    u.once("connect", () => {
      if (gone) return u.destroy();
      waited();
      up = u;
      u.on("close", () => c.end(() => c.destroy())); // (what it sent goes out first)
      c.pipe(u);
      u.pipe(c);
      c.resume();
    });
  };
  attempt();
}

// relaySock runs for the container's life: while sock is there, each connection to
// <host>:<port> (each of hosts) is joined to a connection to it. warn is said once when the
// port is taken. wait: how long a connection waits for the socket to answer again, for a
// restart of Switchboard.
export async function relaySock(sock: string, port: number, hosts: string[], warn: string, wait = 0): Promise<never> {
  let servers: net.Server[] = [];
  let warned = false;
  for (;;) {
    const there = fs.existsSync(sock);
    if (there && !servers.length) {
      for (const host of hosts) {
        const s = net.createServer({ allowHalfOpen: true }, (c) => join(c, sock, wait));
        try {
          await listenTCP(s, "switchboard", port, host);
          servers.push(s);
        } catch (e: any) {
          // (::1 where the container has no IPv6 is no news; the first host is the port: taken,
          // it is tried again later)
          if (host !== hosts[0]) continue;
          if (!warned) {
            warned = true;
            process.stderr.write(`${host}:${port}: ${e?.code ?? e}: ${warn}\n`);
          }
          break;
        }
      }
    } else if (!there && servers.length) {
      for (const s of servers) s.close();
      servers = [];
    }
    await sleep(servers.length ? 10_000 : 5_000);
  }
}
