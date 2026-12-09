// switchboard_graphic: still graphics (store screenshots, feature graphics, social cards,
// infographics, diagrams) drawn from a short source the agent writes (engine.js has its format),
// in the container's Chromium. The design is Switchboard's: layouts, themes, device frames, notes
// and the plan blocks (blocks.js); the agent writes the words and picks the pieces. Each page
// becomes a PNG; the agent gets a sheet of them and what doesn't fit, then attaches the PNGs.

import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

export type Result = { text: string; isError: boolean; image?: string };
type Args = { name?: unknown; file?: unknown; content?: unknown };

const WORK = () => process.env.SB_WORK_DIR || "/work";
const HERE = path.dirname(fileURLToPath(import.meta.url));
const PAGE_WAIT = 30_000; // a page's drawing, fonts and pictures included
const MAX_PAGES = 12;
const SPARE = 240; // px more window than the graphic (drawPage)
const SHEET_CELL = 1280; // px: the widest a page is shown in the sheet
const MAX_SOURCE = 256 << 10;
const MAX_PICTURE = 15 << 20; // one picture; all of them: MAX_PICTURES
const MAX_PICTURES = 60 << 20;
const PICTURE = /\.(png|jpe?g|webp|gif|svg)$/i;
const MIME: Record<string, string> = { ".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".webp": "image/webp", ".gif": "image/gif", ".svg": "image/svg+xml" };

const err = (text: string): Result => ({ text: `Error: ${text}`, isError: true });

export async function graphic(a: Args): Promise<Result> {
  try {
    return await render(a);
  } catch (e: any) {
    return err(String(e?.message ?? e));
  }
}

// ---------------------------------------------------------------- paths (as motion/tool.ts)

// Where f really is, links followed: for a file that isn't there yet, by the nearest folder above it that is.
function realOf(f: string): string {
  const rest: string[] = [];
  for (let at = path.resolve(f); ; at = path.dirname(at)) {
    try {
      return path.join(fs.realpathSync(at), ...rest);
    } catch {
      if (path.dirname(at) === at) return path.resolve(f);
      rest.unshift(path.basename(at));
    }
  }
}
const under = (f: string, root: string) => f === root || f.startsWith(root + path.sep);
function inWork(p: string, base = WORK()): string {
  const w = WORK();
  const abs = path.isAbsolute(p) ? (p === "/work" || p.startsWith("/work/") ? path.join(w, p.slice(5)) : p) : path.resolve(base, p);
  const resolved = path.resolve(abs);
  if (!under(resolved, w) || !under(realOf(resolved), realOf(w))) throw new Error(`${p} isn't in your workspace (under /work)`);
  return resolved;
}
const shown = (f: string) => {
  const w = WORK();
  return f.startsWith(w + "/") ? "/work/" + f.slice(w.length + 1) : f;
};

// ---------------------------------------------------------------- the page

/** The source's pictures (image: and logo: lines, as engine.js reads them: not inside a fenced
 *  block, where "image: Thumbnails" is a diagram's thing) as data URIs, keyed as the source writes them. */
function pictures(src: string, base: string): { assets: Record<string, string>; problems: string[] } {
  const assets: Record<string, string> = Object.create(null), problems: string[] = [];
  const tried = new Set<string>();
  let total = 0, fence = "";
  for (const l of src.split(/\r\n?|\n/)) {
    if (fence) {
      if (l.trim().startsWith(fence)) fence = "";
      continue;
    }
    const f = /^\s*(```+|~~~+)/.exec(l);
    if (f) {
      fence = f[1];
      continue;
    }
    const m = /^\s*(?:image|logo)\s*:\s*(.+?)\s*$/i.exec(l);
    if (!m) continue;
    const as = m[1];
    if (tried.has(as)) continue;
    tried.add(as);
    try {
      const f = inWork(as, base);
      if (!PICTURE.test(f)) throw new Error(`${as}: a picture is a PNG, JPEG, WebP, GIF or SVG`);
      const st = fs.statSync(f);
      if (!st.isFile()) throw new Error(`${as} isn't a file`);
      if (st.size > MAX_PICTURE) throw new Error(`${as} is ${(st.size / 1048576).toFixed(1)} MB: at most ${MAX_PICTURE >> 20} MB a picture`);
      total += st.size;
      if (total > MAX_PICTURES) throw new Error(`the pictures add up to over ${MAX_PICTURES >> 20} MB`);
      assets[as] = `data:${MIME[path.extname(f).toLowerCase()]};base64,${fs.readFileSync(f).toString("base64")}`;
    } catch (e: any) {
      problems.push(e?.code === "ENOENT" ? `${as}: no such file` : String(e?.message ?? e));
    }
  }
  return { assets, problems };
}

function pageHTML(src: string, assets: Record<string, string>): string {
  const read = (f: string) => fs.readFileSync(path.join(HERE, f), "utf8");
  const json = (x: unknown) => JSON.stringify(x).replace(/</g, "\\u003c"); // (nothing in it ends the script)
  return `<!doctype html><html><head><meta charset="utf-8"><link rel="icon" href="data:,"><style>${read("blocks.css")}\n${read("engine.css")}</style></head>
<body><div id="gx"></div><script type="application/json" id="sb-src">${json(src)}</script>
<script>window.SB_ASSETS = ${json(assets)};
${read("icons.js")}
${read("blocks.js")}
${read("engine.js")}</script></body></html>`;
}

async function timed<T>(page: any, work: Promise<T>, what: string): Promise<T> {
  let timer: NodeJS.Timeout | undefined;
  const late = new Promise<never>((_, reject) => {
    timer = setTimeout(() => {
      page.kill?.();
      reject(new Error(`${what}: the page didn't answer in ${PAGE_WAIT / 1000} s`));
    }, PAGE_WAIT);
  });
  try {
    return await Promise.race([work, late]);
  } finally {
    clearTimeout(timer);
  }
}

type Report = { w: number; h: number; layout?: string; problems: string[] };

/** Draws page n (from 1) of the page at file into out; its report. */
async function drawPage(file: string, n: number, size: [number, number], out: string): Promise<Report> {
  const { open } = await import("../browser.ts");
  // (a window taller than the graphic, captured to its size: a headless window can be shorter
  // than asked, and a capture past it repeats the page)
  const page = await open(pathToFileURL(file).href + "#p=" + n, { width: size[0], height: size[1] + SPARE, headless: true });
  try {
    const report: Report = await timed(
      page,
      page.eval(`new Promise((r) => { const t = () => window.SB_REPORT ? r(window.SB_REPORT) : setTimeout(t, 50); t(); })`),
      `drawing page ${n} (a picture too large to draw? keep one under 8000 px a side)`,
    );
    await timed(page, page.screenshot(out, { clip: { x: 0, y: 0, width: report.w, height: report.h } }), `drawing page ${n}`);
    return report;
  } finally {
    await page.close().catch(() => {});
  }
}

/** A sheet of the pages, labelled, small enough to look at; its path. */
async function sheet(files: { file: string; w: number; h: number; label: string }[], out: string, tmp: string): Promise<string> {
  const tall = files.every((f) => f.h > f.w);
  const row = tall ? 640 : 360;
  // (a strip, 4096×64, is as wide as a cell gets, not a sheet 23,000 px across)
  const cells = files.map((f) => {
    const tw = Math.min(SHEET_CELL, Math.round((row * f.w) / f.h));
    return { ...f, tw, th: Math.max(1, Math.round((tw * f.h) / f.w)) };
  });
  const cols = Math.max(1, Math.min(files.length, tall ? 4 : 2));
  const esc = (x: string) => x.replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/"/g, "&quot;");
  const rows: (typeof cells)[] = [];
  for (let i = 0; i < cells.length; i += cols) rows.push(cells.slice(i, i + cols));
  const pw = Math.max(...rows.map((r) => r.reduce((s, c) => s + c.tw + 16, 16)));
  const ph = rows.length * (row + 44) + 16;
  const html = `<!doctype html><html><head><link rel="icon" href="data:,"></head><body style="margin:0;overflow:hidden;background:#16161c;font:600 15px Inter,sans-serif;color:#ddd;width:${pw}px;height:${ph}px">
${rows.map((r) => `<div style="display:flex;gap:16px;padding:16px 16px 0">${r.map((c) => `<div><div style="height:${row}px;display:flex;align-items:center"><img src="${esc(pathToFileURL(c.file).href)}" style="width:${c.tw}px;height:${c.th}px;display:block;border-radius:6px"></div><div style="padding-top:6px">${esc(c.label)}</div></div>`).join("")}</div>`).join("")}
</body></html>`;
  const f = path.join(tmp, "sheet.html");
  fs.writeFileSync(f, html);
  const { open } = await import("../browser.ts");
  const page = await open(pathToFileURL(f).href, { width: pw, height: ph + SPARE, headless: true });
  try {
    await timed(page, page.eval(`Promise.all([...document.images].map((i) => i.decode().catch(() => {})))`), "the sheet");
    await timed(page, page.screenshot(out, { clip: { x: 0, y: 0, width: pw, height: ph } }), "the sheet");
    return out;
  } finally {
    await page.close().catch(() => {});
  }
}

async function render(a: Args): Promise<Result> {
  const name = String(a.name ?? "").trim();
  if (!/^[\w.-]{1,60}$/.test(name) || name.startsWith(".")) return err("give the graphic a name (letters, digits, - and _): its folder is /work/.scratch/graphics/<name>/");
  if (name.toLowerCase() === "sheet") return err('name it for what it shows: "sheet" is the sheet of its pages (sheet.png)');
  const dir = inWork(path.join(WORK(), ".scratch", "graphics", name)); // (a folder linked out of the workspace is refused)
  let src = "", base = dir;
  if (typeof a.content === "string" && a.content.trim()) {
    src = a.content;
    if (src.length > MAX_SOURCE) return err(`the source is over ${MAX_SOURCE >> 10} KB: a graphic's source is short`);
    fs.mkdirSync(dir, { recursive: true });
    fs.writeFileSync(path.join(dir, "graphic.txt"), src); // (to change later with file: and an edit)
  } else if (typeof a.file === "string" && a.file.trim()) {
    const f = inWork(a.file.trim());
    const st = fs.statSync(f);
    if (!st.isFile()) return err(`${a.file} isn't a file`);
    if (st.size > MAX_SOURCE) return err(`${a.file} is over ${MAX_SOURCE >> 10} KB: a graphic's source is short`);
    src = fs.readFileSync(f, "utf8");
    base = path.dirname(f);
  } else return err("give content (the graphic's source) or file (where it is); load the skill graphics first for the format");

  const { assets, problems: missing } = pictures(src, base);
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "sb-graphic-"));
  try {
    const file = path.join(tmp, "page.html");
    fs.writeFileSync(file, pageHTML(src, assets));
    // how many pages, and each one's size (engine.js knows: it draws them)
    const { open } = await import("../browser.ts");
    const probe = await open(pathToFileURL(file).href + "#p=1", { width: 800, height: 600, headless: true });
    let sizes: [number, number][] = [];
    try {
      sizes = await timed(probe, probe.eval(`new Promise((r) => { const t = () => window.SB_SIZES ? r(window.SB_SIZES) : setTimeout(t, 30); t(); })`), "reading the source");
    } finally {
      await probe.close().catch(() => {});
    }
    if (!sizes.length) return err('nothing to draw: give a "# Title", a paragraph, an image: line or a fenced block (load the skill graphics for the format)');
    if (sizes.length > MAX_PAGES) return err(`${sizes.length} pages: at most ${MAX_PAGES} in one graphic (split it)`);
    fs.mkdirSync(dir, { recursive: true });
    // (no page left from the run before: <name>.png of one page, <name>-N.png of several; nothing else in the folder is touched)
    const mine = (f: string) => f === "sheet.png" || f === `${name}.png` || (f.startsWith(`${name}-`) && /^\d+\.png$/.test(f.slice(name.length + 1)));
    for (const f of fs.readdirSync(dir)) if (mine(f)) fs.rmSync(path.join(dir, f), { force: true });
    const shots: { file: string; w: number; h: number; label: string }[] = [];
    const clean: boolean[] = [];
    const lines: string[] = [];
    for (let i = 0; i < sizes.length; i++) {
      const out = path.join(dir, sizes.length === 1 ? `${name}.png` : `${name}-${i + 1}.png`);
      const r = await drawPage(file, i + 1, sizes[i], out);
      clean.push(!r.problems.length && !missing.length);
      shots.push({ file: out, w: r.w, h: r.h, label: `${i + 1} · ${r.w}×${r.h}${r.layout ? " · " + r.layout : ""}` });
      lines.push(`${shown(out)} (${r.w}×${r.h}${r.layout ? ", " + r.layout : ""}): ${r.problems.length ? r.problems.map((p) => "\n  - " + p).join("") : "no problems found"}`);
    }
    const look = await sheet(shots, path.join(dir, "sheet.png"), tmp);
    // (the agent sees the pages in the sheet: attach sends a page with no problems at once; one
    // with problems is looked at again first)
    const { markSeen } = await import("../record.ts");
    shots.forEach((s, i) => { if (clean[i]) markSeen(s.file); });
    const problems = lines.filter((l) => /\n {2}- /.test(l)).length + missing.length;
    return {
      text: [
        `Drew ${shots.length} page${shots.length === 1 ? "" : "s"} (the sheet below shows them small):`,
        ...lines,
        ...missing.map((m) => `Picture: ${m}`),
        problems
          ? "Fix the problems, then render again (file: " + shown(typeof a.file === "string" && a.file.trim() ? inWork(a.file.trim()) : path.join(dir, "graphic.txt")) + ")."
          : "Look at the sheet as the user will: is every word readable, is anything empty, crowded or off? Change the source and render again until it's right, then attach the PNGs (switchboard_attach).",
      ].join("\n"),
      isError: false,
      image: look,
    };
  } finally {
    fs.rmSync(tmp, { recursive: true, force: true });
  }
}
