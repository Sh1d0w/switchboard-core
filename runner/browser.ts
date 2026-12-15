// A small browser driver for agents' flow scripts: screenshots and recorded flows of a web app
// without installing Playwright or Puppeteer (a project without network can't, and on
// 2026-12-08 an agent spent its first minutes on `npm i puppeteer-core`). It drives the image's
// Chromium over the DevTools protocol, with Node's own WebSocket.
//
//   import { open } from "/sb/runner/browser.ts";
//   const page = await open("http://127.0.0.1:8000");
//   await page.click("#menu");            // a CSS selector, or "text=Settings"
//   await page.type("#title", "Buy milk");
//   await page.press("Escape");           // also: hover, dblclick, click(t, {button: "right"}),
//                                          // drag(from, to), select(sel, option), scroll(dy), waitFor
//   await page.screenshot("/work/.scratch/after.png");
//   await page.close();                    // prints the page's errors, if it had any
//
// Under `switchboard_record` (DISPLAY set) the window fills the recorded screen and the pointer
// glides to each click, so the video shows what was clicked; without a display it runs headless.

import { spawn, spawnSync, type ChildProcess } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { register } from "./listeners.ts";

export type OpenOptions = {
  width?: number; // the page's size (default: the recorded screen's, else 1280×800)
  height?: number;
  pointer?: boolean; // move the screen's pointer to each click, with a ring where it lands (default: only while recording)
  slowMo?: number; // ms to pause after each action (default 700 while recording: the viewer sees each result; 350 in a recording in real time, pace: false; else 0)
  typeDelay?: number; // ms between typed letters (default 90 while recording, paced: readable; else 45)
  dark?: boolean; // prefers-color-scheme: dark
  mobile?: boolean; // a phone: touch, and device scale 2 (width/height default 390×844)
  headless?: boolean; // headless even on a screen (a video's frames are rendered, not recorded)
  scale?: number; // device scale (0.5: half the pixels, the same layout)
  // the page magnified, laid out at width / zoom: on a recorded 1080×1920 screen, zoom 2.77 is a
  // phone's 390 px layout filling the screen, sharp (scale only sharpens screenshots)
  zoom?: number;
};

type Target = string | { x: number; y: number };

const SECTION_MS = 1500; // a page opened in a paced recording stays this long before the next step (record.ts SECTION_HOLD)

const CHROMIUM = ["/usr/bin/chromium", "/usr/bin/chromium-browser", "/usr/bin/google-chrome"].find((p) => fs.existsSync(p)) ?? "chromium";

// The click ring: where a click landed, for a recording (the pointer itself is the screen's
// real one, moved with xdotool, which switchboard_record draws).
const RING_JS = `(() => {
  if (window.__sbRing) return;
  window.__sbRing = (x, y) => {
    const ring = document.createElement("div");
    ring.style.cssText = "position:fixed;left:" + x + "px;top:" + y + "px;width:34px;height:34px;margin:-17px 0 0 -17px;border-radius:50%;" +
      "border:3px solid rgba(37,99,235,.85);z-index:2147483647;pointer-events:none;opacity:0";
    (document.body || document.documentElement).append(ring);
    ring.animate([{ opacity: 1, transform: "scale(.4)" }, { opacity: 0, transform: "scale(1.3)" }], { duration: 450, easing: "ease-out" }).onfinish = () => ring.remove();
  };
})();`;

// The screen's pointer to (x, y) (the page fills the screen from its top left corner).
function xpointer(x: number, y: number) {
  spawnSync("xdotool", ["mousemove", String(x), String(y)], { stdio: "ignore", timeout: 2000 });
}

class CDP {
  private ws: WebSocket;
  private next = 1;
  private waiting = new Map<number, { resolve: (v: any) => void; reject: (e: Error) => void; method: string }>();
  private listeners: ((method: string, params: any) => void)[] = [];
  private closed = false;
  constructor(ws: WebSocket) {
    this.ws = ws;
    ws.addEventListener("message", (ev: MessageEvent) => {
      const m = JSON.parse(String(ev.data));
      if (m.id !== undefined) {
        const w = this.waiting.get(m.id);
        if (!w) return;
        this.waiting.delete(m.id);
        if (m.error) w.reject(new Error(`${w.method}: ${m.error.message}`));
        else w.resolve(m.result);
      } else for (const l of this.listeners) l(m.method, m.params);
    });
    ws.addEventListener("close", () => {
      this.closed = true;
      for (const w of this.waiting.values()) w.reject(new Error("the browser closed"));
      this.waiting.clear();
    });
  }
  static async connect(url: string): Promise<CDP> {
    const ws = new WebSocket(url);
    await new Promise((res, rej) => {
      ws.addEventListener("open", res, { once: true });
      ws.addEventListener("error", () => rej(new Error("couldn't connect to the browser")), { once: true });
    });
    return new CDP(ws);
  }
  send(method: string, params: Record<string, unknown> = {}): Promise<any> {
    // (a browser that's gone answers nothing: a call after it would wait for ever)
    if (this.closed) return Promise.reject(new Error("the browser closed"));
    const id = this.next++;
    return new Promise((resolve, reject) => {
      this.waiting.set(id, { resolve, reject, method });
      this.ws.send(JSON.stringify({ id, method, params }));
    });
  }
  /** Listen to events; returns the call that stops listening. */
  on(l: (method: string, params: any) => void): () => void {
    this.listeners.push(l);
    return () => {
      this.listeners = this.listeners.filter((x) => x !== l);
    };
  }
  close() {
    this.closed = true;
    for (const w of this.waiting.values()) w.reject(new Error("the browser closed"));
    this.waiting.clear();
    try {
      this.ws.close();
    } catch {}
  }
}

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

// The recorded screen's size (switchboard_record sets SB_RECORD_SIZE), so the window fills it.
function screenSize(): { width: number; height: number } | null {
  const m = /^(\d+)x(\d+)$/.exec(process.env.SB_RECORD_SIZE ?? "");
  return m ? { width: Number(m[1]), height: Number(m[2]) } : null;
}

export class Page {
  /** What went wrong in the page: uncaught exceptions, console.error, failed requests. */
  readonly errors: string[] = [];
  private px = -100;
  private py = -100;
  private cdp: CDP;
  private proc: ChildProcess;
  private dir: string;
  private pointer: boolean;
  private slowMo: number;
  private typeDelay: number;
  private sectionMs: number; // (0: not a paced recording, a new page gets no pause of its own)
  constructor(cdp: CDP, proc: ChildProcess, dir: string, pointer: boolean, slowMo: number, typeDelay = 45, sectionMs = 0) {
    this.cdp = cdp;
    this.proc = proc;
    this.dir = dir;
    this.pointer = pointer;
    this.slowMo = slowMo;
    this.typeDelay = typeDelay;
    this.sectionMs = sectionMs;
    cdp.on((method, p) => {
      if (method === "Runtime.exceptionThrown") this.errors.push("exception: " + (p.exceptionDetails?.exception?.description ?? p.exceptionDetails?.text ?? "?").split("\n")[0]);
      else if (method === "Runtime.consoleAPICalled" && p.type === "error")
        this.errors.push("console.error: " + (p.args ?? []).map((a: any) => a.value ?? a.description ?? "").join(" ").slice(0, 300));
      else if (method === "Log.entryAdded" && p.entry?.level === "error") this.errors.push(`${p.entry.source}: ${p.entry.text}`.slice(0, 300) + (p.entry.url ? ` (${p.entry.url})` : ""));
    });
  }

  /** Go to a URL and wait for it to load. */
  async goto(url: string, timeoutMs = 15_000) {
    const loaded = this.event("Page.loadEventFired", timeoutMs);
    loaded.catch(() => {}); // (a navigation that fails never loads: no unhandled rejection later)
    const r = await this.cdp.send("Page.navigate", { url }).catch((e) => ({ errorText: String(e?.message ?? e) }));
    if (r.errorText) {
      loaded.cancel();
      throw new Error(`couldn't open ${url}: ${r.errorText} (is its server up? start it in the background and wait for its port first)`);
    }
    await loaded;
    await this.settle();
    // (a new page is a new section: in a paced recording it shows longer than a step's result,
    // like the recorder's hold before the next window; never outside one, whatever slowMo is)
    if (this.slowMo && this.sectionMs) await sleep(Math.max(this.slowMo, this.sectionMs));
  }

  /** Run JavaScript in the page and return its (JSON) value. A function is called with args. */
  async eval<T = any>(js: string | ((...a: any[]) => T), ...args: unknown[]): Promise<T> {
    const expr = typeof js === "function" ? `(${js.toString()})(...${JSON.stringify(args)})` : js;
    const r = await this.cdp.send("Runtime.evaluate", { expression: expr, awaitPromise: true, returnByValue: true, userGesture: true });
    if (r.exceptionDetails) throw new Error("eval: " + (r.exceptionDetails.exception?.description ?? r.exceptionDetails.text));
    return r.result?.value;
  }

  /** Wait until a selector (or "text=…") is visible on the page. */
  async waitFor(target: string, timeoutMs = 10_000) {
    const end = Date.now() + timeoutMs;
    for (;;) {
      const box = await this.box(target).catch(() => null);
      if (box) return;
      if (Date.now() > end) throw new Error(`${target} didn't appear within ${timeoutMs} ms`);
      await sleep(100);
    }
  }

  /** Is the element there and visible right now? */
  async visible(target: string): Promise<boolean> {
    return (await this.box(target).catch(() => null)) !== null;
  }

  /** The text of the first element that matches. */
  async text(target: string): Promise<string> {
    return this.eval((sel: string) => (window as any).__sbFind(sel)?.innerText ?? "", target);
  }

  /** Click an element (its centre), or a point {x, y}. button "right" for a context menu, count 2 for a double click. */
  async click(target: Target, opts: { button?: "left" | "right" | "middle"; count?: number } = {}) {
    const { x, y } = await this.point(target);
    const button = opts.button ?? "left";
    await this.glide(x, y);
    if (this.pointer) await this.eval(`window.__sbRing && window.__sbRing(${x}, ${y})`).catch(() => {});
    for (let n = 1; n <= (opts.count ?? 1); n++) {
      await this.cdp.send("Input.dispatchMouseEvent", { type: "mousePressed", x, y, button, clickCount: n });
      await this.cdp.send("Input.dispatchMouseEvent", { type: "mouseReleased", x, y, button, clickCount: n });
    }
    await this.after();
  }

  /** Double-click an element or a point. */
  dblclick(target: Target) {
    return this.click(target, { count: 2 });
  }

  /** Drag from one element or point to another (a slider, a card into a column, a splitter). */
  async drag(from: Target, to: Target, ms = 500) {
    const a = await this.point(from);
    const b = await this.point(to);
    await this.glide(a.x, a.y);
    await this.cdp.send("Input.dispatchMouseEvent", { type: "mousePressed", x: a.x, y: a.y, button: "left", buttons: 1, clickCount: 1 });
    const steps = Math.max(5, Math.round(ms / 20));
    for (let i = 1; i <= steps; i++) {
      const x = Math.round(a.x + ((b.x - a.x) * i) / steps);
      const y = Math.round(a.y + ((b.y - a.y) * i) / steps);
      await this.cdp.send("Input.dispatchMouseEvent", { type: "mouseMoved", x, y, button: "left", buttons: 1 });
      if (this.pointer) xpointer(x, y);
      await sleep(ms / steps);
    }
    await this.cdp.send("Input.dispatchMouseEvent", { type: "mouseReleased", x: b.x, y: b.y, button: "left", buttons: 0, clickCount: 1 });
    this.px = b.x;
    this.py = b.y;
    await this.after();
  }

  /** Choose an option of a <select> by its value or its text. */
  async select(target: string, option: string) {
    await this.hover(target);
    const ok = await this.eval((sel: string, want: string) => {
      const el = (window as any).__sbFind(sel) as HTMLSelectElement | null;
      if (!el || el.tagName !== "SELECT") return false;
      const o = [...el.options].find((o) => o.value === want || o.text.trim() === want);
      if (!o) return false;
      el.value = o.value;
      el.dispatchEvent(new Event("input", { bubbles: true }));
      el.dispatchEvent(new Event("change", { bubbles: true }));
      return true;
    }, target, option);
    if (!ok) throw new Error(`${target} isn't a <select> with an option "${option}"`);
    await this.after();
  }

  /** Move the mouse over an element (hover styles, tooltips). */
  async hover(target: Target) {
    const { x, y } = await this.point(target);
    await this.glide(x, y);
    await this.after();
  }

  /** Click a field and type into it, a key at a time (visible in a recording). */
  async type(target: Target, text: string, delayMs = this.typeDelay) {
    await this.click(target);
    for (const ch of text) {
      await this.cdp.send("Input.insertText", { text: ch });
      if (delayMs) await sleep(delayMs);
    }
    await this.after();
  }

  /** Press a key: Enter, Escape, Tab, Backspace, ArrowDown, a letter… */
  async press(key: string) {
    const k = KEYS[key] ?? { key, code: key.length === 1 ? `Key${key.toUpperCase()}` : key, keyCode: key.length === 1 ? key.toUpperCase().charCodeAt(0) : 0, text: key.length === 1 ? key : undefined };
    const base = { key: k.key, code: k.code, windowsVirtualKeyCode: k.keyCode, nativeVirtualKeyCode: k.keyCode };
    await this.cdp.send("Input.dispatchKeyEvent", { type: k.text ? "keyDown" : "rawKeyDown", ...base, text: k.text, unmodifiedText: k.text });
    await this.cdp.send("Input.dispatchKeyEvent", { type: "keyUp", ...base });
    await this.after();
  }

  /** Scroll the page (or the element under the pointer) by dy pixels, smoothly. */
  async scroll(dy: number, at?: Target) {
    const { x, y } = at ? await this.point(at) : { x: Math.max(this.px, 200), y: Math.max(this.py, 200) };
    const steps = Math.max(1, Math.round(Math.abs(dy) / 60));
    for (let i = 0; i < steps; i++) {
      await this.cdp.send("Input.dispatchMouseEvent", { type: "mouseWheel", x, y, deltaX: 0, deltaY: dy / steps });
      await sleep(16);
    }
    await this.after();
  }

  /** Pause, so a recording holds on what's on screen (the viewer needs ~1 s to read a state). */
  wait(ms: number) {
    return sleep(ms);
  }

  /** A PNG of the page as it is now. fullPage: all of it, past the bottom of the window; clip: that part of it. */
  async screenshot(file: string, opts: { fullPage?: boolean; clip?: { x: number; y: number; width: number; height: number } } = {}) {
    let clip: Record<string, number> | undefined = opts.clip ? { ...opts.clip, scale: 1 } : undefined;
    if (opts.fullPage && !clip) {
      // (the whole document: captureBeyondViewport alone still takes the window's size)
      const m = await this.cdp.send("Page.getLayoutMetrics");
      const c = m.cssContentSize ?? m.contentSize;
      clip = { x: 0, y: 0, width: Math.ceil(c.width), height: Math.ceil(c.height), scale: 1 };
    }
    const r = await this.cdp.send("Page.captureScreenshot", { format: "png", captureBeyondViewport: !!opts.fullPage, fromSurface: true, ...(clip ? { clip } : {}) });
    fs.mkdirSync(path.dirname(path.resolve(file)), { recursive: true });
    fs.writeFileSync(file, Buffer.from(r.data, "base64"));
    return file;
  }

  /** The page as it is now, as image bytes (a video frame: no file). */
  async capture(format: "jpeg" | "png" | "webp" = "jpeg", quality = 92): Promise<Buffer> {
    const r = await this.cdp.send("Page.captureScreenshot", { format, ...(format === "png" ? {} : { quality }), fromSurface: true, optimizeForSpeed: true });
    return Buffer.from(r.data, "base64");
  }

  /** Close the browser. Prints the page's errors (exceptions, console.error, failed loads), if any. */
  async close() {
    if (process.env.SB_RECORDING) await sleep(1200); // (the video ends on the last state, held long enough to read)
    if (this.errors.length) console.error(`Page errors (${this.errors.length}):\n  ` + this.errors.slice(0, 20).join("\n  "));
    await this.cdp.send("Browser.close").catch(() => {});
    this.cdp.close();
    if (this.proc.exitCode === null) await Promise.race([new Promise((r) => this.proc.once("exit", r)), sleep(1500)]);
    killBrowser(this.proc); // (its helpers too, and its profile)
    fs.rmSync(this.dir, { recursive: true, force: true });
  }

  /** Ends it at once, without asking it (a page that doesn't answer: a loop in its script). */
  kill() {
    this.cdp.close();
    killBrowser(this.proc);
    fs.rmSync(this.dir, { recursive: true, force: true });
  }

  // ---- internals ----

  private event(name: string, timeoutMs: number): Promise<any> & { cancel: () => void } {
    let off = () => {};
    let t: ReturnType<typeof setTimeout> | undefined;
    const p = new Promise((resolve, reject) => {
      t = setTimeout(() => {
        off();
        reject(new Error(`${name} didn't come within ${timeoutMs} ms`));
      }, timeoutMs);
      off = this.cdp.on((m, params) => {
        if (m === name) {
          clearTimeout(t);
          off();
          resolve(params);
        }
      });
    }) as Promise<any> & { cancel: () => void };
    p.cancel = () => {
      clearTimeout(t);
      off();
    };
    return p;
  }

  private async box(target: string): Promise<{ x: number; y: number; w: number; h: number } | null> {
    return this.eval((sel: string) => {
      const el = (window as any).__sbFind(sel) as Element | null;
      if (!el) return null;
      const r = el.getBoundingClientRect();
      const st = getComputedStyle(el);
      if (r.width < 1 || r.height < 1 || st.visibility === "hidden" || st.display === "none" || Number(st.opacity) === 0) return null;
      return { x: r.left, y: r.top, w: r.width, h: r.height };
    }, target);
  }

  private async point(target: Target): Promise<{ x: number; y: number }> {
    if (typeof target !== "string") return target;
    await this.eval((sel: string) => (window as any).__sbFind(sel)?.scrollIntoView({ block: "nearest", inline: "nearest" }), target);
    const b = await this.box(target);
    if (!b) {
      const there = await this.eval((sel: string) => !!(window as any).__sbFind(sel), target);
      throw new Error(there ? `${target} is on the page but not visible (hidden, zero size or transparent)` : `nothing on the page matches ${target}`);
    }
    return { x: Math.round(b.x + b.w / 2), y: Math.round(b.y + b.h / 2) };
  }

  // The pointer glides to (x, y) (eased, ~300 ms), with real mouse moves on the way (hover).
  private async glide(x: number, y: number) {
    const fromX = this.px < 0 ? x - 120 : this.px;
    const fromY = this.py < 0 ? y + 80 : this.py;
    const steps = this.pointer ? 14 : 1;
    for (let i = 1; i <= steps; i++) {
      const t = i / steps;
      const e = t < 0.5 ? 2 * t * t : 1 - (-2 * t + 2) ** 2 / 2;
      const cx = Math.round(fromX + (x - fromX) * e);
      const cy = Math.round(fromY + (y - fromY) * e);
      await this.cdp.send("Input.dispatchMouseEvent", { type: "mouseMoved", x: cx, y: cy });
      if (this.pointer) {
        xpointer(cx, cy);
        await sleep(16);
      }
    }
    this.px = x;
    this.py = y;
  }

  private async after() {
    await this.settle();
    if (this.slowMo) await sleep(this.slowMo);
  }

  // Two animation frames: what the action changed is drawn.
  private async settle() {
    await this.eval("new Promise(r => requestAnimationFrame(() => requestAnimationFrame(() => r(true))))").catch(() => {});
  }
}

const KEYS: Record<string, { key: string; code: string; keyCode: number; text?: string }> = {
  Enter: { key: "Enter", code: "Enter", keyCode: 13, text: "\r" },
  Escape: { key: "Escape", code: "Escape", keyCode: 27 },
  Tab: { key: "Tab", code: "Tab", keyCode: 9 },
  Backspace: { key: "Backspace", code: "Backspace", keyCode: 8 },
  Delete: { key: "Delete", code: "Delete", keyCode: 46 },
  Space: { key: " ", code: "Space", keyCode: 32, text: " " },
  " ": { key: " ", code: "Space", keyCode: 32, text: " " },
  ArrowUp: { key: "ArrowUp", code: "ArrowUp", keyCode: 38 },
  ArrowDown: { key: "ArrowDown", code: "ArrowDown", keyCode: 40 },
  ArrowLeft: { key: "ArrowLeft", code: "ArrowLeft", keyCode: 37 },
  ArrowRight: { key: "ArrowRight", code: "ArrowRight", keyCode: 39 },
  Home: { key: "Home", code: "Home", keyCode: 36 },
  End: { key: "End", code: "End", keyCode: 35 },
  PageDown: { key: "PageDown", code: "PageDown", keyCode: 34 },
  PageUp: { key: "PageUp", code: "PageUp", keyCode: 33 },
};

// Finding an element: a CSS selector, or "text=Settings" (the smallest visible element whose
// text is that, case and spacing aside; buttons and links first).
const FIND_JS = `window.__sbFind = (sel) => {
  if (!sel.startsWith("text=")) return document.querySelector(sel);
  const want = sel.slice(5).trim().replace(/\\s+/g, " ").toLowerCase();
  const act = "button, a, [role=button], [role=link], [role=menuitem], [role=tab], label, summary, input[type=submit], input[type=button], [onclick]";
  const all = [...document.querySelectorAll(act), ...document.querySelectorAll("li, span, p, div, h1, h2, h3, h4, td, th")];
  const norm = (e) => (e.innerText || e.value || "").trim().replace(/\\s+/g, " ").toLowerCase();
  const vis = (e) => { const r = e.getBoundingClientRect(); return r.width > 0 && r.height > 0; };
  return all.find((e) => norm(e) === want && vis(e)) || all.find((e) => norm(e).includes(want) && vis(e) && e.children.length === 0) || null;
};`;

/** Open a page in Chromium: headed on the recorded screen under switchboard_record, else headless. */
export async function open(url: string, opts: OpenOptions = {}): Promise<Page> {
  const screen = screenSize();
  const recording = !opts.headless && !!process.env.DISPLAY && !!screen;
  const width = opts.width ?? (opts.mobile ? 390 : screen?.width ?? 1280);
  const height = opts.height ?? (opts.mobile ? 844 : screen?.height ?? 800);
  const pointer = opts.pointer ?? recording;
  // (switchboard_record with pace: false sets SB_RECORD_PACE=0: real time, the pauses as they were before pacing)
  const paced = recording && process.env.SB_RECORD_PACE !== "0";
  const slowMo = opts.slowMo ?? (paced ? 700 : recording ? 350 : 0);
  const typeDelay = opts.typeDelay ?? (paced ? 90 : 45);
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "sb-browser-"));
  const args = [
    `--user-data-dir=${dir}`,
    "--remote-debugging-port=0",
    "--no-first-run",
    "--no-default-browser-check",
    "--no-sandbox", // (a chat has no user namespaces; the container is the sandbox)
    "--disable-dev-shm-usage", // (a container's /dev/shm is small)
    "--disable-gpu",
    "--disable-extensions",
    "--disable-background-networking",
    "--disable-component-update",
    "--disable-sync",
    "--disable-features=Translate,MediaRouter,OptimizationHints",
    "--password-store=basic",
    "--hide-crash-restore-bubble",
    "--test-type", // (no "unsupported command-line flag" bar over the page)
    "--force-device-scale-factor=1",
    `--window-size=${width},${height}`,
    "--window-position=0,0",
  ];
  // headless, or on the recorded screen as an app window: no tabs, no address bar
  args.push(recording ? "--kiosk" : "--headless=new");
  args.push("about:blank");
  const proc = spawn(CHROMIUM, args, { stdio: ["ignore", "ignore", "pipe"], env: process.env });
  browsers.set(proc, dir);
  try {
    return await start(proc, dir, url, opts, { width, height, pointer, slowMo, typeDelay, sectionMs: paced ? SECTION_MS : 0 });
  } catch (e) {
    killBrowser(proc); // (a page that didn't open: no browser left behind)
    throw e;
  }
}

// Every browser this script started dies with it (it threw before close(), or was stopped), its
// helpers (zygote, renderers, GPU) too: killing the main process alone leaves them running.
const browsers = new Map<ChildProcess, string>();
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
function killBrowser(p: ChildProcess) {
  if (p.pid) killTree(p.pid);
  const dir = browsers.get(p);
  browsers.delete(p);
  if (dir) fs.rmSync(dir, { recursive: true, force: true });
}
process.on("exit", () => {
  for (const p of [...browsers.keys()]) killBrowser(p);
});
for (const sig of ["SIGTERM", "SIGINT", "SIGHUP"] as const)
  process.once(sig, () => {
    for (const p of [...browsers.keys()]) killBrowser(p);
    process.exit(128 + (sig === "SIGHUP" ? 1 : sig === "SIGINT" ? 2 : 15));
  });

async function start(proc: ChildProcess, dir: string, url: string, opts: OpenOptions, o: { width: number; height: number; pointer: boolean; slowMo: number; typeDelay: number; sectionMs: number }): Promise<Page> {
  const { width, height, pointer, slowMo, typeDelay, sectionMs } = o;
  let stderr = "";
  proc.stderr!.on("data", (d) => (stderr = (stderr + d).slice(-4000)));
  // the port Chromium chose, in its profile
  const portFile = path.join(dir, "DevToolsActivePort");
  let port = 0;
  for (let i = 0; i < 200 && !port; i++) {
    if (proc.exitCode !== null) break;
    try {
      port = Number(fs.readFileSync(portFile, "utf8").split("\n")[0]);
    } catch {}
    if (!port) await sleep(50);
  }
  if (!port) {
    throw new Error("Chromium didn't start: " + stderr.trim().split("\n").slice(-5).join(" | "));
  }
  // (its debugging port drives this Chromium, which runs as the agent: refused to the chat's
  // browser like Switchboard's own listeners, while it runs; listeners.ts)
  const release = await register(port).catch((e) => {
    throw new Error("Chromium's debugging port couldn't be kept from the chat's browser: " + e.message);
  });
  proc.once("exit", release);
  const targets: any[] = await (await fetch(`http://127.0.0.1:${port}/json/list`)).json();
  const tab = targets.find((t) => t.type === "page");
  if (!tab) throw new Error("Chromium has no page open");
  const cdp = await CDP.connect(tab.webSocketDebuggerUrl);
  const page = new Page(cdp, proc, dir, pointer, slowMo, typeDelay, sectionMs);
  await cdp.send("Page.enable");
  await cdp.send("Runtime.enable");
  await cdp.send("Log.enable");
  // the page's size exactly (the window's frame, if any, aside), and the phone's touch and scale
  await cdp.send("Emulation.setDeviceMetricsOverride", { width, height, deviceScaleFactor: opts.scale ?? (opts.mobile ? 2 : 1), mobile: !!opts.mobile });
  if (opts.mobile) await cdp.send("Emulation.setTouchEmulationEnabled", { enabled: true, maxTouchPoints: 5 });
  if (opts.dark) await cdp.send("Emulation.setEmulatedMedia", { features: [{ name: "prefers-color-scheme", value: "dark" }] });
  const zoom = opts.zoom && opts.zoom > 0 && opts.zoom !== 1 ? opts.zoom : 0;
  const ZOOM_JS = zoom ? `(()=>{const z=()=>{if(document.documentElement)document.documentElement.style.zoom="${zoom}";};z();document.addEventListener("readystatechange",z);})();` : "";
  await cdp.send("Page.addScriptToEvaluateOnNewDocument", { source: FIND_JS + (pointer ? RING_JS : "") + ZOOM_JS });
  await page.eval(FIND_JS);
  if (url) await page.goto(url);
  return page;
}
