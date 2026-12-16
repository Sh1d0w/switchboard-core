// Agents' browser reaching the chat's localhost (browser-sidecar plan §4.3). The browser runs
// beside this container, not in it, and the chat's sockets are read-only here, so this runner
// dials in: it keeps a few connections to the chat's web.sock parked, and Switchboard
// (internal/chatweb) writes "DIAL <port>\n" on one when the browser asks for that port of
// localhost. This connects to 127.0.0.1:<port> here (then [::1]:<port>: dev servers often
// listen on ::1 only), answers "OK\n" and joins the two, or answers "ERR <why>\n". Switchboard's
// own ports and its tools' are refused (listeners.ts); everything else on this loopback is the
// browser's to reach, the agent's servers and the Docker stack's published ports alike.
import fs from "node:fs";
import net from "node:net";
import path from "node:path";
import { SOCK_DIR } from "./ctl.ts";
import { refusedPort } from "./listeners.ts";

const PARK = 4; // connections kept parked
const MAX_ACTIVE = 64; // connections to the chat's localhost at once (the manager's bound too)
const DIAL_MS = 10_000;

// dialLocal connects to port on this container's loopback, IPv4 first.
export function dialLocal(port: number): Promise<net.Socket> {
  const one = (host: string) =>
    new Promise<net.Socket>((resolve, reject) => {
      const s = net.connect({ host, port, allowHalfOpen: true });
      const t = setTimeout(() => s.destroy(Object.assign(new Error("timed out"), { code: "ETIMEDOUT" })), DIAL_MS);
      s.once("connect", () => {
        clearTimeout(t);
        resolve(s);
      });
      s.once("error", (e) => {
        clearTimeout(t);
        reject(e);
      });
    });
  // (where ::1 fails too, IPv4's answer is the one to tell)
  return one("127.0.0.1").catch((e: any) => (e?.code === "ECONNREFUSED" ? one("::1").catch(() => Promise.reject(e)) : Promise.reject(e)));
}

function why(port: number, e: any): string {
  switch (e?.code) {
    case "ECONNREFUSED":
    case "EADDRNOTAVAIL":
      return `nothing listens on port ${port} of the chat's localhost`;
    case "ETIMEDOUT":
      return `port ${port} of the chat's localhost didn't answer`;
  }
  return `port ${port} of the chat's localhost: ${String(e?.code ?? e).slice(0, 80)}`;
}

// answer takes one parked connection's dial line and serves it.
function answer(c: net.Socket, line: string, rest: Buffer, onEnd: () => void) {
  const m = /^DIAL (\d{1,5})$/.exec(line);
  const port = m ? Number(m[1]) : 0;
  const refuse = (text: string) => {
    c.end(`ERR ${text}\n`);
    onEnd();
  };
  if (port < 1 || port > 65535) return refuse("not a dial line");
  if (refusedPort(port)) return refuse(`port ${port} of the chat's localhost is Switchboard's own: its browser can't open it`);
  dialLocal(port).then(
    (up) => {
      let ended = false;
      const end = () => {
        if (ended) return;
        ended = true;
        up.destroy();
        c.destroy();
        onEnd();
      };
      up.on("error", end);
      c.on("error", end);
      up.on("close", end);
      c.on("close", end);
      c.write("OK\n");
      if (rest.length) up.write(rest);
      c.pipe(up);
      up.pipe(c);
      c.resume();
    },
    (e) => refuse(why(port, e)),
  );
}

// relayWeb runs for the container's life: while the chat has its web.sock, PARK connections
// wait on it for a dial line each.
export async function relayWeb(sock = path.join(SOCK_DIR, "web.sock"), park = PARK): Promise<never> {
  let parked = 0;
  let active = 0;
  let wake = () => {};
  const parkOne = () => {
    parked++;
    let waiting = true;
    const unpark = () => {
      if (waiting) {
        waiting = false;
        parked--;
      }
    };
    const c = net.connect({ path: sock, allowHalfOpen: true });
    let buf = Buffer.alloc(0);
    c.on("error", () => {
      unpark();
      c.destroy();
    });
    c.on("close", unpark);
    // (allowHalfOpen: a parked connection the manager ends, as a server's restart or a new
    // attach does, would stay half open and parked for ever, and nothing would park again)
    c.on("end", () => {
      if (waiting) c.destroy();
    });
    const onData = (d: Buffer) => {
      buf = Buffer.concat([buf, d]);
      const nl = buf.indexOf(10);
      if (nl < 0) {
        if (buf.length > 64) c.destroy();
        return;
      }
      c.off("data", onData);
      c.pause();
      unpark();
      wake(); // (a replacement is parked at once)
      const line = buf.subarray(0, nl).toString("latin1").replace(/\r$/, "");
      if (active >= MAX_ACTIVE) {
        c.end("ERR too many connections to the chat's localhost at once\n");
        return;
      }
      active++;
      answer(c, line, buf.subarray(nl + 1), () => active--);
    };
    c.on("data", onData);
  };
  for (;;) {
    const there = fs.existsSync(sock);
    if (there) while (parked < park) parkOne();
    // (a connection the manager closes is parked again at the next turn, not at once)
    await new Promise<void>((resolve) => {
      const t = setTimeout(resolve, there ? 1000 : 5000);
      wake = () => {
        clearTimeout(t);
        resolve();
      };
    });
  }
}
