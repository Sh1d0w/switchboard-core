// Android devices for agents: the chat's emulator, reachable in this container as a
// computer's own emulator is, at 127.0.0.1:5555 (adb's emulator-5554). Switchboard
// (internal/chatdev) serves the chat's adb.sock, which connects each connection through to
// the device's adb; this listens on the port while the socket is there. Only adb's port:
// the emulator's console is never offered.
import path from "node:path";
import { SOCK_DIR } from "./ctl.ts";
import { relaySock } from "./sockrelay.ts";

export const ADB_PORT = 5555;

// relayADB runs for the container's life: while the chat has its adb.sock, each connection
// to 127.0.0.1:<port> is joined to a connection to the socket.
export function relayADB(sock = path.join(SOCK_DIR, "adb.sock"), port = ADB_PORT): Promise<never> {
  return relaySock(sock, port, ["127.0.0.1"], "the Android device isn't reachable at emulator-5554");
}
