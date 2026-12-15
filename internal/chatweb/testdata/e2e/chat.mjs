// The chat's side of the browser's end-to-end test (e2e_linux_test.go), run by chat.sh in a
// network namespace of its own: the runner's real relays (runner/cdprelay.ts at 127.0.0.1:9222,
// runner/webrelay.ts dialling in to web.sock), the chat's dev servers (127.0.0.1:8080, and
// [::1]:8081 only), listeners on Switchboard's own ports (4000, 3128, 5555) that count what
// reaches them, and one check, which prints "RESULT <json>" as its last line.
//
//   node --experimental-strip-types chat.mjs <runner dir> <sock dir> <check> [args...]
//
// SB_E2E_CDP points the checks at another debugging address (a hand-run Chrome, for a control).
//
// Checks: sandbox | policy | fileread <path>... | loop | soak <seconds> <tabs> | bare | cdpreq |
// playwright <dir with node_modules/playwright-core>
import fs from "node:fs";
import http from "node:http";
import net from "node:net";
import os from "node:os";
import path from "node:path";
import { createRequire } from "node:module";
import { pathToFileURL } from "node:url";

const [runnerDir, sockDir, check, ...args] = process.argv.slice(2);
const say = (s) => process.stderr.write(`chat.mjs: ${s}\n`);
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const done = (r) => {
  // (written whole before the exit: a pipe's process.stdout.write is asynchronous, and the
  // exit would cut a long result)
  const b = Buffer.from("RESULT " + JSON.stringify(r) + "\n");
  for (let off = 0; off < b.length; ) {
    try {
      off += fs.writeSync(1, b, off);
    } catch (e) {
      if (e.code !== "EAGAIN") throw e;
    }
  }
  process.exit(0);
};
setTimeout(() => {
  process.stdout.write("RESULT " + JSON.stringify({ error: "the check timed out" }) + "\n");
  process.exit(1);
}, 10 * 60_000).unref();

function heavy(i) {
  // A page that keeps a renderer busy (about 100 MB: ten fit the unit's 2 GB as ten real pages
  // did in the spikes, 1.24 GB): a big DOM, a canvas redrawn every frame, a worker,
  // timers that allocate, a CSS animation, and a poll of its own server.
  return `<!doctype html><title>heavy ${i}</title><style>@keyframes s{to{transform:rotate(360deg)}}.r{animation:s 1s linear infinite;width:40px;height:40px;background:#c33;display:inline-block}</style>
<body><h1>heavy ${i}</h1><canvas id=c width=1280 height=800></canvas><div>${'<span class=r></span>'.repeat(40)}</div><table id=t></table>
<script>
window.__frames=0;window.__ticks=0;window.__polls=0;
const t=document.getElementById('t');let rows='';for(let r=0;r<4000;r++){rows+='<tr><td>'+r+'</td><td>'+Math.random().toString(36)+'</td><td><b>'+(r*r)+'</b></td></tr>'}t.innerHTML=rows;
const g=document.getElementById('c').getContext('2d');
(function f(){__frames++;for(let k=0;k<400;k++){g.fillStyle='hsl('+((k*7+__frames)%360)+',70%,50%)';g.beginPath();g.arc(Math.random()*1280,Math.random()*800,Math.random()*30,0,7);g.fill()}requestAnimationFrame(f)})();
let keep=[];setInterval(()=>{__ticks++;const a=new Float64Array(2e5);for(let k=0;k<a.length;k+=7)a[k]=Math.sqrt(k);keep.push(a);if(keep.length>8)keep.shift();JSON.parse(JSON.stringify({x:Array.from({length:5e4},(_,k)=>k)}))},200);
const w=new Worker(URL.createObjectURL(new Blob(['let n=0;setInterval(()=>{let s=0;for(let k=0;k<3e6;k++)s+=Math.sin(k);postMessage(++n)},100)'])));w.onmessage=e=>{window.__worker=e.data};
setInterval(()=>fetch('/poll?i=${i}').then(r=>r.text()).then(()=>__polls++).catch(()=>{}),1000);
</script>`;
}

// ---- the chat's loopback: dev servers and Switchboard's ports ----
const hits = { 4000: 0, 3128: 0, 5555: 0 };
const control = !!process.env.SB_E2E_CDP;
if (!control) {
for (const port of Object.keys(hits)) {
  net.createServer((c) => {
    hits[port]++;
    c.end("HTTP/1.0 200 OK\r\n\r\nswitchboard-port-" + port + " reached\n");
  }).listen(Number(port), "127.0.0.1");
}

http.createServer((req, res) => {
  const u = new URL(req.url, "http://x");
  if (u.pathname === "/heavy") {
    res.writeHead(200, { "content-type": "text/html" });
    return res.end(heavy(u.searchParams.get("i") || "0"));
  }
  if (u.pathname === "/poll") return res.end("ok");
  res.writeHead(200, { "content-type": "text/html" });
  res.end("<!doctype html><title>chat-dev</title><body>chat-dev-8080 " + (req.headers["sec-fetch-site"] || "-") + "</body>");
}).listen(8080, "127.0.0.1");
http.createServer((req, res) => {
  res.writeHead(200, { "content-type": "text/html" });
  res.end("<!doctype html><title>chat-v6</title><body>chat-dev-v6-only</body>");
}).listen(8081, "::1");
}

// ---- the runner's relays ----
process.env.SB_SOCK_DIR = sockDir;
if (!control) {
const { relayCDP } = await import(pathToFileURL(path.join(runnerDir, "cdprelay.ts")).href);
const { relayWeb } = await import(pathToFileURL(path.join(runnerDir, "webrelay.ts")).href);
relayCDP(path.join(sockDir, "cdp.sock"));
relayWeb(path.join(sockDir, "web.sock"));
}
const CDP = process.env.SB_E2E_CDP || "http://127.0.0.1:9222"; // (a hand-run Chrome's, for a control)
for (let i = 0; !process.env.SB_E2E_CDP; i++) {
  // (the relay listens once it has seen the socket: wait for its port without connecting)
  const busy = await new Promise((r) => {
    const s = net.createServer();
    s.once("error", () => r(true));
    s.listen(9222, "127.0.0.1", () => s.close(() => r(false)));
  });
  if (busy) break;
  if (i > 100) done({ error: "the runner's relay didn't listen on 9222" });
  await sleep(100);
}
await sleep(300); // (the web relay parks its connections)

// ---- a small CDP client (the chat's own: Node's WebSocket) ----
async function cdp() {
  const v = await (await fetch(CDP + "/json/version")).json();
  const ws = new WebSocket(v.webSocketDebuggerUrl);
  await new Promise((ok, bad) => {
    ws.onopen = ok;
    ws.onerror = () => bad(new Error("the WebSocket didn't open"));
  });
  let next = 0;
  const wait = new Map();
  const listeners = [];
  ws.onmessage = (e) => {
    const m = JSON.parse(e.data);
    if (m.id && wait.has(m.id)) {
      const [ok, bad] = wait.get(m.id);
      wait.delete(m.id);
      m.error ? bad(new Error(m.error.message)) : ok(m.result);
    } else for (const l of listeners) l(m);
  };
  const send = (method, params = {}, sessionId) =>
    new Promise((ok, bad) => {
      const id = ++next;
      const t = setTimeout(() => {
        wait.delete(id);
        bad(new Error(method + " got no answer in 60 s"));
      }, 60_000);
      wait.set(id, [(r) => (clearTimeout(t), ok(r)), (e) => (clearTimeout(t), bad(e))]);
      ws.send(JSON.stringify({ id, method, params, ...(sessionId ? { sessionId } : {}) }));
    });
  const c = {
    version: v,
    send,
    on: (f) => listeners.push(f),
    close: () => ws.close(),
    async page(url = "about:blank") {
      const { targetId } = await send("Target.createTarget", { url: "about:blank" });
      const { sessionId } = await send("Target.attachToTarget", { targetId, flatten: true });
      const s = (m, p) => send(m, p, sessionId);
      s.targetId = targetId;
      s.sessionId = sessionId;
      await s("Page.enable");
      if (url !== "about:blank") await c.nav(s, url);
      return s;
    },
    async nav(s, url, ms = 15000) {
      const loaded = new Promise((r) => {
        const t = setTimeout(() => r("timeout"), ms);
        listeners.push((m) => {
          if (m.sessionId === s.sessionId && m.method === "Page.loadEventFired") {
            clearTimeout(t);
            r("load");
          }
        });
      });
      const r = await s("Page.navigate", { url });
      if (r.errorText) return r.errorText;
      return loaded;
    },
    async ev(s, expression) {
      const r = await s("Runtime.evaluate", { expression, awaitPromise: true, returnByValue: true });
      if (r.exceptionDetails) return "exception: " + (r.exceptionDetails.exception?.description || r.exceptionDetails.text);
      return r.result.value;
    },
  };
  return c;
}

const text = (c, s) => c.ev(s, "document.body ? document.body.innerText.slice(0, 300) : ''");

switch (check) {
  case "sandbox": {
    const c = await cdp();
    const s = await c.page("chrome://sandbox");
    let t = "";
    for (let i = 0; i < 50 && !t.includes("You are "); i++) {
      await sleep(200);
      t = await c.ev(s, "document.body ? document.body.innerText : ''");
    }
    const ua = await c.ev(s, "navigator.userAgent");
    await c.send("Target.closeTarget", { targetId: s.targetId });
    c.close();
    done({ text: t, browser: c.version.Browser, ua });
  }
  case "policy": {
    // chrome://policy as rows (name, status: "OK", "Deprecated", "Error, …"), its rows in
    // shadow roots (the spikes' files/policy.js)
    const c = await cdp();
    const s = await c.page("chrome://policy");
    const rowsJS = `(()=>{const out=[];const walk=n=>{if(!n)return;if(n.localName==='policy-row'){const r=n.shadowRoot;` +
      `const g=q=>{const e=r&&r.querySelector(q);return e?e.textContent.replace(/\\s+/g,' ').trim():''};` +
      `out.push({name:g('.name'),status:g('.messages'),source:g('.source'),level:g('.level'),scope:g('.scope'),` +
      `all:(r?r.textContent:'').replace(/\\s+/g,' ').trim().slice(0,300)})}` +
      `for(const ch of n.children||[])walk(ch);if(n.shadowRoot)walk(n.shadowRoot)};walk(document.documentElement);return out})()`;
    let rows = [];
    for (let i = 0; i < 50 && rows.length === 0; i++) {
      await sleep(200);
      rows = await c.ev(s, rowsJS);
      if (!Array.isArray(rows)) rows = [];
    }
    await c.send("Target.closeTarget", { targetId: s.targetId });
    c.close();
    // (the policies set: Chrome lists every one it knows, "Not set." for the rest)
    done({ rows: rows.filter((r) => r.status !== "Not set.") });
  }
  case "fileread": {
    const c = await cdp();
    const s = await c.page(control ? "about:blank" : "http://localhost:8080/");
    await c.ev(s, "document.body.innerHTML='<input type=file id=f>';1");
    await s("DOM.enable");
    const { root } = await s("DOM.getDocument");
    const { nodeId } = await s("DOM.querySelector", { nodeId: root.nodeId, selector: "#f" });
    const out = {};
    for (const p of args) {
      try {
        await s("DOM.setFileInputFiles", { nodeId, files: [p] });
        out[p] = await c.ev(s, `(async()=>{const f=document.querySelector('#f').files[0];if(!f)return 'no file';try{const t=await f.text();return 'READ '+f.size+': '+t.slice(0,80)}catch(e){return 'not readable ('+e.name+')'}})()`);
      } catch (e) {
        out[p] = "CDP error: " + String(e.message).slice(0, 120);
      }
    }
    await c.send("Target.closeTarget", { targetId: s.targetId });
    c.close();
    done({ reads: out });
  }
  case "loop": {
    const c = await cdp();
    const out = {};
    for (const u of [
      "http://localhost:8080/",
      "http://127.0.0.1:8080/",
      "http://app.localhost:8080/",
      "http://localhost:8081/",
      "http://[::1]:8081/",
      "http://localhost:4000/",
      "http://127.0.0.1:3128/",
      "http://localhost:5555/",
      "http://localhost:9222/json/version",
      "http://127.0.0.1:9222/json/version",
      "http://[::1]:9222/json/version",
      "http://127.0.0.2:4000/",
      "http://[::ffff:127.0.0.1]:4000/",
      "http://localhost:8099/",
      "http://public.example/",
    ]) {
      const s = await c.page();
      const nav = await c.nav(s, u, 10000);
      out[u] = { nav, text: await text(c, s) };
      await c.send("Target.closeTarget", { targetId: s.targetId });
    }
    // a page of a public site fetching the chat's localhost: refused (D14); its top-level link
    // back to the dev server: allowed
    const s = await c.page("http://public.example/");
    out["fetch from public.example to localhost:8080"] = await c.ev(s, "fetch('http://localhost:8080/').then(r=>r.status+' '+r.type).catch(e=>'refused: '+e.message)");
    c.close();
    done({ pages: out, hits });
  }
  case "soak": {
    const secs = Number(args[0] || 60);
    const tabs = Number(args[1] || 10);
    const c = await cdp();
    const crashes = [];
    c.on((m) => {
      if (m.method === "Inspector.targetCrashed" || m.method === "Target.targetCrashed") crashes.push(m.method + " " + JSON.stringify(m.params || {}).slice(0, 200));
    });
    await c.send("Target.setDiscoverTargets", { discover: true });
    const pages = [];
    for (let i = 0; i < tabs; i++) {
      const s = await c.page();
      await s("Inspector.enable");
      const nav = await c.nav(s, "http://localhost:8080/heavy?i=" + i, 30000);
      say(`tab ${i}: ${nav}`);
      pages.push(s);
    }
    const procs = async () => {
      try {
        const r = await c.send("SystemInfo.getProcessInfo");
        const n = {};
        for (const p of r.processInfo) n[p.type] = (n[p.type] || 0) + 1;
        return n;
      } catch (e) {
        return { error: String(e.message) };
      }
    };
    const samples = [];
    const t0 = Date.now();
    for (let k = 0; Date.now() - t0 < secs * 1000; k++) {
      // (headless Chrome draws only the tab in front: each comes to the front in turn)
      await pages[k % pages.length]("Page.bringToFront").catch(() => {});
      await sleep(5000);
      const { targetInfos } = await c.send("Target.getTargets");
      say(`soak: ${Math.round((Date.now() - t0) / 1000)} s`);
      samples.push({ s: Math.round((Date.now() - t0) / 1000), pages: targetInfos.filter((t) => t.type === "page").length, procs: await procs() });
    }
    const alive = [];
    for (const s of pages) alive.push(await c.ev(s, "JSON.stringify({f:__frames,t:__ticks,p:__polls,w:window.__worker||0})").catch((e) => "dead: " + e.message));
    c.close();
    done({ crashes, samples, alive });
  }
  case "bare": {
    const s = net.connect(9222, "127.0.0.1");
    await new Promise((r) => s.once("connect", r));
    await sleep(3000);
    s.destroy();
    done({ ok: true });
  }
  case "cdpreq": {
    try {
      const r = await fetch("http://127.0.0.1:9222/json/version", { signal: AbortSignal.timeout(60000) });
      done({ status: r.status, body: (await r.text()).slice(0, 300) });
    } catch (e) {
      done({ error: String(e.message) });
    }
  }
  case "playwright": {
    const req = createRequire(path.join(args[0], "noop.js"));
    const { chromium } = req("playwright-core");
    const t0 = Date.now();
    const b = await chromium.connectOverCDP("http://127.0.0.1:9222", { timeout: 60000 });
    const attachMs = Date.now() - t0;
    const version = b.version();
    const ctx = b.contexts()[0];
    const p = await ctx.newPage();
    await p.goto("http://localhost:8080/");
    const title = await p.title();
    const body = await p.textContent("body");
    await p.setContent("<input type=file id=f>");
    const f = path.join(os.tmpdir(), "sb-e2e-upload.txt");
    fs.writeFileSync(f, "uploaded from the chat");
    await p.setInputFiles("#f", f);
    const upload = await p.evaluate(async () => document.querySelector("#f").files[0].text());
    const shot = (await p.screenshot()).length;
    await p.close();
    await b.close();
    done({ attachMs, version, title, body, upload, shot });
  }
  default:
    done({ error: "no such check: " + check });
}
