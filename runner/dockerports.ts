// Docker for agents: the ports the chat's Docker containers publish, reachable in this
// container at localhost:<port> as they would be on a computer's own Docker. Switchboard
// (internal/chatvm) says which ports there are, on the chat's docker.sock, and connects each
// connection through to its VM; this listens on them while they're published.
import fs from "node:fs";
import http from "node:http";
import net from "node:net";
import path from "node:path";
import { SOCK_DIR, sleep } from "./ctl.ts";

const HOSTS = ["127.0.0.1", "::1"];

// portsList asks for the published ports, answered when they differ from known (or after a
// while with the same).
export function portsList(sock: string, known: number[]): Promise<number[]> {
  return new Promise((resolve, reject) => {
    const req = http.request(
      { socketPath: sock, path: `/_switchboard/ports?known=${known.join(",")}`, method: "GET", timeout: 90_000 },
      (res) => {
        let body = "";
        res.setEncoding("utf8");
        res.on("data", (d) => (body += d));
        res.on("end", () => {
          try {
            if (res.statusCode !== 200) throw new Error(`status ${res.statusCode}`);
            const ports = JSON.parse(body).ports;
            resolve(Array.isArray(ports) ? ports.filter((p) => Number.isInteger(p) && p > 0 && p < 65536).sort((a, b) => a - b) : []);
          } catch (e) {
            reject(e);
          }
        });
      },
    );
    req.on("timeout", () => req.destroy(new Error("timeout")));
    req.on("error", reject);
    req.end();
  });
}

// through connects one local connection to the VM's port.
function through(sock: string, port: number, c: net.Socket) {
  const s = net.connect({ path: sock, allowHalfOpen: true });
  let head = Buffer.alloc(0);
  const fail = () => {
    s.destroy();
    c.destroy();
  };
  s.on("error", fail);
  c.on("error", fail);
  c.pause();
  s.write(`CONNECT /_switchboard/port/${port} HTTP/1.1\r\nHost: docker\r\n\r\n`);
  const onHead = (d: Buffer) => {
    head = Buffer.concat([head, d]);
    const end = head.indexOf("\r\n\r\n");
    if (end < 0) {
      if (head.length > 4096) fail();
      return;
    }
    s.off("data", onHead);
    if (!/^HTTP\/1\.[01] 200 /.test(head.toString("latin1", 0, end))) return fail();
    const rest = head.subarray(end + 4);
    if (rest.length) c.write(rest);
    s.pipe(c);
    c.pipe(s);
    c.resume();
  };
  s.on("data", onHead);
}

// forwardDockerPorts runs for the container's life: while the chat has Docker, it listens on
// each published port (on localhost; a port something here already uses is left to it).
export async function forwardDockerPorts(sock = path.join(SOCK_DIR, "docker.sock")): Promise<never> {
  const open = new Map<number, net.Server[]>();
  const refused = new Set<number>();
  let known: number[] = [];
  for (;;) {
    if (!fs.existsSync(sock)) {
      await sleep(30_000);
      continue;
    }
    let ports: number[];
    try {
      ports = await portsList(sock, known);
    } catch {
      await sleep(5_000);
      continue;
    }
    for (const [p, servers] of open) {
      if (!ports.includes(p)) {
        for (const s of servers) s.close();
        open.delete(p);
      }
    }
    for (const p of ports) {
      if (open.has(p)) continue;
      const servers: net.Server[] = [];
      for (const host of HOSTS) {
        const srv = net.createServer({ allowHalfOpen: true }, (c) => through(sock, p, c));
        await new Promise<void>((resolve) => {
          srv.once("error", (e: any) => {
            if (host === HOSTS[0] && e?.code === "EADDRINUSE" && !refused.has(p)) {
              refused.add(p);
              process.stderr.write(`docker ports: ${p} is in use in this container: not forwarded\n`);
            }
            resolve();
          });
          srv.listen(p, host, () => {
            servers.push(srv);
            resolve();
          });
        });
      }
      open.set(p, servers);
    }
    for (const p of refused) if (!ports.includes(p)) refused.delete(p);
    known = ports;
  }
}
