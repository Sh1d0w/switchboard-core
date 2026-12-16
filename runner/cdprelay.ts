// Agents' browser: the chat's Chrome, reachable in this container at 127.0.0.1:9222 (and
// [::1]:9222: a client asking for localhost may take either), as a Chrome started with
// --remote-debugging-port=9222 would be. Switchboard (internal/chatweb) serves the chat's
// cdp.sock, which connects each connection through to Chrome's debugging port in the browser's
// own unit, and starts the browser on the first debugging request (not on a bare connection).
// Chrome builds its WebSocket addresses from the request's Host, so a client comes back
// through here (spike S3, through two relays).
import path from "node:path";
import { SOCK_DIR } from "./ctl.ts";
import { RESTART_WAIT, relaySock } from "./sockrelay.ts";

export const CDP_PORT = 9222;

// relayCDP runs for the container's life, while the chat has its cdp.sock.
export function relayCDP(sock = path.join(SOCK_DIR, "cdp.sock"), port = CDP_PORT, hosts = ["127.0.0.1", "::1"]): Promise<never> {
  return relaySock(sock, port, hosts, "the chat's browser isn't reachable at 127.0.0.1:9222 (something else listens there)", RESTART_WAIT);
}
