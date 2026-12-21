// A small browser driver for agents' flow scripts: screenshots and recorded flows of a web app
// without installing Playwright or Puppeteer (a project without network can't, and on
// 2026-12-08 an agent spent its first minutes on `npm i puppeteer-core`). It drives the chat's
// browser (a Chrome of the chat's own, beside its container, at 127.0.0.1:9222) over the DevTools
// protocol, with Node's own WebSocket. It never starts a browser: agents have one browser, the
// chat's (browser-sidecar plan §12.1). Each open() is a browser context of its own (its own
// window, cookies and storage), gone when the page closes or the script ends.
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
// A file:// page is served to the browser from this container's loopback (the browser has no
// /work of its own). Under `switchboard_record` the page fills the video and a pointer, drawn in
// the page, glides to each click; the recorder films the page itself (record.ts).
//
// Switchboard's own renders (switchboard_graphic, switchboard_motion, sbdoc's HTML to PDF) don't
// use this: they draw with the image's renderer, offline (render.ts).

import crypto from "node:crypto";
import fs from "node:fs";
import http from "node:http";
import net from "node:net";
import path from "node:path";
import { SOCK_DIR } from "./ctl.ts";
import { listenTCP } from "./listeners.ts";

export type OpenOptions = {
  width?: number; // the page's size (default: the recording's, else 1280×800)
  height?: number;
  pointer?: boolean; // a pointer drawn in the page, gliding to each click, with a ring where it lands (default: only while recording)
  slowMo?: number; // ms to pause after each action (default 700 while recording: the viewer sees each result; 350 in a recording in real time, pace: false; else 0)
  typeDelay?: number; // ms between typed letters (default 90 while recording, paced: readable; else 45)
  dark?: boolean; // prefers-color-scheme: dark
  mobile?: boolean; // a phone: touch, and device scale 2 (width/height default 390×844)
  headless?: boolean; // not recorded, even under switchboard_record (a page the video shouldn't show)
  scale?: number; // device scale (0.5: half the pixels, the same layout; 2: sharp screenshots)
  // the page magnified, laid out at width / zoom: in a 1080×1920 recording, zoom 2.77 is a
  // phone's 390 px layout filling the video, sharp
  zoom?: number;
};

type Target = string | { x: number; y: number };

const SECTION_MS = 1500; // a page opened in a paced recording stays this long before the next step (record.ts SECTION_HOLD)

// The chat's browser's debugging port (cdprelay.ts); tests point it at a browser of their own.
export const cdpEndpoint = () => (process.env.SB_BROWSER_CDP || "http://127.0.0.1:9222").replace(/\/+$/, "");

// The click ring: where a click landed, for a recording.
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

// The pointer, drawn in the page (the browser has no screen with a pointer to film): an arrow
// that follows the page's own mouse moves, which glide() sends on the way to each click.
const POINTER_JS = `(() => {
  if (window.__sbPointer) return;
  window.__sbPointer = true;
  let el = null;
  addEventListener("mousemove", (e) => {
    if (!el || !el.isConnected) {
      el = document.createElement("div");
      el.style.cssText = "position:fixed;left:0;top:0;width:20px;height:24px;z-index:2147483647;pointer-events:none;will-change:transform";
      el.innerHTML = '<svg width="20" height="24" viewBox="0 0 20 24"><path d="M2 2v18l4.6-4.4 3 6.6 3-1.3-3-6.5h6.4z" fill="#fff" stroke="#000" stroke-width="1.5" stroke-linejoin="round"/></svg>';
      (document.body || document.documentElement).append(el);
    }
    el.style.transform = "translate(" + (e.clientX - 2) + "px," + (e.clientY - 2) + "px)";
  }, { capture: true, passive: true });
})();`;

// ---- the DevTools protocol: one connection, its targets' sessions (flat) ----

// A connection's transport: the browser's WebSocket (the chat's browser), or a pipe (the renderer, render.ts).
export type Wire = { send(s: string): void; onMessage(f: (s: string) => void): void; onClose(f: () => void): void; close(): void };

export class CDP {
  private next = 1;
  private waiting = new Map<number, { resolve: (v: any) => void; reject: (e: Error) => void; method: string }>();
  private listeners: ((method: string, params: any, sessionId?: string) => void)[] = [];
  private closed = false;
  private wire: Wire;
  constructor(wire: Wire) {
    this.wire = wire;
    wire.onMessage((s) => {
      let m: any;
      try {
        m = JSON.parse(s);
      } catch {
        return;
      }
      if (m.id !== undefined) {
        const w = this.waiting.get(m.id);
        if (!w) return;
        this.waiting.delete(m.id);
        if (m.error) w.reject(new Error(`${w.method}: ${m.error.message}`));
        else w.resolve(m.result);
      } else for (const l of [...this.listeners]) l(m.method, m.params, m.sessionId);
    });
    wire.onClose(() => this.gone());
  }
  /** A connection to a WebSocket debugging URL (ws://…/devtools/browser/…). */
  static async websocket(url: string): Promise<CDP> {
    const ws = new WebSocket(url);
    await new Promise<void>((res, rej) => {
      // (a relay that takes the connection and a browser behind it that never answers: not a wait for ever)
      const t = setTimeout(() => {
        ws.close();
        rej(new Error("the browser didn't answer in 20 s"));
      }, 20_000);
      ws.addEventListener("open", () => (clearTimeout(t), res()), { once: true });
      ws.addEventListener("error", () => (clearTimeout(t), rej(new Error("couldn't connect to the browser"))), { once: true });
    });
    return new CDP({
      send: (s) => ws.send(s),
      onMessage: (f) => ws.addEventListener("message", (ev: MessageEvent) => f(String(ev.data))),
      onClose: (f) => ws.addEventListener("close", f),
      close: () => ws.close(),
    });
  }
  get isClosed() {
    return this.closed;
  }
  send(method: string, params: Record<string, unknown> = {}, sessionId?: string): Promise<any> {
    // (a browser that's gone answers nothing: a call after it would wait for ever)
    if (this.closed) return Promise.reject(new Error("the browser closed"));
    const id = this.next++;
    return new Promise((resolve, reject) => {
      this.waiting.set(id, { resolve, reject, method });
      this.wire.send(JSON.stringify({ id, method, params, ...(sessionId ? { sessionId } : {}) }));
    });
  }
  /** Listen to events (every session's); returns the call that stops listening. */
  on(l: (method: string, params: any, sessionId?: string) => void): () => void {
    this.listeners.push(l);
    return () => {
      this.listeners = this.listeners.filter((x) => x !== l);
    };
  }
  /** A target's session on this connection (Target.attachToTarget with flatten). */
  session(sessionId: string): Session {
    return new Session(this, sessionId);
  }
  close() {
    this.gone();
    try {
      this.wire.close();
    } catch {}
  }
  private gone() {
    this.closed = true;
    for (const w of this.waiting.values()) w.reject(new Error("the browser closed"));
    this.waiting.clear();
  }
}

/** One target's session: its calls and its events. */
export class Session {
  readonly cdp: CDP;
  readonly id: string;
  constructor(cdp: CDP, id: string) {
    this.cdp = cdp;
    this.id = id;
  }
  send(method: string, params: Record<string, unknown> = {}): Promise<any> {
    return this.cdp.send(method, params, this.id);
  }
  on(l: (method: string, params: any) => void): () => void {
    return this.cdp.on((m, p, s) => {
      if (s === this.id) l(m, p);
    });
  }
}

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

// The recording's size (switchboard_record sets SB_RECORD_SIZE), so the page fills it.
function screenSize(): { width: number; height: number } | null {
  const m = /^(\d+)x(\d+)$/.exec(process.env.SB_RECORD_SIZE ?? "");
  return m ? { width: Number(m[1]), height: Number(m[2]) } : null;
}

/** How a page ends: close() asks (its browser context disposed), kill() doesn't wait for anything. */
export type Ending = { close: () => Promise<void>; kill: () => void };

export type PageOptions = { pointer: boolean; slowMo: number; typeDelay?: number; sectionMs?: number; mapURL?: (url: string) => Promise<string> };

export class Page {
  /** What went wrong in the page: uncaught exceptions, console.error, failed requests. */
  readonly errors: string[] = [];
  /** The page's target (its id in the browser). */
  targetId = "";
  private px = -100;
  private py = -100;
  private cdp: Session;
  private ending: Ending;
  private pointer: boolean;
  private slowMo: number;
  private typeDelay: number;
  private sectionMs: number; // (0: not a paced recording, a new page gets no pause of its own)
  private mapURL: (url: string) => Promise<string>;
  private ended = false;
  constructor(cdp: Session, ending: Ending, o: PageOptions) {
    this.cdp = cdp;
    this.ending = ending;
    this.pointer = o.pointer;
    this.slowMo = o.slowMo;
    this.typeDelay = o.typeDelay ?? 45;
    this.sectionMs = o.sectionMs ?? 0;
    this.mapURL = o.mapURL ?? (async (u) => u);
    cdp.on((method, p) => {
      if (method === "Runtime.exceptionThrown") this.errors.push("exception: " + (p.exceptionDetails?.exception?.description ?? p.exceptionDetails?.text ?? "?").split("\n")[0]);
      else if (method === "Runtime.consoleAPICalled" && p.type === "error")
        this.errors.push("console.error: " + (p.args ?? []).map((a: any) => a.value ?? a.description ?? "").join(" ").slice(0, 300));
      else if (method === "Log.entryAdded" && p.entry?.level === "error") this.errors.push(`${p.entry.source}: ${p.entry.text}`.slice(0, 300) + (p.entry.url ? ` (${p.entry.url})` : ""));
    });
  }

  /** The page's own DevTools session (for what this driver has no call for). */
  get session(): Session {
    return this.cdp;
  }


  /** Go to a URL and wait for it to load. */
  async goto(url: string, timeoutMs = 15_000) {
    const loaded = this.event("Page.loadEventFired", timeoutMs);
    loaded.catch(() => {}); // (a navigation that fails never loads: no unhandled rejection later)
    const r = await this.mapURL(url)
      .then((to) => this.cdp.send("Page.navigate", { url: to }))
      .catch((e) => ({ errorText: String(e?.message ?? e) }));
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

  /** Close the page (its browser context: never the browser, which is the chat's). Prints the page's errors (exceptions, console.error, failed loads), if any. */
  async close() {
    if (this.ended) return;
    this.ended = true;
    if (process.env.SB_RECORDING) await sleep(1200); // (the video ends on the last state, held long enough to read)
    if (this.errors.length) console.error(`Page errors (${this.errors.length}):\n  ` + this.errors.slice(0, 20).join("\n  "));
    await this.ending.close();
  }

  /** Ends it at once, without asking it (a page that doesn't answer: a loop in its script). */
  kill() {
    this.ended = true;
    this.ending.kill();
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
      if (this.pointer) await sleep(16);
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


export type Prepare = { width: number; height: number; scale?: number; mobile?: boolean; dark?: boolean; zoom?: number; pointer?: boolean };

/** A new page's settings: its events, its exact size and scale (the window's frame, if any, aside), a phone's touch, dark, zoom, and the finder. */
export async function prepare(page: Page, o: Prepare) {
  const cdp = page.session;
  await cdp.send("Page.enable");
  await cdp.send("Runtime.enable");
  await cdp.send("Log.enable");
  await cdp.send("Emulation.setDeviceMetricsOverride", { width: o.width, height: o.height, deviceScaleFactor: o.scale ?? (o.mobile ? 2 : 1), mobile: !!o.mobile });
  if (o.mobile) await cdp.send("Emulation.setTouchEmulationEnabled", { enabled: true, maxTouchPoints: 5 });
  if (o.dark) await cdp.send("Emulation.setEmulatedMedia", { features: [{ name: "prefers-color-scheme", value: "dark" }] });
  const zoom = o.zoom && o.zoom > 0 && o.zoom !== 1 ? o.zoom : 0;
  const ZOOM_JS = zoom ? `(()=>{const z=()=>{if(document.documentElement)document.documentElement.style.zoom="${zoom}";};z();document.addEventListener("readystatechange",z);})();` : "";
  await cdp.send("Page.addScriptToEvaluateOnNewDocument", { source: FIND_JS + (o.pointer ? RING_JS + POINTER_JS : "") + ZOOM_JS });
  await page.eval(FIND_JS);
}

// ---- the chat's browser ----

// Why there is no browser to attach to: the chat has none (no cdp.sock: the project's browser is
// off, or its machine can't run one; Switchboard may say why in SB_BROWSER_NONE), or it didn't
// answer. The words agents read; the fix is never to install a browser.
function noBrowser(cause: string): string {
  if (!process.env.SB_BROWSER_CDP && !fs.existsSync(path.join(SOCK_DIR, "cdp.sock"))) {
    const why = (process.env.SB_BROWSER_NONE ?? "").trim() || "the project's browser is off, or this chat's machine can't run one";
    return (
      `no browser on this machine: this chat has no browser (${why}). Web pages can't be opened, screenshotted or recorded here; ` +
      "graphics, motion videos and HTML to PDF still work. Don't install a browser: say that you couldn't show it, and why"
    );
  }
  return `the chat's browser at ${cdpEndpoint()} didn't answer (${cause}). Try again in a moment; switchboard_browser_start starts it and says why it can't`;
}

/** A connection to the chat's browser (its first debugging request starts it, which can take a few seconds). */
export async function attachBrowser(): Promise<CDP> {
  // (127.0.0.1:9222 is the relay of cdp.sock, cdprelay.ts: without either, whatever answers there isn't the chat's)
  if (!process.env.SB_BROWSER_CDP && !fs.existsSync(path.join(SOCK_DIR, "cdp.sock"))) throw new Error(noBrowser("no cdp.sock"));
  let r: Response;
  try {
    r = await fetch(cdpEndpoint() + "/json/version", { signal: AbortSignal.timeout(45_000) });
  } catch (e: any) {
    throw new Error(noBrowser(String(e?.cause?.code ?? e?.cause?.message ?? e?.message ?? e)));
  }
  const body = await r.text().catch(() => "");
  // (the browser's own answer when it can't start: held by the user's Stop, out of memory…)
  if (!r.ok) throw new Error(`the chat's browser didn't start: ${body.trim().slice(0, 300) || `HTTP ${r.status}`}`);
  let ws = "";
  try {
    ws = String(JSON.parse(body).webSocketDebuggerUrl ?? "");
  } catch {}
  if (!ws.startsWith("ws://")) throw new Error(`the chat's browser answered without a debugging address (${body.slice(0, 120)})`);
  // (Chrome builds the address from the request's Host: the endpoint's, through the relay)
  const u = new URL(ws);
  const e = new URL(cdpEndpoint());
  u.host = e.host;
  return await CDP.websocket(u.toString()).catch((err) => {
    throw new Error(noBrowser(String(err?.message ?? err)));
  });
}

// ---- file:// pages, served to the browser from this container's loopback ----

const MIME: Record<string, string> = {
  ".html": "text/html; charset=utf-8", ".htm": "text/html; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".mjs": "text/javascript; charset=utf-8",
  ".css": "text/css; charset=utf-8", ".json": "application/json", ".svg": "image/svg+xml", ".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
  ".gif": "image/gif", ".webp": "image/webp", ".avif": "image/avif", ".ico": "image/x-icon", ".woff": "font/woff", ".woff2": "font/woff2", ".ttf": "font/ttf",
  ".otf": "font/otf", ".mp4": "video/mp4", ".webm": "video/webm", ".mp3": "audio/mpeg", ".wav": "audio/wav", ".ogg": "audio/ogg", ".wasm": "application/wasm",
  ".txt": "text/plain; charset=utf-8", ".xml": "application/xml", ".pdf": "application/pdf",
};

// One server per script, while it has pages: http://127.0.0.1:<port>/<token>/<the file's path>.
// The token keeps other pages from guessing it (the browser's own rules already keep a site from
// reading the chat's localhost, plan §4.5). It serves the folders of the pages the script opened,
// not the machine: a file:// page can't read other files with fetch, but these pages share one
// http origin, in a browser with a network, so a script in one (a library from a CDN) could
// otherwise read any file of the chat's (/proc/self/environ, a key in the home folder) and send
// it away. A page in the workspace gets the workspace, as a dev server started there gives; a
// page elsewhere, its own folder.
let files: { base: string; srv: http.Server; pages: number } | null = null;
let filesStarting: Promise<string> | null = null;
const roots = new Set<string>();
const WORK = path.resolve(process.env.SB_WORK_DIR || "/work");
const within = (f: string, dir: string) => f === dir || f.startsWith(dir.endsWith(path.sep) ? dir : dir + path.sep);
const real = (f: string) => {
  try {
    return fs.realpathSync(f);
  } catch {
    return f;
  }
};

/** A page's file may be served, with its folder (the workspace, for a page in it). */
function allowPage(file: string) {
  const f = path.resolve(file);
  const dir = [WORK, real(WORK)].some((w) => within(f, w) || within(real(f), w)) ? WORK : path.dirname(f);
  roots.add(dir);
  roots.add(real(dir));
}

// (by its name and by where a link in it leads: both inside what's served)
const served = (f: string) => [f, real(f)].every((x) => [...roots].some((r) => within(x, r)));

function startFiles(): Promise<string> {
  if (files) return Promise.resolve(files.base);
  if (filesStarting) return filesStarting;
  const token = crypto.randomBytes(16).toString("hex");
  const srv = http.createServer((req, res) => {
    try {
      const u = new URL(req.url ?? "/", "http://x");
      if (!u.pathname.startsWith(`/${token}/`) || (req.method !== "GET" && req.method !== "HEAD")) {
        res.writeHead(404);
        return res.end();
      }
      const f = path.resolve("/", ...u.pathname.slice(token.length + 2).split("/").map(decodeURIComponent));
      if (!served(f)) {
        res.writeHead(403, { "content-type": "text/plain" });
        return res.end(`not served: ${f} is outside the folders of the pages this script opened (${[...roots].join(", ")}). Put the file there, or open it with open("file://…")`);
      }
      const st = fs.statSync(f, { throwIfNoEntry: false });
      if (!st?.isFile()) {
        res.writeHead(404, { "content-type": "text/plain" });
        return res.end("not found: " + f);
      }
      const type = MIME[path.extname(f).toLowerCase()] ?? "application/octet-stream";
      // (a byte range: <video> and <audio> seek with them)
      const m = /^bytes=(\d*)-(\d*)$/.exec(String(req.headers.range ?? ""));
      if (m && (m[1] || m[2])) {
        const start = m[1] ? Number(m[1]) : Math.max(0, st.size - Number(m[2]));
        const end = m[1] && m[2] ? Math.min(Number(m[2]), st.size - 1) : st.size - 1;
        if (start >= st.size || start > end) {
          res.writeHead(416, { "content-range": `bytes */${st.size}` });
          return res.end();
        }
        res.writeHead(206, { "content-type": type, "content-range": `bytes ${start}-${end}/${st.size}`, "accept-ranges": "bytes", "content-length": end - start + 1, "cache-control": "no-store" });
        if (req.method === "HEAD") return res.end();
        return void fs.createReadStream(f, { start, end }).on("error", () => res.destroy()).pipe(res);
      }
      res.writeHead(200, { "content-type": type, "accept-ranges": "bytes", "content-length": st.size, "cache-control": "no-store" });
      if (req.method === "HEAD") return res.end();
      fs.createReadStream(f).on("error", () => res.destroy()).pipe(res);
    } catch {
      if (!res.headersSent) res.writeHead(400);
      res.end();
    }
  });
  // (the browser's to reach: "browser", listeners.ts)
  filesStarting = listenTCP(srv, "browser", 0, "127.0.0.1").then(
    (port) => {
      srv.unref(); // (it doesn't keep a script that's done from ending)
      files = { base: `http://127.0.0.1:${port}/${token}`, srv, pages: 0 };
      filesStarting = null;
      return files.base;
    },
    (e) => {
      filesStarting = null;
      throw e;
    },
  );
  return filesStarting;
}

/** A file:// address as the browser reaches it (other addresses as they are). */
export async function browserURL(url: string): Promise<string> {
  if (!/^file:/i.test(url)) return url;
  const u = new URL(url);
  allowPage(decodeURIComponent(u.pathname));
  const base = await startFiles();
  return base + u.pathname + u.search + u.hash;
}

// ---- recordings ----

// Under switchboard_record (SB_RECORD_SOCK): the page tells the recorder which target to film and
// at what scale; the connection stays open while the page does (its end: the page closed).
function tellRecorder(targetId: string, scale: number): Promise<net.Socket | null> {
  const sock = process.env.SB_RECORD_SOCK;
  if (!sock) return Promise.resolve(null);
  return new Promise((resolve, reject) => {
    const c = net.connect(sock);
    let got = "";
    const t = setTimeout(() => {
      c.destroy();
      reject(new Error("the recorder didn't answer"));
    }, 5000);
    c.on("data", (d) => {
      got += d.toString("latin1");
      if (got.includes("\n")) {
        clearTimeout(t);
        if (got.startsWith("OK")) resolve(c);
        else {
          c.destroy();
          reject(new Error(got.trim()));
        }
      }
    });
    c.on("error", (e) => {
      clearTimeout(t);
      reject(e);
    });
    c.write(`PAGE ${targetId} ${scale}\n`);
  });
}

/** Open a page in the chat's browser, in a browser context of its own. */
export async function open(url: string, opts: OpenOptions = {}): Promise<Page> {
  const screen = screenSize();
  const recording = !opts.headless && !!process.env.SB_RECORD_SOCK;
  const width = opts.width ?? (opts.mobile ? 390 : (recording && screen?.width) || 1280);
  const height = opts.height ?? (opts.mobile ? 844 : (recording && screen?.height) || 800);
  const pointer = opts.pointer ?? (recording && process.env.SB_RECORD_POINTER !== "0");
  // (switchboard_record with pace: false sets SB_RECORD_PACE=0: real time, the pauses as they were before pacing)
  const paced = recording && process.env.SB_RECORD_PACE !== "0";
  const slowMo = opts.slowMo ?? (paced ? 700 : recording ? 350 : 0);
  const typeDelay = opts.typeDelay ?? (paced ? 90 : 45);
  const scale = opts.scale ?? (opts.mobile ? 2 : 1);
  const b = await attachBrowser();
  let rec: net.Socket | null = null;
  let counted = false;
  const done = () => {
    rec?.destroy();
    rec = null;
    if (counted && files && --files.pages <= 0) {
      files.srv.close();
      files = null;
    }
    counted = false;
  };
  try {
    // its own context: the agent's other pages, and the user's, keep their cookies to themselves;
    // disposed with this connection, so a script that dies leaves nothing open
    const { browserContextId } = await b.send("Target.createBrowserContext", { disposeOnDetach: true });
    const { targetId } = await b.send("Target.createTarget", { url: "about:blank", browserContextId });
    const { sessionId } = await b.send("Target.attachToTarget", { targetId, flatten: true });
    const ending: Ending = {
      close: async () => {
        done();
        await b.send("Target.disposeBrowserContext", { browserContextId }).catch(() => {});
        b.close();
      },
      kill: () => {
        done();
        b.close();
      },
    };
    const mapURL = async (u: string) => {
      if (/^file:/i.test(u) && !counted) {
        await startFiles();
        files!.pages++;
        counted = true;
      }
      return browserURL(u);
    };
    const page = new Page(b.session(sessionId), ending, { pointer, slowMo, typeDelay, sectionMs: paced ? SECTION_MS : 0, mapURL });
    page.targetId = targetId;
    await prepare(page, { width, height, scale, mobile: opts.mobile, dark: opts.dark, zoom: opts.zoom, pointer });
    if (recording) rec = await tellRecorder(targetId, scale).catch((e) => (console.error(`(not recorded: ${e.message})`), null));
    if (url) await page.goto(url);
    return page;
  } catch (e) {
    done();
    b.close(); // (a page that didn't open: its context goes with the connection)
    throw e;
  }
}
