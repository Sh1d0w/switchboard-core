// Android devices for agents: the chat's emulator, reachable in this container as a
// computer's own emulator is, at 127.0.0.1:5555 (adb's emulator-5554). Switchboard
// (internal/chatdev) serves the chat's adb.sock, which connects each connection through to
// the device's adb; this listens on the port while the socket is there. Only adb's port:
// the emulator's console is never offered.
import fs from "node:fs";
import net from "node:net";
import path from "node:path";
import { SOCK_DIR, sleep } from "./ctl.ts";

export const ADB_PORT = 5555;

// relayADB runs for the container's life: while the chat has its adb.sock, each connection
// to 127.0.0.1:<port> is joined to a connection to the socket.
export async function relayADB(sock = path.join(SOCK_DIR, "adb.sock"), port = ADB_PORT): Promise<never> {
  let srv: net.Server | null = null;
  let warned = false;
  for (;;) {
    const there = fs.existsSync(sock);
    if (there && !srv) {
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
      const ok = await new Promise<boolean>((resolve) => {
        s.once("error", (e: any) => {
          if (!warned) {
            warned = true;
            process.stderr.write(`adb relay: 127.0.0.1:${port}: ${e?.code ?? e}: the Android device isn't reachable at emulator-5554\n`);
          }
          resolve(false);
        });
        s.listen(port, "127.0.0.1", () => resolve(true));
      });
      if (ok) srv = s;
    } else if (!there && srv) {
      srv.close();
      srv = null;
    }
    await sleep(srv ? 10_000 : 5_000);
  }
}
