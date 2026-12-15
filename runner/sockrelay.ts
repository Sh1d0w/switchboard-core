// A port on the container's loopback joined to one of the chat's sockets, while the socket is
// there: adb's (adbrelay.ts) and the chat's browser's debugging port (cdprelay.ts). Switchboard
// serves the socket and connects each connection through; these ports are Switchboard's own,
// refused to the chat's browser (listeners.ts).
import fs from "node:fs";
import net from "node:net";
import { sleep } from "./ctl.ts";
import { listenTCP } from "./listeners.ts";

// relaySock runs for the container's life: while sock is there, each connection to
// <host>:<port> (each of hosts) is joined to a connection to it. warn is said once when the
// port is taken.
export async function relaySock(sock: string, port: number, hosts: string[], warn: string): Promise<never> {
  let servers: net.Server[] = [];
  let warned = false;
  for (;;) {
    const there = fs.existsSync(sock);
    if (there && !servers.length) {
      for (const host of hosts) {
        const s = net.createServer({ allowHalfOpen: true }, (c) => {
          const up = net.connect({ path: sock, allowHalfOpen: true });
          const fail = () => {
            up.destroy();
            c.destroy();
          };
          up.on("error", fail);
          c.on("error", fail);
          c.pipe(up);
          up.pipe(c);
        });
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
