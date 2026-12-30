// design_kit: the app's real design, for a design canvas (answered in the container, like
// wait_for). A canvas drawn from memory looks like a mockup: a CSS-bar logo, grey squares for
// icons, a guessed font. Without html it surveys a repository: framework, styling, tokens,
// fonts, logos, icon set, components to copy. With html (a canvas source the agent wrote) it
// builds the design into it: the repository's own CSS compiled for the classes the artboards
// use (Tailwind v4 or v3, else the app's stylesheets), its fonts as data: URLs, and every
// <i data-icon="name"> and <img data-asset="path"> replaced by the real icon or file.
import fs from "node:fs";
import path from "node:path";
import { pathToFileURL } from "node:url";
import { createRequire } from "node:module";

const WORK = process.env.SB_WORK_DIR || "/work"; // (tests point it elsewhere)
const SKIP = new Set(["node_modules", ".git", ".next", "dist", "build", "out", "vendor", "storage", ".astro", ".svelte-kit", "coverage", ".turbo", ".cache", "target"]);
const MAX_ASSET = 400 << 10; // (one image)
const MAX_IMAGES = 600 << 10; // (all of them, as files)
const MAX_FONTS = 600 << 10; // (as files: a third more as data: URLs)
const MAX_BUILT = 1800 << 10; // (a canvas may be 2 MB: room for the page around it)

type Result = { text: string; isError: boolean };

function walk(dir: string, depth: number, out: string[], max = 4000) {
  if (depth < 0 || out.length >= max) return;
  let ents: fs.Dirent[] = [];
  try {
    ents = fs.readdirSync(dir, { withFileTypes: true });
  } catch {
    return;
  }
  for (const e of ents) {
    if (out.length >= max) return;
    const p = path.join(dir, e.name);
    if (e.isDirectory()) {
      if (!SKIP.has(e.name) && !e.name.startsWith(".")) walk(p, depth - 1, out, max);
    } else out.push(p);
  }
}

// the repository's files, walked once per call (a monorepo has many: the cap is high)
const fileCache = new Map<string, string[]>();
function repoFiles(root: string): string[] {
  let f = fileCache.get(root);
  if (!f) {
    f = [];
    walk(root, 6, f, 20000);
    fileCache.set(root, f);
  }
  return f;
}

// inside: file is dir or under it once symlinks are resolved (a link can't lead out)
function inside(file: string, dir: string): boolean {
  try {
    const real = fs.realpathSync(file), base = fs.realpathSync(dir);
    return real === base || real.startsWith(base + path.sep);
  } catch {
    return false;
  }
}

// workRoots: the workspace and the repositories linked into it (a folder of /work may be a link
// to a repository: one with .git or a package.json, never just any folder such as /etc)
function workRoots(): string[] {
  return [WORK, ...linkedRepos(WORK)];
}

export function linkedRepos(work: string): string[] {
  const out: string[] = [];
  try {
    for (const d of fs.readdirSync(work, { withFileTypes: true })) {
      const p = path.join(work, d.name);
      if (!d.isSymbolicLink() || d.name.startsWith(".")) continue;
      try {
        if (fs.statSync(p).isDirectory() && ["/.git", "/package.json"].some((f) => fs.existsSync(p + f))) out.push(p);
      } catch {}
    }
  } catch {}
  return out;
}

// a regular file under one of dirs (symlinks resolved), not over max bytes
function safeFile(file: string, dirs: string[], max = Infinity): boolean {
  try {
    const st = fs.statSync(file);
    return st.isFile() && st.size <= max && dirs.some((d) => inside(file, d));
  } catch {
    return false;
  }
}

function readJSON(p: string): any {
  try {
    return JSON.parse(fs.readFileSync(p, "utf8"));
  } catch {
    return null;
  }
}

function repoDir(repo: unknown): string | Result {
  const dirs = fs
    .readdirSync(WORK, { withFileTypes: true })
    .filter((d) => !d.name.startsWith(".") && (d.isDirectory() || (d.isSymbolicLink() && fs.statSync(path.join(WORK, d.name), { throwIfNoEntry: false })?.isDirectory())))
    .map((d) => d.name);
  const r = String(repo ?? "").trim();
  if (!r) {
    if (dirs.length === 1) return path.join(WORK, dirs[0]);
    return { text: `Name the repository: repo is one of ${dirs.join(", ")} (a folder of ${WORK}).`, isError: true };
  }
  const p = path.join(WORK, r.replace(/^\/work(\/|$)/, "").replace(/^\/+/, "") || "."); // (/work/x and x alike)
  if (!path.resolve(p).startsWith(WORK + "/")) return { text: `repo is a folder of ${WORK}: ${dirs.join(", ")}.`, isError: true };
  if (!fs.existsSync(p)) return { text: `No ${p}. Repositories here: ${dirs.join(", ")}.`, isError: true };
  return p;
}

// the package.json that owns the styles (a monorepo's app, else the root)
function pkgDirs(root: string): string[] {
  return repoFiles(root)
    .filter((f) => path.basename(f) === "package.json" && path.relative(root, f).split(path.sep).length <= 4).map((f) => path.dirname(f)).sort((a, b) => a.length - b.length);
}

function deps(dir: string): Record<string, string> {
  const p = readJSON(path.join(dir, "package.json")) ?? {};
  return { ...(p.dependencies ?? {}), ...(p.devDependencies ?? {}) };
}

function cssFiles(root: string): string[] {
  const files = repoFiles(root);
  return files.filter((f) => /\.(css|scss|pcss|postcss)$/.test(f));
}

// Where an app keeps its stylesheets, decided per sheet: root-level ones, its source and asset
// folders, public/, static/ (at any depth: Django's app/static/app/), wwwroot/, web/,
// priv/static/, templates/ and themes/ (at the repository's top or a package's, a monorepo's
// apps/web/src/). Never a server's own pages (internal/, pkg/, cmd/), the docs', tests' or
// examples': this Qt app's only sheets are the server's canvas and plan pages, and taking them
// for its look drew it with a canvas toolbar's CSS.
const APP_CSS_DIR = /^(?:[^/]+$|(?:src|app|styles?|resources|assets|css|public|wwwroot|web|priv\/static|templates|themes)\/)|(?:^|\/)static\//;
const NOT_APP_CSS = /(?:^|\/)(?:internal|pkg|cmd|docs?|tests?|__tests__|testdata|fixtures?|examples?|e2e)\//;

function appSheet(root: string, f: string): boolean {
  const rel = path.relative(root, f);
  if (NOT_APP_CSS.test(rel)) return false;
  if (APP_CSS_DIR.test(rel)) return true;
  // (relative to the package it's in: a monorepo's app)
  for (let d = path.dirname(f); d.startsWith(root + path.sep); d = path.dirname(d))
    if (fs.existsSync(path.join(d, "package.json"))) return APP_CSS_DIR.test(path.relative(d, f));
  return false;
}

// the app's own stylesheets that go in as they are (plain CSS: Sass and PostCSS need their build)
function appCSS(root: string): string[] {
  return cssFiles(root).filter((f) => /\.css$/.test(f) && appSheet(root, f));
}

// the sheets the build puts in, and their CSS: the entry sheets first, those another imports
// where it imports them; none that needs a build (@apply) and no more than 600 KB. The survey
// and the tokens read the same.
function appSheets(root: string): { file: string; css: string }[] {
  const sheets = appCSS(root);
  const out: { file: string; css: string }[] = [];
  let total = 0;
  const seen = new Set<string>();
  const read = (f: string) => {
    try {
      return fs.readFileSync(f, "utf8");
    } catch {
      return "";
    }
  };
  const imported = new Set(sheets.flatMap((f) => [...read(f).matchAll(/@import\s+(?:url\(\s*)?["']?(\.{1,2}\/[^"')\s;]+)/g)].map((m) => path.resolve(path.dirname(f), m[1]))));
  for (const f of [...sheets.filter((f) => !imported.has(path.resolve(f))), ...sheets.filter((f) => imported.has(path.resolve(f)))]) {
    if (seen.has(path.resolve(f))) continue;
    const mine = new Set(seen); // (what this sheet brings in counts as in only if it goes in)
    let s = "";
    try {
      s = withImports(f, root, 0, mine);
    } catch {
      continue;
    }
    if (/@apply\b/.test(s) || total + s.length > 600 << 10) continue;
    for (const x of mine) seen.add(x);
    out.push({ file: f, css: s });
    total += s.length;
  }
  return out;
}

// a native app (Qt, Android, iOS/macOS, Flutter), by its own files: styled in code, not CSS
function nativeApp(root: string): string {
  const kinds: [RegExp, string][] = [
    [/\.qml$/, "Qt (QML)"],
    [/(^|\/)AndroidManifest\.xml$/, "Android"],
    [/\.xcodeproj\//, "iOS/macOS (Xcode)"],
    [/(^|\/)pubspec\.yaml$/, "Flutter"],
  ];
  const rels = repoFiles(root).map((f) => path.relative(root, f));
  return kinds.filter(([re]) => rels.some((r) => re.test(r))).map(([, k]) => k).join(", ");
}

// what to say when there are no app stylesheets (the survey and the build)
function noAppCSS(root: string): string {
  const native = nativeApp(root);
  return native
    ? `no app stylesheets: this is a ${native} app, styled in its code, not CSS. Write the design's CSS yourself in <style id="design">: the app's real colours, fonts, sizes and radii from its theme code (copy the values), then its components`
    : `no app stylesheets found. Write the design's CSS yourself in <style id="design">: the app's real colours, fonts, sizes and radii (copy the values from its code), then its components`;
}

// The canvas source's <style id="design"> tags (any number: one per folder file), their open tag
// read with its quoted values whole; id=design unquoted too, never data-id="design".
const DESIGN_RE = () => /<style\b((?:"[^"]*"|'[^']*'|[^>"'])*?(?<![\w-])id\s*=\s*(?:"design"|'design'|design(?=[\s/>]))(?:"[^"]*"|'[^']*'|[^>"'])*)>([\s\S]*?)<\/style\s*>/gi;
// what a saved canvas's design is read back as when it's big (compactCanvas in canvaspage.go)
const KEPT_NOTE_RE = /\/\*\s*The design's CSS \(\d+ KB\) is kept as it is:[\s\S]*?\*\//g;
const OWN_MARK = "/* the canvas's own */";

// mostlyIn: more than half of css's lines are lines of whole
function mostlyIn(css: string, whole: string): boolean {
  const have = new Set(whole.split("\n").map((l) => l.trim()));
  const lines = css.split("\n").map((l) => l.trim()).filter((l) => l.length > 3); // (not a lone brace)
  return lines.filter((l) => have.has(l)).length * 2 > lines.length;
}

// designTags: the source's design tags outside HTML comments (as the server reads it: a
// commented-out one is none), where they are and what they hold, read from the source itself
function designTags(html: string): { start: number; end: number; attrs: string; body: string }[] {
  const masked = html.replace(/<!--[\s\S]*?(?:-->|$)/g, (c) => " ".repeat(c.length)); // (same length: offsets hold)
  return [...masked.matchAll(DESIGN_RE())].map((m) => {
    const start = m.index!, open = start + "<style".length + m[1].length + 1;
    return { start, end: start + m[0].length, attrs: html.slice(start + "<style".length, open - 1), body: html.slice(open, open + m[2].length) };
  });
}

// withoutDesign: html without its design tags, the first one replaced by slot
function withoutDesign(html: string, slot = ""): string {
  let out = "", at = 0;
  for (const [i, t] of designTags(html).entries()) {
    out += html.slice(at, t.start) + (i === 0 ? slot : "");
    at = t.end;
  }
  return out + html.slice(at);
}

// designCSS: the CSS the source's own design tags hold, each once, in order. A read-back's
// placeholder (<style id="design" data-kept>) holds none: it stands for the saved canvas's
// built CSS, which this build makes again (its body is left out, said in the notes). A small
// read-back holds the whole built CSS: only what follows its "the canvas's own" mark is the
// source's (the rest is the repository's, built again), or each build would stack the last.
function designCSS(html: string, notes: string[]): string[] {
  const out: string[] = [];
  let kept = false, beside = 0;
  for (const t of designTags(html)) {
    if (/(?:^|\s)data-kept(?:[\s=/]|$)/i.test(t.attrs)) {
      kept = true;
      beside += t.body.replace(KEPT_NOTE_RE, "").trim().length;
      continue;
    }
    let body = t.body.replace(KEPT_NOTE_RE, "");
    const i = body.lastIndexOf(OWN_MARK);
    if (i >= 0) body = body.slice(i + OWN_MARK.length);
    body = body.trim();
    if (body && !out.includes(body)) out.push(body);
  }
  if (kept && !notes.some((n) => n.includes("data-kept>")))
    notes.push(
      `the source's <style id="design" data-kept> is the saved canvas's placeholder: left out (the CSS it stands for, your own rules in it too, isn't in the source: this build makes only the repository's again${beside ? `, and the ${beside} characters written in the tag beside it are left out too` : ""}). ` +
        `To keep the saved canvas's CSS, start from the file artifact_read with save: true writes (it holds the CSS), or save the source as it is, without design_kit; or write your rules in a <style id="design"> without data-kept and build again`,
    );
  return out;
}

// the stylesheet Tailwind starts from, if any
function tailwindEntry(root: string): { file: string; v: 3 | 4 } | null {
  for (const f of cssFiles(root)) {
    let s = "";
    try {
      s = fs.readFileSync(f, "utf8");
    } catch {
      continue;
    }
    if (/@import\s+["']tailwindcss["']/.test(s)) return { file: f, v: 4 };
    if (/@tailwind\s+(base|components|utilities)/.test(s)) return { file: f, v: 3 };
  }
  return null;
}

// the design's tokens: Tailwind's entry and the stylesheets it imports first (the app's own),
// else the app's stylesheets the build puts in
function tokens(root: string): { name: string; value: string }[] {
  const out: { name: string; value: string }[] = [];
  const seen = new Set<string>();
  const entry = tailwindEntry(root);
  const texts: string[] = [];
  if (entry) {
    for (const f of [entry.file, ...[...fs.readFileSync(entry.file, "utf8").matchAll(/@import\s+["'](\.{1,2}\/[^"']+)["']/g)].map((m) => path.resolve(path.dirname(entry.file), m[1]))].slice(0, 60)) {
      try {
        texts.push(fs.readFileSync(f, "utf8"));
      } catch {}
    }
  } else texts.push(...appSheets(root).map((s) => s.css));
  for (const s of texts) {
    for (const m of s.matchAll(/(--[\w-]+)\s*:\s*([^;{}]+);/g)) {
      const name = m[1], value = m[2].trim().replace(/\s+/g, " ");
      if (seen.has(name) || /^--tw-/.test(name) || value.length > 120) continue;
      seen.add(name);
      out.push({ name, value });
    }
  }
  return out;
}

function logos(root: string): { file: string; size: number }[] {
  const files = repoFiles(root);
  const pub = /^(public|static|assets|src|app|resources|images|img)\//;
  const all = files.filter((f) => /\.(svg|png|webp|jpe?g)$/i.test(f) && /(logo|brand|wordmark|logotype)/i.test(path.relative(root, f)));
  const preferred = all.filter((f) => pub.test(path.relative(root, f)));
  return (preferred.length ? preferred : all)
    .filter((f) => !/\/logos\//i.test(f) || /\/brand\//i.test(f)) // (a "logos" folder is usually customers')
    .map((f) => ({ file: f, size: fs.statSync(f).size }))
    .filter((x) => x.size <= MAX_ASSET)
    .sort((a, b) => score(b.file) - score(a.file))
    .slice(0, 8);
  function score(f: string) {
    return (/\.svg$/i.test(f) ? 2 : 0) + (/brand/i.test(f) ? 2 : 0) + (/\/logo\.\w+$/i.test(f) ? 3 : 0) + (/dark|white|inverse/i.test(f) ? -1 : 0);
  }
}

// icon packages design_kit puts in by name (data-icon)
const ICON_LIBS: [string, string][] = [
  ["lucide-react", "lucide"], ["lucide-vue-next", "lucide"], ["lucide-svelte", "lucide"], ["lucide", "lucide"], ["lucide-static", "lucide"],
  ["@tabler/icons-react", "tabler"], ["@tabler/icons", "tabler"], ["@mdi/js", "mdi"],
];
// icon packages it can't: their <svg> is copied from the code
const OTHER_ICON_LIBS = ["@heroicons/react", "@phosphor-icons/react", "react-icons", "@iconify/react", "@fortawesome/fontawesome-free", "@fortawesome/react-fontawesome", "@radix-ui/react-icons", "bootstrap-icons", "feather-icons", "@material-symbols/font-400", "material-icons"];

// the app's own icon code: an Icon component, an icons map, an icon font's stylesheet
function iconFiles(root: string): string[] {
  const files = repoFiles(root);
  return files
    .map((f) => path.relative(root, f))
    .filter((f) => /(^|\/)([\w-]*Icons?|icons?|icon-?set|sprite)\.(tsx|jsx|ts|js|vue|svelte|astro|svg|css)$/i.test(f) && !/\.(test|spec|stories)\./.test(f))
    .slice(0, 8);
}

function components(root: string): string[] {
  const files = repoFiles(root);
  return files
    .filter((f) => /\/(components?|ui|atoms|molecules|layouts?)\//i.test(f) && /\.(tsx|jsx|vue|svelte|astro|blade\.php)$/.test(f))
    .map((f) => path.relative(root, f))
    .slice(0, 60);
}

function survey(root: string): Result {
  const lines: string[] = [`Design kit for ${root}:`];
  const pkgs = pkgDirs(root);
  const all: Record<string, string> = {};
  for (const d of pkgs) Object.assign(all, deps(d));
  const fw = ["next", "astro", "nuxt", "@sveltejs/kit", "vue", "react", "@angular/core", "solid-js"].filter((k) => all[k]);
  lines.push(`- Framework: ${fw.join(", ") || (fs.existsSync(path.join(root, "artisan")) ? "Laravel (Blade)" : "not found in package.json")}`);
  const tw = tailwindEntry(root);
  const sheets = tw ? [] : appSheets(root);
  lines.push(
    tw
      ? `- Styling: Tailwind v${tw.v}, from ${path.relative(root, tw.file)}. Copy the real class names from the components: design_kit compiles exactly those.`
      : sheets.length
        ? `- Styling: no Tailwind; the app's stylesheets (${sheets.slice(0, 6).map((f) => path.relative(root, f.file)).join(", ")}${sheets.length > 6 ? ", …" : ""}) go in as they are, before your own CSS in <style id="design">.`
        : `- Styling: ${noAppCSS(root)}. design_kit keeps it and puts in the logo, images and icons.`,
  );
  const nm = pkgs.some((d) => fs.existsSync(path.join(d, "node_modules")));
  // (only when there's something to install for: Tailwind, an icon or font package; a stray
  // tools/package.json with a formatter isn't the app's styling)
  const needs = tw || Object.keys(all).some((k) => k.startsWith("@fontsource") || ICON_LIBS.some(([n]) => n === k) || OTHER_ICON_LIBS.includes(k));
  if (!nm && needs) lines.push(`- node_modules is missing: run the install (npm ci, pnpm i…) in the repository first, or the CSS can't be compiled and the fonts and icons aren't there.`);
  const tk = tokens(root);
  const colors = tk.filter((t) => /^(#[0-9a-f]{3,8}\b|rgb|hsl|oklch|oklab|color\()/i.test(t.value) || /color|bg|brand|primary|accent/i.test(t.name));
  const fonts = tk.filter((t) => /font/i.test(t.name) && !/size|weight|feature/i.test(t.name));
  const radii = tk.filter((t) => /radius|rounded/i.test(t.name));
  if (colors.length) lines.push(`- Colours (${colors.length}): ${colors.slice(0, 40).map((t) => `${t.name}: ${t.value}`).join("; ")}${colors.length > 40 ? "; …" : ""}`);
  if (fonts.length) lines.push(`- Fonts: ${fonts.slice(0, 8).map((t) => `${t.name}: ${t.value}`).join("; ")}`);
  const fontPkgs = Object.keys(all).filter((k) => k.startsWith("@fontsource"));
  if (fontPkgs.length) lines.push(`- Font files: ${fontPkgs.join(", ")} (design_kit embeds them)`);
  if (radii.length) lines.push(`- Radii: ${radii.slice(0, 8).map((t) => `${t.name}: ${t.value}`).join("; ")}`);
  const lg = logos(root);
  lines.push(
    lg.length
      ? `- Logos: ${lg.map((l) => `${path.relative(root, l.file)} (${(l.size / 1024).toFixed(1)} KB)`).join(", ")}. Use one as <img data-asset="${path.relative(root, lg[0].file)}" alt="…" style="height:32px">.`
      : `- Logos: none found by name (look in public/, static/ or assets/; any image works as <img data-asset="path/in/repo" alt="…">).`,
  );
  const icons = ICON_LIBS.filter(([k]) => all[k]).map(([k, s]) => `${k} (${s})`);
  const others = OTHER_ICON_LIBS.filter((k) => all[k]);
  const own = iconFiles(root);
  if (icons.length)
    lines.push(
      `- Icons: ${icons.join(", ")}. Write <i data-icon="chevron-down" class="…"></i> with the name the code imports in kebab-case (ChevronDown is "chevron-down"; @mdi/js mdiAccount is "mdi:account"; tabler: "tabler:bell"): design_kit puts in the real SVG.` +
        (others.length ? ` Icons from ${others.join(", ")} it can't: copy their <svg> into the artboard.` : ""),
    );
  else if (others.length)
    lines.push(
      `- Icons: ${others.join(", ")}, which design_kit can't put in by name: don't write data-icon. Copy each icon's <svg> into the artboard (from the package's files in node_modules, or the markup the app renders).`,
    );
  else
    lines.push(
      `- Icons: no icon package, so data-icon won't work here: the app draws its own${own.length ? ` (${own.join(", ")})` : ""}. Read that and copy the <svg> it renders (or its icon-font markup) into the artboard.`,
    );
  if (own.length && icons.length) lines.push(`- The app's own icon files: ${own.join(", ")}`);
  const comps = components(root);
  if (comps.length) lines.push(`- Components to copy markup from (read them, keep their class names and copy): ${comps.slice(0, 40).join(", ")}${comps.length > 40 ? ", …" : ""}`);
  lines.push(
    "",
    "Next: write the canvas source to a file (e.g. /work/.scratch/canvas.html): <meta name=\"switchboard-canvas\" content=\"1\">, a <title>, then one <section class=\"artboard\" …> per screen with the real markup, copy and classes. " +
      `Then call design_kit with repo and html set to that file: it builds the real CSS, fonts, icons and images into a copy beside it (canvas.built.html). Then artifact_create with kind "html" and file set to the built copy.`,
  );
  return { text: lines.join("\n"), isError: false };
}

// ---- building ------------------------------------------------------------------------

function classTokens(html: string): string[] {
  const set = new Set<string>();
  for (const m of html.matchAll(/\bclass(?:Name)?\s*=\s*("([^"]*)"|'([^']*)')/g)) for (const c of (m[2] ?? m[3] ?? "").split(/\s+/)) if (c) set.add(c);
  return [...set];
}

// Tailwind runs in a child process: it loads the repository's code (its config and plugins),
// which must not hang or crash the runner
const COMPILE_TIMEOUT = Number(process.env.SB_COMPILE_TIMEOUT) || 120_000; // (tests set it lower)
const COMPILE_MAX_OUT = 16 << 20;

async function compileTailwind(root: string, entry: { file: string; v: 3 | 4 }, html: string): Promise<{ css: string; note: string }> {
  const { spawn } = await import("node:child_process");
  const candidates = classTokens(html);
  const job = JSON.stringify({ root, entry, html, candidates });
  const out = await new Promise<{ code: number | null; stdout: string; stderr: string; over?: string }>((resolve) => {
    // its own process group (detached), killed whole: a config's watcher or daemon can't hold the
    // call; the answer is taken on exit, not once every pipe closes (a grandchild may keep one)
    const p = spawn(process.execPath, ["--max-old-space-size=2048", "--experimental-strip-types", "--no-warnings", import.meta.filename, "__compile"], {
      cwd: path.dirname(entry.file),
      stdio: ["pipe", "pipe", "pipe"],
      detached: true,
    });
    const so: Buffer[] = [], se: Buffer[] = [];
    let soN = 0, seN = 0, over = "";
    const killAll = () => {
      try {
        process.kill(-p.pid!, "SIGKILL");
      } catch {
        p.kill("SIGKILL");
      }
    };
    p.stdout.on("data", (b: Buffer) => {
      if ((soN += b.length) > COMPILE_MAX_OUT) {
        over = `its CSS ran over ${COMPILE_MAX_OUT >> 20} MB`;
        killAll();
      } else so.push(b);
    });
    p.stderr.on("data", (b: Buffer) => {
      if ((seN += b.length) <= 64 << 10) se.push(b);
    });
    p.stdin.on("error", () => {}); // (a child that died early: its exit says why)
    let done = false;
    const finish = (code: number | null) => {
      if (done) return;
      done = true;
      clearTimeout(timer);
      clearTimeout(grace);
      killAll(); // (what it left running)
      p.stdout.destroy();
      p.stderr.destroy();
      resolve({ code, stdout: Buffer.concat(so).toString("utf8"), stderr: Buffer.concat(se).toString("utf8"), over });
    };
    const timer = setTimeout(() => {
      over = `it ran over ${COMPILE_TIMEOUT / 1000} s`;
      finish(null);
    }, COMPILE_TIMEOUT);
    // the answer once its pipes close; or, when something it started keeps them open, 2 s after
    // it exits (the end of its output has arrived by then)
    let exitCode: number | null = null, grace: ReturnType<typeof setTimeout> | undefined;
    p.on("exit", (code) => {
      exitCode = code;
      grace = setTimeout(() => finish(code), 2000);
    });
    p.on("close", (code) => finish(code ?? exitCode));
    p.on("error", (e) => {
      se.push(Buffer.from(String(e)));
      finish(-1);
    });
    p.stdin.end(job);
  });
  if (out.over) throw new Error(out.over);
  if (out.code !== 0) throw new Error(out.stderr.trim().split("\n").slice(-6).join("\n") || `exit ${out.code}`);
  if (!out.stdout.trim()) throw new Error("it gave no CSS");
  return { css: out.stdout, note: `Tailwind v${entry.v}: compiled for ${candidates.length} class names` };
}

// the child: compiles and writes the CSS to stdout
async function compileChild() {
  const chunks: Buffer[] = [];
  for await (const c of process.stdin) chunks.push(c as Buffer);
  const { root, entry, html, candidates } = JSON.parse(Buffer.concat(chunks).toString("utf8"));
  const req = createRequire(entry.file);
  const load = async (name: string) => {
    try {
      return await import(pathToFileURL(req.resolve(name)).href);
    } catch {
      throw new Error(`can't load ${name} from the repository: install its dependencies first (npm ci, pnpm i…)`);
    }
  };
  if (entry.v === 4) {
    const mod = await load("@tailwindcss/node");
    const compiler = await mod.compile(fs.readFileSync(entry.file, "utf8"), { base: path.dirname(entry.file), from: entry.file, onDependency() {} });
    process.stdout.write(compiler.build(candidates), () => process.exit(0)); // (a plugin's timer can't keep it)
    return;
  }
  const postcss = (await load("postcss")).default;
  const tw = (await load("tailwindcss")).default;
  let config: any = null;
  // (the app's own, nearest its stylesheet: a monorepo's app has it in its folder)
  const dirs: string[] = [];
  for (let d = path.dirname(entry.file); ; d = path.dirname(d)) {
    dirs.push(d);
    if (d === root || !d.startsWith(root + path.sep)) break;
  }
  const names = ["tailwind.config.js", "tailwind.config.cjs", "tailwind.config.mjs", "tailwind.config.ts", "tailwind.config.mts", "tailwind.config.cts"];
  for (const [d, n] of dirs.flatMap((d) => names.map((n) => [d, n]))) {
    const p = path.join(d, n);
    if (!fs.existsSync(p)) continue;
    try {
      const m = await import(pathToFileURL(p).href);
      config = m.default ?? m;
    } catch (e: any) {
      throw new Error(`can't load ${n} (${e?.message ?? e})`);
    }
    break;
  }
  if (!config) throw new Error("Tailwind v3 without a tailwind.config file: put the design's CSS in <style id=\"design\"> yourself");
  const r = await postcss([tw({ ...config, content: [{ raw: html, extension: "html" }] })]).process(fs.readFileSync(entry.file, "utf8"), { from: entry.file });
  process.stdout.write(r.css, () => process.exit(0));
}

function dataURL(file: string): string {
  const ext = path.extname(file).slice(1).toLowerCase();
  const mime =
    ({ svg: "image/svg+xml", png: "image/png", jpg: "image/jpeg", jpeg: "image/jpeg", webp: "image/webp", gif: "image/gif", avif: "image/avif", woff2: "font/woff2", woff: "font/woff", ttf: "font/ttf", otf: "font/otf" } as Record<string, string>)[ext] ??
    "application/octet-stream";
  return `data:${mime};base64,${fs.readFileSync(file).toString("base64")}`;
}

const GENERIC_FONTS = new Set(["sans-serif", "serif", "monospace", "system-ui", "ui-sans-serif", "ui-serif", "ui-monospace", "cursive", "fantasy", "inherit", "initial", "-apple-system", "blinkmacsystemfont", "segoe ui", "roboto", "helvetica", "helvetica neue", "arial", "apple color emoji", "segoe ui emoji", "segoe ui symbol", "noto color emoji", "inter var", "sfmono-regular", "sf mono", "menlo", "monaco", "consolas", "liberation mono", "courier new", "courier", "dejavu sans mono", "georgia", "times new roman", "times", "cambria"]);

// next/font: the families a layout loads from Google (and the CSS variable it names), and
// local font files
function nextFonts(root: string): { google: { family: string; variable?: string }[]; local: { file: string; family: string; variable?: string }[] } {
  const files = repoFiles(root);
  const google: { family: string; variable?: string }[] = [], local: { file: string; family: string; variable?: string }[] = [];
  for (const f of files.filter((f) => /\.(tsx|jsx|ts|js)$/.test(f))) {
    let s = "";
    try {
      if (fs.statSync(f).size > 200 << 10) continue;
      s = fs.readFileSync(f, "utf8");
    } catch {
      continue;
    }
    if (!/next\/font\//.test(s)) continue;
    const g = s.match(/import\s*\{([^}]*)\}\s*from\s*["']next\/font\/google["']/);
    if (g)
      for (const name of g[1].split(",").map((x) => x.trim().split(/\s+as\s+/)[0]).filter(Boolean)) {
        const call = s.match(new RegExp(`\\b${name}\\s*\\(\\s*\\{([\\s\\S]*?)\\}\\s*\\)`));
        const variable = call?.[1].match(/variable\s*:\s*["']([^"']+)["']/)?.[1];
        google.push({ family: name.replace(/_/g, " "), variable });
      }
    for (const m of s.matchAll(/\b(\w+)\s*\(\s*\{([\s\S]*?)\}\s*\)/g)) {
      if (!/\bsrc\s*:/.test(m[2]) || !/next\/font\/local/.test(s)) continue;
      const variable = m[2].match(/variable\s*:\s*["']([^"']+)["']/)?.[1];
      for (const sm of m[2].matchAll(/["']([^"']+\.(?:woff2?|ttf|otf))["']/g)) local.push({ file: path.resolve(path.dirname(f), sm[1]), family: variable?.replace(/^--(font-)?/, "") ?? m[1], variable });
    }
  }
  return { google, local };
}

// the families the CSS asks for first (in font-family and --font-* values)
function wantedFamilies(css: string): string[] {
  const out: string[] = [];
  for (const m of css.matchAll(/(?:font-family|--font(?:-(?!weight|size|feature|variation|stretch|style|smoothing|optical)[\w-]+)?)\s*:\s*([^;{}]+)/g)) {
    for (const part of m[1].split(",")) {
      // (a var() with a fallback: the fallback's families count)
      const fam = part.trim().replace(/^var\(\s*--[\w-]+\s*\)?/, "").replace(/^[\s"']+|[\s"')]+$/g, "").replace(/\s+variable$/i, "");
      if (!fam || !/^[a-z][\w -]*$/i.test(fam) || /emoji|symbol/i.test(fam) || GENERIC_FONTS.has(fam.toLowerCase())) continue;
      if (!out.includes(fam)) out.push(fam);
      break; // (the first real family of each list)
    }
  }
  return out.slice(0, 6);
}

const GOOGLE_FONTS = process.env.SB_GOOGLE_FONTS || "https://fonts.googleapis.com"; // (tests point it elsewhere)

// a family from Google Fonts (what next/font itself fetches at build time): its latin faces
async function googleFont(family: string, budget: { left: number }): Promise<string | null> {
  const ua = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0 Safari/537.36";
  const q = family.trim().replace(/\s+/g, "+");
  let css = "";
  for (const spec of [`${q}:wght@100..900`, `${q}:wght@400;500;600;700`, q]) {
    try {
      const r = await fetch(`${GOOGLE_FONTS}/css2?family=${spec}&display=swap`, { headers: { "user-agent": ua }, signal: AbortSignal.timeout(10_000) });
      if (r.ok) {
        css = await r.text();
        break;
      }
    } catch {
      return null;
    }
  }
  if (!css) return null;
  const faces: string[] = [];
  for (const m of css.matchAll(/\/\*\s*([\w-]+)\s*\*\/\s*(@font-face\s*\{[^}]*\})/g)) {
    if (m[1] !== "latin") continue;
    const url = m[2].match(/url\(([^)]+)\)/)?.[1];
    if (!url) continue;
    try {
      const r = await fetch(url, { signal: AbortSignal.timeout(15_000) });
      const b = Buffer.from(await r.arrayBuffer());
      if (!r.ok || b.length > budget.left) continue;
      budget.left -= b.length;
      faces.push(m[2].replace(/url\([^)]+\)/, `url(data:font/woff2;base64,${b.toString("base64")})`));
    } catch {
      continue;
    }
  }
  return faces.length ? faces.join("\n") : null;
}

// @font-face rules with their files as data: URLs: the repository's font packages and
// stylesheets, next/font's local files, and what's still missing from Google Fonts. own (the
// source's CSS) counts too: its @font-face rules stay in it, their files put in where the
// repository has them, and the families it asks for are embedded like the repository's.
async function fonts(root: string, css: string, cssBase: string, notes: string[], own = ""): Promise<{ css: string; own: string }> {
  const budget = { left: MAX_FONTS };
  const out: string[] = [];
  const faces: { rule: string; base: string }[] = [];
  for (const d of pkgDirs(root)) {
    for (const k of Object.keys(deps(d)).filter((k) => k.startsWith("@fontsource"))) {
      const dir = path.join(d, "node_modules", k);
      const idx = ["index.css", "latin.css", "400.css"].map((n) => path.join(dir, n)).find((p) => fs.existsSync(p));
      if (idx) for (const m of fs.readFileSync(idx, "utf8").matchAll(/@font-face\s*\{[^}]*\}/g)) faces.push({ rule: m[0], base: path.dirname(idx) });
    }
  }
  for (const m of css.matchAll(/@font-face\s*\{[^}]*\}/g)) faces.push({ rule: m[0], base: cssBase });
  const kept: string[] = [];
  const famOf = (rule: string) => rule.match(/font-family:\s*["']?([^;"']+)/)?.[1].trim();
  const embed = (f: { rule: string; base: string }) => {
    let ok = true;
    const rule = f.rule.replace(/url\(\s*["']?([^"')]+?)["']?\s*\)(\s*format\(\s*["']?([\w-]+)["']?\s*\))?/g, (all, u, fmtAll) => {
      if (/^data:/.test(u)) return all;
      const rel = u.replace(/[?#].*$/, "");
      const cands = [path.resolve(f.base, rel), path.join(root, "public", rel), path.join(root, rel.replace(/^\//, ""))];
      const file = cands.find((c) => safeFile(c, [root]));
      const size = file ? fs.statSync(file).size : 0;
      if (!file || size > budget.left) {
        ok = false;
        return all;
      }
      budget.left -= size;
      return `url(${dataURL(file)})${fmtAll ?? ""}`;
    });
    const fam = famOf(rule);
    if (ok && fam && !kept.includes(fam)) kept.push(fam);
    return { rule, ok };
  };
  for (const f of faces) {
    if (/unicode-range/.test(f.rule) && !/U\+0000-00FF/i.test(f.rule)) continue; // (latin only)
    const r = embed(f);
    if (r.ok) out.push(r.rule);
  }
  own = own.replace(/@font-face\s*\{[^}]*\}/g, (rule) => embed({ rule, base: root }).rule);
  // next/font: local files, and the CSS variable each font sets
  const nf = nextFonts(root);
  const vars: string[] = [];
  for (const l of nf.local) {
    if (!safeFile(l.file, [root], budget.left)) continue;
    budget.left -= fs.statSync(l.file).size;
    out.push(`@font-face { font-family: "${l.family}"; src: url(${dataURL(l.file)}); font-display: swap; }`);
    if (!kept.includes(l.family)) kept.push(l.family);
    if (l.variable) vars.push(`${l.variable}: "${l.family}"`);
  }
  const want = [...nf.google.map((g) => g.family), ...wantedFamilies(css + "\n" + own)];
  for (const g of nf.google) if (g.variable) vars.push(`${g.variable}: "${g.family}"`);
  const missing: string[] = [];
  for (const fam of [...new Set(want)]) {
    if (kept.some((k) => k.toLowerCase().replace(/ variable$/, "") === fam.toLowerCase().replace(/ variable$/, ""))) continue;
    const faces = await googleFont(fam, budget);
    if (faces) {
      out.push(faces);
      kept.push(fam);
    } else missing.push(fam);
  }
  if (vars.length) out.push(`:root { ${vars.join("; ")}; }`);
  if (kept.length) notes.push(`fonts embedded: ${kept.join(", ")}`);
  if (missing.length) notes.push(`fonts NOT found: ${missing.join(", ")} (not in the repository, its packages or Google Fonts; the artboards fall back to the next font in the stack)`);
  return { css: out.join("\n"), own };
}

function lucideSVG(dirs: string[], name: string): string | null {
  const kebab = name.replace(/^lucide:/, "").replace(/([a-z0-9])([A-Z])/g, "$1-$2").toLowerCase();
  for (const d of dirs) {
    const stat = path.join(d, "node_modules", "lucide-static", "icons", kebab + ".svg");
    if (fs.existsSync(stat)) return fs.readFileSync(stat, "utf8");
    for (const pkg of ["lucide-react", "lucide-vue-next", "lucide-svelte", "lucide"]) {
      for (const sub of ["dist/esm/icons", "dist/esm/icons/"]) {
        const f = path.join(d, "node_modules", pkg, sub, kebab + ".js");
        if (!fs.existsSync(f)) continue;
        const src = fs.readFileSync(f, "utf8");
        const nodes = [...src.matchAll(/\[\s*"(\w+)"\s*,\s*\{([^}]*)\}\s*\]/g)].map((m) => {
          const attrs = [...m[2].matchAll(/(\w+)\s*:\s*"([^"]*)"/g)].filter((a) => a[1] !== "key").map((a) => `${a[1].replace(/[A-Z]/g, (c) => "-" + c.toLowerCase())}="${a[2]}"`);
          return `<${m[1]} ${attrs.join(" ")}/>`;
        });
        if (nodes.length)
          return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">${nodes.join("")}</svg>`;
      }
    }
  }
  return null;
}

function tablerSVG(dirs: string[], name: string): string | null {
  const n = name.replace(/^tabler:/, "");
  for (const d of dirs) {
    const f = path.join(d, "node_modules", "@tabler", "icons", "icons", "outline", n + ".svg");
    if (fs.existsSync(f)) return fs.readFileSync(f, "utf8");
  }
  return null;
}

// @mdi/js: export var mdiAccount = "M12,4A4…"
function mdiSVG(dirs: string[], name: string): string | null {
  const n = name.replace(/^mdi[:-]/, "");
  const id = "mdi" + n.replace(/(^|-)([a-z0-9])/g, (_, __, c) => c.toUpperCase());
  for (const d of dirs) {
    const f = path.join(d, "node_modules", "@mdi", "js", "mdi.js");
    if (!fs.existsSync(f)) continue;
    const m = fs.readFileSync(f, "utf8").match(new RegExp(`\\b${id}\\s*=\\s*"([^"]+)"`));
    if (m) return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="currentColor"><path d="${m[1]}"/></svg>`;
  }
  return null;
}

function inlineIcons(root: string, html: string, notes: string[]): string {
  const dirs = pkgDirs(root);
  for (const d of fs.readdirSync(WORK, { withFileTypes: true })) if (d.isDirectory() && !d.name.startsWith(".")) dirs.push(...pkgDirs(path.join(WORK, d.name)).slice(0, 3));
  const done: string[] = [], missing: string[] = [];
  const out = html.replace(/<i\b((?:"[^"]*"|'[^']*'|[^>"'])*?)\sdata-icon\s*=\s*["']([^"']+)["']((?:"[^"]*"|'[^']*'|[^>"'])*)>\s*<\/i>/g, (all, a, name, b) => {
    const svg = !/^[\w:-]+$/.test(name) ? null : /^mdi[:-]/.test(name) ? mdiSVG(dirs, name) : name.startsWith("tabler:") ? tablerSVG(dirs, name) : (lucideSVG(dirs, name) ?? tablerSVG(dirs, name) ?? mdiSVG(dirs, name));
    if (!svg) {
      missing.push(name);
      return all;
    }
    done.push(name);
    const attrs = (a + " " + b).replace(/\s+/g, " ").trim();
    const cls = attrs.match(/\bclass\s*=\s*("[^"]*"|'[^']*')/);
    const style = attrs.match(/\bstyle\s*=\s*("[^"]*"|'[^']*')/);
    return svg
      .replace(/<\?xml[^>]*>|<!--[\s\S]*?-->/g, "")
      .replace(/\s(width|height|class)="[^"]*"/g, "")
      .replace(/<svg\b/, `<svg aria-hidden="true" width="1em" height="1em"${cls ? " class=" + cls[1] : ""}${style ? " style=" + style[1] : ""}`)
      .trim();
  });
  if (done.length) notes.push(`icons: ${[...new Set(done)].join(", ")}`);
  if (missing.length)
    notes.push(
      `icons NOT found: ${[...new Set(missing)].join(", ")} (with an icon package, use the name the code imports, in kebab-case; ` +
        `without one, the app draws its icons itself: copy that <svg> from its component into the artboard)`,
    );
  return out;
}

function inlineAssets(root: string, html: string, notes: string[], size: { images: number }): string {
  const done: string[] = [], missing: string[] = [];
  const out = html.replace(/\bdata-asset\s*=\s*["']([^"']+)["']/g, (all, p) => {
    const rel = p.replace(/^\/work(\/|$)/, WORK + "/");
    const cands = path.isAbsolute(rel) ? [rel] : [path.join(root, rel), path.join(root, "public", rel), path.join(WORK, rel)];
    const file = cands.find((c) => safeFile(c, [root, ...workRoots()])); // (the workspace's files only)
    const n = file ? fs.statSync(file).size : 0;
    if (!file || n > MAX_ASSET || size.images + n > MAX_IMAGES) {
      missing.push(p + (!file ? "" : n > MAX_ASSET ? " (over 400 KB)" : " (the images are over 600 KB together)"));
      return all;
    }
    size.images += n;
    done.push(p);
    return `src="${dataURL(file)}"`;
  });
  if (done.length) notes.push(`images: ${done.join(", ")}`);
  if (missing.length) notes.push(`images NOT found: ${missing.join(", ")}`);
  return out;
}

// withImports: a stylesheet with the local stylesheets it @imports put in place (three deep,
// files of the repository only); what isn't found stays for offline() to take out
function withImports(file: string, root: string, depth: number, seen: Set<string>): string {
  seen.add(path.resolve(file));
  const s = fs.readFileSync(file, "utf8");
  if (depth >= 3) return s;
  return s.replace(/@import\s+(?:url\(\s*)?["']?([^"')\s;]+)["']?\s*\)?([^;]*);/g, (all, u, media) => {
    if (/^([a-z]+:)?\/\//i.test(u) || media.trim()) return all;
    const f = path.resolve(path.dirname(file), u);
    if (seen.has(f)) return ""; // (in already)
    return /\.css$/i.test(f) && safeFile(f, [root]) ? `/* ${path.relative(root, f)} */\n${withImports(f, root, depth + 1, seen)}` : all;
  });
}

// offline: the CSS without what would load from the network, which the canvas's sandbox blocks
// (an @import, a remote url()): put in cut, for the notes
function offline(css: string, cut: string[]): string {
  const banners: string[] = [];
  // comments out (one may say "@import"), strings kept whole (content: "/*" is no comment);
  // /*! licence */ banners go back on top after
  css = css.replace(/("(?:[^"\\\n]|\\[\s\S])*"|'(?:[^'\\\n]|\\[\s\S])*')|\/\*[\s\S]*?\*\//g, (m, str) => {
    if (str) return str;
    if (m.startsWith("/*!")) banners.push(m);
    return "";
  });
  css = css
    .replace(/(^|[;{}])(\s*)@import\b[^;{}]*;?/g, (m, pre, sp) => {
      cut.push(m.slice(pre.length + sp.length).trim());
      return pre;
    })
    .replace(/url\(\s*["']?\s*(?:https?:)?\/\/[^)]*\)|image-set\([^)]*?["']\s*(?:https?:)?\/\/[^)]*\)/gi, (m) => {
      cut.push(m);
      return "none";
    });
  if (banners.length) css = banners.join("\n") + "\n" + css;
  return css;
}

// the built copy of a source: canvas.html (or the folder canvas/) → canvas.built.html
export function builtPath(file: string): string {
  return file.replace(/\/+$/, "").replace(/(\.html?)?$/i, ".built.html");
}

// A source written as a folder, one file per artboard or two (A.html, B.html…, in name order):
// no single write has to hold the whole canvas, and a revision rewrites one file. A file may
// hold a <title> and the <style id="design"> too.
function joinFolder(dir: string, notes: string[]): string | null {
  const files = fs
    .readdirSync(dir)
    .filter((n) => /\.html?$/i.test(n) && !/\.built\.html$/i.test(n) && safeFile(path.join(dir, n), workRoots()))
    .sort();
  if (!files.length) return null;
  let title = "";
  const design: string[] = []; // (every file's, in file order, each once)
  const parts: string[] = [];
  for (const n of files) {
    let s = fs.readFileSync(path.join(dir, n), "utf8");
    const t = s.match(/<title>([\s\S]*?)<\/title>/i);
    if (t && !title) title = t[1].trim();
    for (const d of designCSS(s, notes)) if (!design.includes(d)) design.push(d);
    s = withoutDesign(s).replace(/<!doctype[^>]*>|<\/?(html|head|body)\b[^>]*>|<meta\b[^>]*>|<title>[\s\S]*?<\/title>/gi, "");
    // a file is one artboard: one left open would swallow the next file's (small models drop the
    // last </section>), so it's closed at the file's end
    const bare = s.replace(/<!--[\s\S]*?-->/g, "");
    const open = (bare.match(/<section\b/gi) || []).length - (bare.match(/<\/section\s*>/gi) || []).length;
    if (open > 0) {
      s = s.trimEnd() + "\n" + "</section>".repeat(open);
      notes.push(`${n} left ${open === 1 ? "a <section>" : open + " <section>s"} open: closed at its end (check the file ends its artboard)`);
    }
    parts.push(`<!-- ${n} -->\n${s.trim()}`);
  }
  return `<!doctype html>\n<html>\n<head>\n<meta name="switchboard-canvas" content="1">\n<title>${title || path.basename(dir)}</title>\n${design.length ? `<style id="design">\n${design.join("\n\n")}\n</style>\n` : ""}</head>\n<body>\n${parts.join("\n\n")}\n</body>\n</html>\n`;
}

async function build(root: string, file: string): Promise<Result> {
  if (/\.built\.html$/i.test(file)) return { text: `${file} is a built copy: give the source you write (${file.replace(/\.built\.html$/i, ".html")}).`, isError: true };
  let html = "";
  const folderNotes: string[] = [];
  try {
    if (fs.statSync(file).isDirectory()) {
      const joined = joinFolder(file, folderNotes);
      if (!joined) return { text: `${file} has no .html files: write one per artboard (A.html, B.html…).`, isError: true };
      html = joined;
    } else html = fs.readFileSync(file, "utf8");
  } catch {
    return { text: `Can't read ${file}: write the canvas source there first.`, isError: true };
  }
  const notes: string[] = [...folderNotes];
  // the source's own CSS stays, after the repository's (so its rules win where both style a
  // class): replacing it dropped every rule the agent wrote, and the canvas came out unstyled.
  // Every design tag's, merged into one where the first was; the markup without them is what
  // Tailwind reads (the CSS's own text has no class names to compile).
  const parts = designCSS(html, notes);
  const slot = "<!--sb:design-->"; // (where the first was: the built style goes there)
  html = withoutDesign(html, slot);
  const entry = tailwindEntry(root);
  let css = "";
  let cssBase = root;
  if (entry) {
    try {
      const r = await compileTailwind(root, entry, html.replace(slot, ""));
      css = r.css;
      cssBase = path.dirname(entry.file);
      notes.push(r.note);
    } catch (e: any) {
      return {
        text:
          `Couldn't compile the repository's Tailwind CSS (${path.relative(root, entry.file)}): ${e?.message ?? e}\n` +
          `Fix that (usually: install the dependencies), or write the design's CSS yourself in <style id="design"> in the source and save it without design_kit.`,
        isError: true,
      };
    }
  } else {
    let total = 0;
    for (const sh of appSheets(root)) {
      css += `/* ${path.relative(root, sh.file)} */\n${sh.css}\n`;
      total += sh.css.length;
    }
    if (css) notes.push(`stylesheets as they are: ${(total / 1024).toFixed(0)} KB`);
    else notes.push(parts.length ? `${noAppCSS(root).replace(/\. Write[\s\S]*$/, "")}: your CSS in <style id="design"> is the design's` : `${noAppCSS(root)}, or the canvas comes out unstyled`);
  }
  const f = await fonts(root, css, cssBase, notes, parts.join("\n\n"));
  const cut: string[] = [];
  css = offline(f.css + "\n" + css.replace(/@font-face\s*\{[^}]*\}/g, ""), cut);
  let own = offline(f.own, cut).trim();
  // a canvas built before the mark was always written gives the repository's CSS back as its own:
  // the same CSS goes (it's in already); changed since, only the agent can tell which rules are whose
  const repoCSS = css.trim();
  if (repoCSS && own.startsWith(repoCSS)) own = own.slice(repoCSS.length).trim();
  else if (mostlyIn(own, repoCSS))
    notes.push(
      `most of your CSS in <style id="design"> is the repository's too, from an older build: it is in twice, and the old rules win. Keep only the rules you wrote in that tag and build again`,
    );
  if (cut.length) notes.push(`left out of the CSS (the canvas loads nothing from the network): ${[...new Set(cut)].slice(0, 4).map((c) => c.slice(0, 80)).join(", ")}${cut.length > 4 ? ", …" : ""}`);
  const fontCSS = f.css;
  html = inlineIcons(root, html, notes);
  const size = { images: 0 };
  html = inlineAssets(root, html, notes, size);
  if (own) notes.push(`your CSS in <style id="design"> kept (${(own.length / 1024).toFixed(0)} KB)${css.trim() ? ", after the repository's" : ""}`);
  // (the mark also with nothing after it: read back, all of it would pass for the source's own)
  const style = `<style id="design">\n${css.trim() || own ? [css.trim(), OWN_MARK, own].filter(Boolean).join("\n") : ""}\n</style>`;
  if (html.includes(slot)) html = html.replace(slot, () => style);
  else if (/<\/head>/i.test(html)) html = html.replace(/<\/head>/i, () => style + "\n</head>");
  else html = style + "\n" + html;
  if (!/<meta\s+name=["']switchboard-canvas["']/.test(html)) {
    // (a source of only artboards has no <head>: the canvas mark goes first; <header> is no head)
    if (/<head(?=[\s>])[^>]*>/i.test(html)) html = html.replace(/<head(?=[\s>])[^>]*>/i, (h) => h + '\n<meta name="switchboard-canvas" content="1">');
    else html = '<meta name="switchboard-canvas" content="1">\n' + html;
  }
  const out = builtPath(file);
  fs.rmSync(out, { force: true }); // (a link there is replaced, never written through)
  fs.writeFileSync(out, html, { flag: "wx" });
  const bytes = Buffer.byteLength(html);
  const kb = (bytes / 1024).toFixed(0);
  if (bytes > MAX_BUILT) {
    const k = (n: number) => `${(n / 1024).toFixed(0)} KB`;
    const fontB = Buffer.byteLength(fontCSS), cssB = Buffer.byteLength(css) - fontB, imgB = Math.ceil((size.images * 4) / 3);
    return {
      text:
        `Built ${out}, but it's ${kb} KB: over the ${MAX_BUILT >> 10} KB a canvas can be saved at. Fonts ${k(fontB)}, CSS ${k(cssB)}, images ${k(imgB)}, markup ${k(bytes - fontB - cssB - imgB)}. ` +
        `Make the biggest smaller (fewer or smaller images, fewer artboards; the fonts and CSS come from the repository) and call design_kit again.`,
      isError: true,
    };
  }
  return {
    text:
      `Built ${out} (${kb} KB) from ${file}: ${notes.join("; ")}.\n` +
      `Next: artifact_create with kind "html" and file "${out}" (or artifact_update with file). To change the design, edit ${fs.statSync(file).isDirectory() ? "the artboard's file in " : ""}${file} (not the built copy) and call design_kit again.`,
    isError: false,
  };
}

export async function designKit(args: Record<string, unknown>): Promise<Result> {
  fileCache.clear(); // (the files as they are now)
  const root = repoDir(args.repo);
  if (typeof root !== "string") return root;
  const html = String(args.html ?? "").trim();
  if (!html) return survey(root);
  const file = path.resolve(WORK, html.replace(/^\/work(\/|$)/, "")); // (/work/x is under WORK)
  // (under the workspace once links are resolved, a repository linked into it included: the
  // source, and the folder the built copy goes in)
  const roots = workRoots(), under = (f: string) => roots.some((r) => inside(f, r));
  if (!file.startsWith(WORK + "/")) return { text: `html must be a file under ${WORK}.`, isError: true };
  if (!fs.existsSync(path.dirname(file))) return { text: `Can't read ${file}: write the canvas source there first.`, isError: true };
  if ((fs.existsSync(file) && !under(file)) || !under(path.dirname(file))) return { text: `html must be a file under ${WORK}.`, isError: true };
  return build(root, file);
}

if (process.argv[2] === "__compile" && process.argv[1] === import.meta.filename) {
  compileChild().catch((e: any) => {
    process.stderr.write(String(e?.message ?? e) + "\n");
    process.exit(1);
  });
}
