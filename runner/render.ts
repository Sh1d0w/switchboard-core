// Switchboard's own renders: switchboard_graphic, switchboard_motion and sbdoc's HTML to PDF draw
// pages Switchboard builds from the chat's files with the image's renderer, Chrome for Testing's
// chrome-headless-shell (the chat's browser's version: one pin, switchboard-core:
// internal/chatweb/browser.lock), off PATH at RENDERER. Only this helper starts it, never the
// agent's tools: agents' browser is the chat's (browser.ts). Browser-sidecar plan §12.4.
//
// No network, by its launch: a clean environment (no HTTP(S)_PROXY: the chat's egress is at
// 127.0.0.1:3128), every request through a proxy that refuses (a port nothing serves), loopback
// included (<-loopback>) but for the one page server the render names (motion's), no name
// resolved, and no WebRTC datagrams past that proxy (a page's RTCPeerConnection sent its STUN
// requests straight to any address, measured 2026-12-15: UDP asks no HTTP proxy). Its pages come from file:// (graphic) or that server (motion); a web font or a
// remote picture in them falls back, as offline. Spike S6 (browser-spikes/S6.md): with these
// flags it reached nothing (a public name, a literal address, the egress, other loopback ports)
// while its own server's page loaded; today's launch with the chat's environment reached them all.
//
// It runs as the chat's user in the chat's container, under the chat's caps, with --no-sandbox:
// the container is its sandbox (a chat has no user namespaces; S6: "No usable sandbox!" without it).
// Its DevTools are a pipe (--remote-debugging-pipe): no port anyone else could reach.
//
//   node /sb/runner/render.ts pdf <page.html> <out.pdf>     (sbdoc's HTML to PDF)

import { spawn, type ChildProcess } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import { CDP, Page, prepare } from "./browser.ts";

export const RENDERER = "/usr/lib/switchboard/render/chrome-headless-shell";

// What the renderer's environment keeps of the runner's (what decides how a page draws: its
// language, time zone and fonts), nothing else. HOME and the XDG folders are fontconfig's: the
// fonts and font settings of the chat's user (~/.local/share/fonts, ~/.fonts,
// ~/.config/fontconfig) draw in a render as they do everywhere else in the chat. The renderer's
// own files are in its profile (--user-data-dir), which goes with it.
const KEEP = /^(LANG|LANGUAGE|LC_[A-Z]+|TZ|FONTCONFIG_[A-Z_]+|TMPDIR|XDG_(DATA|CONFIG|CACHE)_HOME)$/;

function cleanEnv(profile: string): Record<string, string> {
  const env: Record<string, string> = { PATH: "/usr/bin:/bin", HOME: process.env.HOME || profile };
  for (const [k, v] of Object.entries(process.env)) if (KEEP.test(k) && v !== undefined) env[k] = v;
  return env;
}

/** The renderer's offline flags. allowPort: the one loopback port its page server listens on (0: none). */
export function offlineFlags(allowPort = 0): string[] {
  return [
    "--proxy-server=http://127.0.0.1:9", // (discard's port: nothing serves it in a chat)
    `--proxy-bypass-list=<-loopback>${allowPort ? `;127.0.0.1:${allowPort}` : ""}`,
    "--host-resolver-rules=MAP * ~NOTFOUND , EXCLUDE 127.0.0.1",
    "--force-webrtc-ip-handling-policy=disable_non_proxied_udp",
  ];
}

/** The flags every render starts with (sbdoc's command line adds its own for --print-to-pdf). */
export function baseFlags(dir: string): string[] {
  return [
    `--user-data-dir=${dir}`,
    "--no-first-run",
    "--no-default-browser-check",
    "--no-sandbox", // (the container is the sandbox: a chat has no user namespaces)
    "--disable-dev-shm-usage", // (a container's /dev/shm is small)
    "--disable-gpu",
    "--disable-extensions",
    "--disable-background-networking",
    "--disable-component-update",
    "--disable-sync",
    "--disable-features=Translate,MediaRouter,OptimizationHints",
    "--password-store=basic",
    "--force-device-scale-factor=1",
  ];
}

/** Why there's no renderer to start (the image is older than this runner), or "". */
export function missing(): string {
  return fs.existsSync(RENDERER) ? "" : `Switchboard's renderer isn't in this chat's image (${RENDERER}): the image predates it; it comes with the chat's next image`;
}

// Every renderer this process started dies with it (a render that threw, or a stopped tool), its
// helpers (zygote, renderers) too: killing the main process alone leaves them running.
const running = new Map<ChildProcess, string>();
function killTree(pid: number) {
  const kids = new Map<number, number[]>();
  for (const d of fs.readdirSync("/proc")) {
    if (!/^\d+$/.test(d)) continue;
    try {
      const stat = fs.readFileSync(`/proc/${d}/stat`, "utf8");
      const ppid = Number(stat.slice(stat.lastIndexOf(")") + 2).split(" ")[1]);
      kids.set(ppid, [...(kids.get(ppid) ?? []), Number(d)]);
    } catch {}
  }
  const all: number[] = [];
  const walk = (p: number) => {
    all.push(p);
    for (const k of kids.get(p) ?? []) walk(k);
  };
  walk(pid);
  for (const p of all)
    try {
      process.kill(p, "SIGKILL");
    } catch {}
}
function kill(p: ChildProcess) {
  // (one that has ended is left alone: its number may be another process's by now, and its
  // helpers end with it, their channel to it closed)
  if (p.pid && p.exitCode === null && p.signalCode === null) killTree(p.pid);
  const dir = running.get(p);
  running.delete(p);
  if (dir) fs.rmSync(dir, { recursive: true, force: true });
}
process.on("exit", () => {
  for (const p of [...running.keys()]) kill(p);
});
for (const sig of ["SIGTERM", "SIGINT", "SIGHUP"] as const)
  process.once(sig, () => {
    for (const p of [...running.keys()]) kill(p);
    process.exit(128 + (sig === "SIGHUP" ? 1 : sig === "SIGINT" ? 2 : 15));
  });

export type RenderOptions = { width: number; height: number; scale?: number; allowPort?: number };

/** A page in a renderer of its own (graphic, motion): the same page API as browser.ts's. */
export async function openRender(url: string, o: RenderOptions): Promise<Page> {
  const why = missing();
  if (why) throw new Error(why);
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "sb-render-"));
  const args = [...baseFlags(dir), ...offlineFlags(o.allowPort ?? 0), "--remote-debugging-pipe", `--window-size=${o.width},${o.height}`, "about:blank"];
  // (fd 3: its commands, fd 4: its answers, each a JSON text ended by a NUL)
  let proc: ChildProcess;
  try {
    proc = spawn(RENDERER, args, { stdio: ["ignore", "ignore", "pipe", "pipe", "pipe"], env: cleanEnv(dir) });
  } catch (e: any) {
    fs.rmSync(dir, { recursive: true, force: true });
    throw new Error("Switchboard's renderer didn't start: " + (e?.message ?? e));
  }
  running.set(proc, dir);
  let stderr = "";
  proc.stderr!.on("data", (d) => (stderr = (stderr + d).slice(-4000)));
  const toIt = proc.stdio[3] as NodeJS.WritableStream & { on: Function };
  const fromIt = proc.stdio[4] as NodeJS.ReadableStream;
  toIt.on("error", () => {});
  (fromIt as any).on("error", () => {});
  let onMsg: (s: string) => void = () => {};
  let onClose: () => void = () => {};
  let buf = "";
  fromIt.on("data", (d: Buffer) => {
    buf += d.toString("utf8");
    for (let i = buf.indexOf("\0"); i >= 0; i = buf.indexOf("\0")) {
      const m = buf.slice(0, i);
      buf = buf.slice(i + 1);
      onMsg(m);
    }
  });
  proc.once("exit", () => onClose());
  // (a start that fails, EACCES or EAGAIN: said below, never an uncaught 'error' in the tool's process)
  let failed = "";
  const noStart = new Promise<boolean>((r) =>
    proc.once("error", (e) => {
      failed = String(e?.message ?? e);
      onClose();
      r(false);
    }),
  );
  const cdp = new CDP({
    send: (s) => void toIt.write(s + "\0"),
    onMessage: (f) => (onMsg = f),
    onClose: (f) => (onClose = f),
    close: () => {},
  });
  // (its pipes, which would hold the script open after it's gone)
  const hangUp = () => {
    for (const s of [toIt, fromIt, proc.stderr]) (s as any)?.destroy?.();
  };
  const ending = {
    close: async () => {
      await cdp.send("Browser.close").catch(() => {});
      cdp.close();
      if (proc.exitCode === null) await Promise.race([new Promise((r) => proc.once("exit", r)), new Promise((r) => setTimeout(r, 1500).unref())]);
      kill(proc);
      hangUp();
    },
    kill: () => {
      cdp.close();
      kill(proc);
      hangUp();
    },
  };
  try {
    const started = await Promise.race([
      cdp.send("Browser.getVersion").then(() => true),
      new Promise<boolean>((r) => proc.once("exit", () => r(false))),
      noStart,
      new Promise<boolean>((r) => setTimeout(() => r(false), 20_000).unref()),
    ]);
    if (!started) throw new Error("Switchboard's renderer didn't start: " + (failed || stderr.trim().split("\n").slice(-5).join(" | ") || "no answer in 20 s"));
    const { targetId } = await cdp.send("Target.createTarget", { url: "about:blank" });
    const { sessionId } = await cdp.send("Target.attachToTarget", { targetId, flatten: true });
    const page = new Page(cdp.session(sessionId), ending, { pointer: false, slowMo: 0 });
    page.targetId = targetId;
    await prepare(page, { width: o.width, height: o.height, scale: o.scale ?? 1 });
    if (url) await page.goto(url);
    return page;
  } catch (e) {
    ending.kill();
    throw e;
  }
}

/** HTML to PDF, with the command line sbdoc measured (S6: page count, sizes and text as Debian's Chromium's). */
export function printToPDF(src: string, out: string, timeoutMs = 120_000): Promise<{ code: number; err: string }> {
  const why = missing();
  if (why) return Promise.resolve({ code: 127, err: why });
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "sb-render-"));
  const args = [
    ...baseFlags(dir),
    ...offlineFlags(0),
    "--no-pdf-header-footer",
    "--run-all-compositor-stages-before-draw",
    "--virtual-time-budget=10000",
    `--print-to-pdf=${path.resolve(out)}`,
    pathToFileURL(path.resolve(src)).href,
  ];
  return new Promise((resolve) => {
    const proc = spawn(RENDERER, args, { stdio: ["ignore", "ignore", "pipe"], env: cleanEnv(dir) });
    running.set(proc, dir);
    let err = "";
    proc.stderr!.on("data", (d) => (err = (err + d).slice(-4000)));
    const t = setTimeout(() => kill(proc), timeoutMs);
    proc.on("error", (e) => (err += String(e)));
    proc.once("close", (code, sig) => {
      clearTimeout(t);
      kill(proc); // (its profile; after a timeout, its helpers)
      resolve({ code: code ?? (sig ? 128 : -1), err });
    });
  });
}

// node render.ts pdf <page.html> <out.pdf>: sbdoc's HTML to PDF (the flags live here, once).
if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  const [cmd, src, out] = process.argv.slice(2);
  if (cmd !== "pdf" || !src || !out) {
    process.stderr.write("usage: render.ts pdf <page.html> <out.pdf>\n");
    process.exit(2);
  }
  const r = await printToPDF(src, out);
  if (r.err.trim()) process.stderr.write(r.err.trim().split("\n").slice(-3).join("\n") + "\n");
  process.exit(r.code === 0 && fs.existsSync(out) && fs.statSync(out).size > 0 ? 0 : r.code || 1);
}
