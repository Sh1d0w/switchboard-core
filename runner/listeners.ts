// Every listener the runner and its tools open on the container's loopback, by class. The chat's
// browser reaches the chat's localhost through this runner (webrelay.ts), and must not reach
// Switchboard's own listeners there: the model gateway adds the provider's key, the egress proxy
// is the chat's network, adb and the debugging port drive the chat's device and browser, and a
// tool's page server serves the workspace (browser-sidecar plan §4.3). So every listen goes
// through listenTCP, which names its class (a test fails the build for a .listen( anywhere
// else):
//
//   - "switchboard": Switchboard's own, refused to the browser (SWITCHBOARD_PORTS always; the
//     ports opened this way at the time of the request);
//   - "browser": served for the browser (a page server browser.ts opens for a file:// page);
//   - "stack": the Docker stack's published ports (dockerports.ts), which stand for the stack.
//
// Everything this runner didn't open (the agent's own servers) is the browser's to reach.
//
// A tool in another process (the MCP server's motion) registers its ports with the runner over
// a local socket (portsSock), and holds that connection while the port is open: its end, a
// crash included, ends the registration. The image's renderer (render.ts) listens on nothing: its
// DevTools are a pipe.
import fs from "node:fs";
import net from "node:net";
import os from "node:os";
import path from "node:path";

export type ListenerClass = "switchboard" | "browser" | "stack";

// The chat's fixed ports of Switchboard's: the egress proxy and the model gateway (main.ts), adb
// (adbrelay.ts), the browser's debugging port (cdprelay.ts). Equal to switchboard-core's
// chatweb.SwitchboardPorts (a test keeps them so); the manager refuses them again.
export const SWITCHBOARD_PORTS: readonly number[] = [3128, 4000, 5555, 9222];

// (the host runner's, one per container: a consult agent's runner and the MCP servers register
// with it. Resolved on call: the path follows TMPDIR, which ensureScratch may have repointed)
export function portsSock(): string {
  return process.env.SB_RUNNER_PORTS || path.join(os.tmpdir(), "sb-runner-ports.sock");
}

const own = new Map<number, number>(); // port → registrations (this process's and others')
let serving = false;

// refusedPort: the browser may not reach port on the chat's loopback.
export function refusedPort(port: number): boolean {
  return SWITCHBOARD_PORTS.includes(port) || (own.get(port) ?? 0) > 0;
}

function hold(port: number): () => void {
  own.set(port, (own.get(port) ?? 0) + 1);
  let done = false;
  return () => {
    if (done) return;
    done = true;
    const n = (own.get(port) ?? 1) - 1;
    if (n > 0) own.set(port, n);
    else own.delete(port);
  };
}

// servePorts serves the registry (the host runner, before anything listens): a connection says
// "REFUSE <port>\n", is answered "OK\n", and holds the registration until it ends.
export function servePorts(sock = portsSock()): net.Server {
  serving = true;
  // (every process started from here finds it whatever its TMPDIR: the agent's, its scripts',
  // the MCP server's, a consult agent's runner)
  process.env.SB_RUNNER_PORTS = sock;
  try {
    fs.rmSync(sock, { force: true });
  } catch {}
  const srv = net.createServer((c) => {
    let buf = "";
    let release: (() => void) | null = null;
    c.setEncoding("latin1");
    c.on("data", (d: string) => {
      if (release) return;
      buf += d;
      const nl = buf.indexOf("\n");
      if (nl < 0) {
        if (buf.length > 64) c.destroy();
        return;
      }
      const m = /^REFUSE (\d{1,5})$/.exec(buf.slice(0, nl));
      const port = m ? Number(m[1]) : 0;
      if (port < 1 || port > 65535) return void c.destroy();
      release = hold(port);
      c.write("OK\n");
    });
    const end = () => release?.();
    c.on("close", end);
    c.on("error", end);
  });
  srv.on("error", () => {});
  srv.listen(sock, () => {
    try {
      fs.chmodSync(sock, 0o600);
    } catch {}
  });
  return srv;
}

// register tells the host runner port is Switchboard's own, until the returned call (or this
// process's end). A process the host runner started (SB_RUNNER_PORTS set) fails closed when the
// registry doesn't answer; without one (no host runner, as in a tool's tests) there is no browser
// to refuse the port to.
export function register(port: number): Promise<() => void> {
  if (serving) return Promise.resolve(hold(port));
  const sock = portsSock();
  const strict = !!process.env.SB_RUNNER_PORTS;
  return new Promise((resolve, reject) => {
    const c = net.connect(sock);
    let got = "";
    const timer = setTimeout(() => {
      c.destroy();
      reject(new Error("the runner didn't take the port's registration"));
    }, 5000);
    c.on("data", (d) => {
      got += d.toString("latin1");
      if (got.startsWith("OK\n")) {
        clearTimeout(timer);
        resolve(() => c.destroy());
      }
    });
    c.on("error", (e: any) => {
      clearTimeout(timer);
      // (no socket, or one nobody serves, and no host runner said where: nothing answers the
      // browser either)
      if (!strict && (e?.code === "ENOENT" || e?.code === "ECONNREFUSED")) resolve(() => {});
      else reject(e);
    });
    c.on("close", () => {
      clearTimeout(timer);
      // (closed before its answer: not registered. After it, this changes nothing)
      reject(new Error("the runner closed the port's registration"));
    });
    c.write(`REFUSE ${port}\n`);
  });
}

// listenTCP listens on host:port (0: any) for its class and resolves with the port. A
// "switchboard" listener is refused to the browser before the promise resolves (so before
// anyone is told where it is), until the server closes; if it can't be registered, it is closed
// and the promise rejects.
export function listenTCP(srv: net.Server, cls: ListenerClass, port: number, host: string): Promise<number> {
  return new Promise((resolve, reject) => {
    const fail = (e: any) => reject(e);
    srv.once("error", fail);
    srv.listen(port, host, () => {
      srv.off("error", fail);
      const p = (srv.address() as net.AddressInfo).port;
      if (cls !== "switchboard") return resolve(p);
      register(p).then(
        (release) => {
          srv.once("close", release);
          resolve(p);
        },
        (e) => {
          srv.close();
          reject(e);
        },
      );
    });
  });
}

// listenUnix listens on a Unix socket (no port: nothing the browser can name).
export function listenUnix(srv: net.Server, sock: string, ready?: () => void): net.Server {
  return srv.listen(sock, ready);
}
