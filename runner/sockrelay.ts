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
// a crash) the socket is gone or answers nothing for a moment. A client connecting then waits
// instead of failing (cdprelay.ts; adb, whose server tries again by itself, doesn't wait).
export const RESTART_WAIT = 20_000;
const RETRY_EVERY = 250;

// join connects c to the socket, trying again while it doesn't answer (for wait ms), and then
// relays both ways. Either side's end ends the other's: one that closes (a server's restart cuts
// its side) never leaves the other open and waiting.
function join(c: net.Socket, sock: string, wait: number) {
  c.pause();
  const until = Date.now() + wait;
  let gone = false;
  let up: net.Socket | undefined;
  c.on("error", () => {
    gone = true;
    c.destroy();
    up?.destroy();
  });
  c.on("close", () => {
    gone = true;
    up?.destroy();
  });
  const attempt = () => {
    if (gone) return;
    const u = net.connect({ path: sock, allowHalfOpen: true });
    u.on("error", (e: any) => {
      u.destroy();
      if (up === u) return c.destroy(); // (after it was joined)
      const again = e?.code === "ENOENT" || e?.code === "ECONNREFUSED";
      if (again && Date.now() + RETRY_EVERY < until) setTimeout(attempt, RETRY_EVERY);
      else c.destroy();
    });
    u.once("connect", () => {
      if (gone) return u.destroy();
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
// port is taken. wait: how long a connection waits for the socket to answer (and the port stays
// open after it went), for a restart of Switchboard.
export async function relaySock(sock: string, port: number, hosts: string[], warn: string, wait = 0): Promise<never> {
  let servers: net.Server[] = [];
  let warned = false;
  let missing = 0; // (since when the socket isn't there: a restart's moment keeps the port)
  for (;;) {
    const there = fs.existsSync(sock);
    missing = there ? 0 : missing || Date.now();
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
    } else if (!there && servers.length && Date.now() - missing >= wait) {
      for (const s of servers) s.close();
      servers = [];
    }
    await sleep(servers.length ? 10_000 : 5_000);
  }
}
