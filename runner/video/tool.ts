// switchboard_video: the tool. One action and flat arguments a call (3.2). The model changes a
// project only through named ops (ops.ts); long work runs as background jobs (jobs.ts) and a call
// waits at most 200 s for one, saying how far it is.

import fs from "node:fs";
import path from "node:path";
import { modelSees } from "../record.ts";
import { blackFrozen, checkLines, formatCheck, loudCheck } from "./checks.ts";
import { checkChanges, gate } from "./deliver.ts";
import { canvas, MAX_SOURCE_SECONDS, pickFps, readSource, sourceLine } from "./ingest.ts";
import { readJob, startJob, waitJob, progressText, type JobKind } from "./jobs.ts";
import { editFrame, editLabel, fileFrame, lookSize, sheet, sourceFrame, spread, type Tile } from "./look.ts";
import { clock, err, ffmpeg, fail, inWork, mb, probe, round3, secs, shown, UserError, type Result } from "./media.ts";
import { loadNotes } from "./notes.ts";
import { applyOps, OPS, warnings } from "./ops.ts";
import { dirOf, duration, fileOf, history, list, load, mergeSources, newProject, NAME_RE, opRange, place, projectName, save, snapshot, spanText, toSource, update, type Project } from "./project.ts";
import { compilePart, encFor, PRESETS, planParts, renderPart, type Preset } from "./render.ts";
import { build } from "./overlays.ts";
import { assemble, finish, loudness, RATE } from "./sound.ts";
import { phrasesOf } from "./transcript.ts";
import { ctxOf, rangeOf, timeOf, boxOf } from "./refs.ts";

type Args = Record<string, any>;
type IsMail = () => Promise<boolean>;

const ACTIONS = ["new", "probe", "transcript", "look", "notes", "auto", "edit", "show", "undo", "preview", "render", "check", "deliver", "export"];

// Calls that change a project or use its scratch files take turns, project by project: the agent
// may send two at once, and an edit that follows a thing for a minute would be saved over the one
// made meanwhile (or two looks would write the same frames).
const turns = new Map<string, Promise<unknown>>();
const TAKES_TURNS = new Set(["new", "edit", "auto", "undo", "look", "preview", "notes"]);

export async function video(args: Args, isMail: IsMail = async () => false): Promise<Result> {
  const action = String(args?.action ?? "");
  const key = String(args?.project ?? args?.file ?? "");
  if (!TAKES_TURNS.has(action) || !key) return act(args, isMail);
  const before = turns.get(key) ?? Promise.resolve();
  const mine = before.then(() => act(args, isMail));
  const done = mine.catch(() => undefined);
  turns.set(key, done);
  void done.then(() => turns.get(key) === done && turns.delete(key));
  return mine;
}

async function act(args: Args, isMail: IsMail): Promise<Result> {
  try {
    const action = String(args?.action ?? "");
    switch (action) {
      case "new":
        return await doNew(args, isMail);
      case "probe":
        return await doProbe(args);
      case "look":
        return await doLook(args);
      case "show":
        return doShow(args);
      case "edit":
        return await doEdit(args);
      case "undo":
        return doUndo(args);
      case "preview":
        return await doPreview(args);
      case "render":
        return await doRender(args, isMail);
      case "check":
        return await doCheck(args);
      case "deliver":
        return await doDeliver(args, isMail);
      case "notes":
        return await doNotes(args);
      case "transcript":
      case "auto": {
        const sp = await import("./speech.ts").catch(() => null);
        if (!sp) return err(`${action} needs speech to text, which this runner doesn't have yet`);
        return action === "transcript" ? await sp.doTranscript(args, isMail) : await sp.doAuto(args, isMail);
      }
      case "export": {
        const ex = await import("./export.ts").catch(() => null);
        if (!ex) return err("export isn't in this runner yet");
        return await ex.doExport(args);
      }
      default:
        return err(`action must be one of ${ACTIONS.join(", ")}${action ? `, not "${action}"` : ""}`);
    }
  } catch (e: any) {
    if (e instanceof UserError) return err(e.message);
    return err(`${e?.message ?? e}`);
  }
}

const ok = (text: string, image?: string | null): Result => ({ text, isError: false, ...(image ? { image } : {}) });

function project(args: Args): Project {
  return load(projectName(args.project));
}

// ---------------------------------------------------------------- new, probe

async function doNew(args: Args, isMail: IsMail): Promise<Result> {
  const name = projectName(args.project);
  if (fs.existsSync(fileOf(name))) fail(`there is already a project "${name}": use it (show, edit), or give another name`);
  let files: any = args.sources ?? args.files ?? args.file;
  if (typeof files === "string") files = [files];
  if (!Array.isArray(files) || !files.length) fail("give sources: the video files (and pictures) in the order they should play, paths under /work");
  if (files.length > 50) fail("at most 50 sources in a project");
  const aspect = String(args.aspect ?? "source");
  if (!["source", "16:9", "9:16", "1:1", "4:5"].includes(aspect)) fail('aspect must be "source", "16:9", "9:16", "1:1" or "4:5"');
  const p = newProject(name, String(args.title ?? name).slice(0, 200), aspect);
  const first = [];
  for (let i = 0; i < files.length; i++) first.push(await readSource(p, String(files[i]), String.fromCharCode(65 + (i % 26)) + (i >= 26 ? String(Math.floor(i / 26)) : "")));
  const vid = first.find((s) => s.kind === "video");
  if (!vid && !first.some((s) => s.kind === "image")) fail("no video or picture among the sources (sound alone goes in later with the music op)");
  const total = first.reduce((a, s) => a + s.dur, 0);
  if (total > MAX_SOURCE_SECONDS) fail(`the sources last ${clock(total)}: a project takes at most 3 hours`);
  p.fps = vid ? pickFps(vid.fps) : 30;
  const c = canvas(aspect, vid?.w ?? first[0].w, vid?.h ?? first[0].h);
  p.W = c.W;
  p.H = c.H;
  p.sources = first;
  for (const s of first) {
    if (s.kind === "video") p.segs.push({ id: `k${p.segs.length + 1}`, src: s.id, a: 0, b: round3(s.dur) });
    else if (s.kind === "image") p.segs.push({ id: `k${p.segs.length + 1}`, src: s.id, a: 0, b: 3, hold: 3, fit: "blur-fill", push: true });
  }
  p.counters.k = p.segs.length;
  if (!p.segs.length) fail("nothing to put on the timeline");
  fs.mkdirSync(dirOf(name), { recursive: true });
  save(p);
  startJob(name, "ingest", `ingest:${p.sources.map((s) => s.id).join(",")}`);
  const sp = await import("./speech.ts").catch(() => null);
  if (sp && p.sources.some((s) => s.audio)) sp.startSpeech(p);
  // a contact sheet of the sources, as recorded
  const size = lookSize(p, 480);
  const tiles: Tile[] = [];
  const tmp = path.join(dirOf(name), "look");
  fs.mkdirSync(tmp, { recursive: true });
  const pics = first.filter((s) => s.kind !== "audio");
  const per = Math.max(1, Math.floor(8 / pics.length));
  for (const s of pics) {
    const ts = s.kind === "image" ? [0] : spread(0, s.dur, Math.min(per, 4));
    for (const t of ts) {
      if (tiles.length >= 12) break;
      const f = path.join(tmp, `new-${tiles.length}.png`);
      await sourceFrame(p, s.id, t, f, size);
      tiles.push({ png: f, label: `${s.id} ${clock(t)}` });
    }
  }
  const img = tiles.length ? await sheet(tiles, path.join(tmp, "new.png")) : null;
  for (const t of tiles) fs.rmSync(t.png, { force: true });
  update(name, (q) => void (q.looked = q.rev));
  const speechNote = !p.sources.some((s) => s.audio) ? "No sound in the sources." : sp ? "Speech to text runs in the background: transcript waits for it and lists the phrases with ids." : "Speech to text isn't installed here: no transcript, phrase ids or auto.";
  return ok(
    `Project ${name}: ${p.W}×${p.H}, ${p.fps} fps, ${clock(duration(place(p)))} on the timeline (the sources in order).\n` +
      p.sources.map(sourceLine).join("\n") +
      `\nEdit-ready copies are being made in the background (render waits for them). ${speechNote}` +
      (img ? "\nThe sheet: frames of each source." : ""),
    img,
  );
}

async function doProbe(args: Args): Promise<Result> {
  const f = inWork(String(args.file ?? ""));
  if (!fs.existsSync(f)) fail(`no file at ${shown(f)}`);
  const pr = await probe(f);
  if (!pr) fail(`${shown(f)} isn't a video, picture or sound file ffmpeg can read`);
  const v = pr!.video;
  const a = pr!.audio;
  const lines = [`${shown(f)}: ${pr!.format}, ${clock(pr!.dur)}, ${mb(pr!.size)}`];
  if (v) lines.push(`picture: ${v.codec} ${v.w}×${v.h}${v.rotate ? ` (rotated ${v.rotate}°)` : ""}, ${v.still ? "a still" : `${round3(v.fps)} fps${Math.abs(v.fps - v.avgFps) / Math.max(1, v.fps) > 0.01 ? ` (variable: ${round3(v.avgFps)} on average)` : ""}`}, ${v.pix}${v.transfer ? `, ${v.transfer}` : ""}`);
  if (a) lines.push(`sound: ${a.codec} ${a.rate} Hz, ${a.channels} channel${a.channels > 1 ? "s" : ""}`);
  else lines.push("no sound");
  return ok(lines.join("\n"));
}

// ---------------------------------------------------------------- look, show

async function doLook(args: Args): Promise<Result> {
  const p = project(args);
  const of = String(args.of ?? "edit");
  const c = ctxOf(p);
  const total = duration(c.pl);
  let times: number[];
  let span = total;
  let srcId: string | null = null;
  let vfile: string | null = null;
  if (of.startsWith("source:")) {
    srcId = of.slice(7).toUpperCase();
    const s = p.sources.find((x) => x.id === srcId) ?? fail(`no source ${srcId}: ${p.sources.map((x) => x.id).join(", ")}`);
    span = s!.dur;
  } else if (/^v\d+$/.test(of)) {
    const vf = path.join(dirOf(p.name), "versions", `${of}.json`);
    if (!fs.existsSync(vf)) fail(`no ${of} delivered from this project`);
    const v = JSON.parse(fs.readFileSync(vf, "utf8"));
    vfile = v.review;
    span = v.duration;
  } else if (of !== "edit") fail('of must be "edit", "source:A" or a delivered version ("v2")');
  const num = (x: unknown, what: string) => {
    if (of === "edit") return timeOf(c, x, "at", what);
    const n = typeof x === "number" ? x : Number(String(x).replace(/^(\d+):(\d+(\.\d+)?)$/, (_m, a, b) => String(Number(a) * 60 + Number(b))));
    if (!isFinite(n) || n < 0 || n > span + 0.05) fail(`${what} ${JSON.stringify(x)} isn't a time in 0–${round3(span)}`);
    return n;
  };
  if (args.at !== undefined) {
    const at = Array.isArray(args.at) ? args.at : [args.at];
    if (at.length > 12) fail("at most 12 frames a sheet");
    times = at.map((x: unknown) => num(x, "at"));
  } else if (args.every !== undefined) {
    const every = Number(args.every);
    if (!(every > 0)) fail("every must be seconds over 0");
    const a = args.from !== undefined ? num(args.from, "from") : 0;
    const b = args.to !== undefined ? num(args.to, "to") : span;
    times = [];
    for (let t = a; t < b - 1e-6 && times.length < 12; t += every) times.push(round3(t));
  } else {
    const a = args.from !== undefined ? num(args.from, "from") : 0;
    const b = args.to !== undefined ? num(args.to, "to") : span;
    times = spread(a, b, Math.min(12, Math.max(1, Number(args.n) || 8)));
  }
  const box = args.box !== undefined ? boxOf(c, args.box) : null;
  const zoom = !!args.zoom && !!box;
  const tmp = path.join(dirOf(p.name), "look");
  fs.mkdirSync(tmp, { recursive: true });
  const size = zoom ? lookSize(p, 1280) : lookSize(p, 640);
  const tiles: Tile[] = [];
  for (const [i, t] of times.entries()) {
    const f = path.join(tmp, `look-${i}.png`);
    if (srcId) await sourceFrame(p, srcId, t, f, size);
    else if (vfile) await fileFrame(vfile, t, f, size);
    else await editFrame(p, t, f, size);
    if (zoom) {
      const [x, y, w, h] = box!;
      const cf = path.join(tmp, `look-${i}-z.png`);
      await ffmpeg(["-i", f, "-vf", `crop=${Math.max(16, Math.round(w * size.W))}:${Math.max(16, Math.round(h * size.H))}:${Math.round(x * size.W)}:${Math.round(y * size.H)},scale=640:-2:flags=lanczos`, cf], "zooming in");
      fs.renameSync(cf, f);
    }
    const label = srcId ? `${srcId} ${clock(t)}` : vfile ? `${of} ${clock(t)}` : editLabel(p, t);
    tiles.push({ png: f, label, box: zoom ? null : box });
  }
  const img = await sheet(tiles, path.join(tmp, "look.png"));
  for (const t of tiles) fs.rmSync(t.png, { force: true });
  if (of === "edit") update(p.name, (q) => void (q.looked = Math.max(q.looked ?? 0, p.rev)));
  const lines = times.map((t) => (of === "edit" ? `${editLabel(p, t)}${onScreenText(p, t)}` : `${srcId ?? of} ${clock(t)}`));
  return ok(`${tiles.length} frame${tiles.length > 1 ? "s" : ""} of ${of === "edit" ? "the edit" : of}${zoom ? " (zoomed to the box)" : ""}:\n${lines.join("\n")}`, img);
}

/** What the tool put on screen at t, in words (for a model that can't see). */
function onScreenText(p: Project, t: number): string {
  const pl = place(p);
  const bits: string[] = [];
  if (pl.length) {
    const s = toSource(pl, t);
    bits.push(`${s.seg.src} at ${clock(s.point.t)}`);
  }
  for (const o of p.ops) {
    const r = opRange(pl, o);
    if (!r || t < r[0] - 0.02 || t > r[1] + 0.02) continue;
    if (o.op === "zoom") bits.push(`zoom ${o.id} ${o.scale}×`);
    else if (o.op === "callout") bits.push(`${o.shape} ${o.id}${o.label ? ` "${o.label}"` : ""}`);
    else if (o.op === "text") bits.push(`${o.style} ${o.id} "${o.text}"`);
    else if (o.op === "overlay") bits.push(`${o.as} ${o.id}`);
    else if (o.op === "caption") bits.push(`caption "${o.text}"`);
  }
  return bits.length ? ` · ${bits.join(", ")}` : "";
}

function doShow(args: Args): Result {
  const p = project(args);
  const c = ctxOf(p);
  const pl = c.pl;
  const total = duration(pl);
  const a = args.from !== undefined ? timeOf(c, args.from, "from") : 0;
  const b = args.to !== undefined ? timeOf(c, args.to, "to") : total;
  const phr = phrasesOf(p);
  const lines: string[] = [`${p.name}: "${p.title}", ${p.W}×${p.H} ${p.fps} fps, ${clock(total)}, rev ${p.rev}${p.render ? `; rendered at rev ${p.render.rev}${p.render.rev === p.rev ? "" : " (out of date)"}` : ", not rendered"}${p.artifact ? `; delivered ${p.delivered.length}× (artifact ${p.artifact})` : ""}`];
  lines.push(`sound: clean ${p.audio.clean}, ${p.audio.loudness} LUFS; captions ${p.captions.mode}${p.captions.mode !== "off" ? ` (${p.captions.style})` : ""}${p.accent ? `; accent ${p.accent}` : ""}`);
  lines.push("", "Clips:");
  for (const s of pl) {
    if (s.t1 < a || s.t0 > b) continue;
    const src = p.sources.find((x) => x.id === s.src);
    const what = src?.kind === "card" ? `title card ${src.id} "${src.card?.text}"` : src?.kind === "image" ? `picture ${src.id}` : s.hold ? `${s.src} frame at ${clock(s.a)} held` : `${s.src} ${clock(s.a)}–${clock(s.b)}${s.rate && s.rate !== 1 ? ` at ${s.rate}×` : ""}`;
    const phs = phr.filter((x) => x.src === s.src && !s.hold && x.e > s.a + 0.05 && x.s < s.b - 0.05);
    const ptxt = phs.length ? `: ${phs.length > 3 ? `${phs[0].id}…${phs[phs.length - 1].id}` : phs.map((x) => x.id).join(" ")} "${phs[0].text.slice(0, 50)}${phs[0].text.length > 50 ? "…" : ""}"` : "";
    lines.push(`${clock(s.t0)}–${clock(s.t1)} ${what}${ptxt}`);
  }
  const ops = p.ops.filter((o) => {
    const r = opRange(pl, o);
    return !r || (r[1] >= a && r[0] <= b);
  });
  if (ops.length) {
    lines.push("", "Ops:");
    for (const o of ops) {
      const r = opRange(pl, o);
      const d = o.op === "zoom" ? `${o.scale}× at ${o.center}` : o.op === "callout" ? `${o.shape}${o.label ? ` "${o.label}"` : ""}` : o.op === "text" ? `${o.style} "${o.text}"` : o.op === "overlay" ? `${o.as} ${o.src}` : o.op === "volume" ? (o.beep ? "bleep" : o.mute ? "mute" : `${o.gain} dB`) : o.op === "caption" ? `"${o.text}"` : "";
      lines.push(`${o.id} ${o.op} ${spanText(r, clock)} ${d}`.trimEnd());
    }
  }
  const w = warnings(p);
  if (w.length) lines.push("", "Warnings:", ...w);
  return ok(lines.join("\n"));
}

// ---------------------------------------------------------------- edit, undo

async function doEdit(args: Args): Promise<Result> {
  const name = projectName(args.project);
  let ops = args.ops;
  if (typeof ops === "string") {
    try {
      ops = JSON.parse(ops);
    } catch {
      fail("ops must be a list of operations (JSON)");
    }
  }
  if (ops && !Array.isArray(ops) && typeof ops === "object") ops = [ops];
  const p = load(name);
  const before = duration(place(p));
  const work: Project = structuredClone(p);
  const res = await applyOps(work, ops);
  // saved as one: the snapshot first, then the change (under the project's lock: a job's result stays)
  snapshot(p, `edit: ${(ops as any[]).map((o) => o?.op).join(", ")}`);
  update(name, (q) => {
    mergeSources(work, q.sources);
    q.sources = work.sources;
    for (const k of EDITED) (q as any)[k] = (work as any)[k];
    q.rev = work.rev;
  });
  if (res.ingest) startJob(name, "ingest", `ingest:${work.sources.map((s) => s.id).join(",")}`);
  const after = duration(place(work));
  return ok(
    `${res.lines.join("\n")}\nDuration ${clock(before)} → ${clock(after)}.` + (res.warnings.length ? `\nWarnings:\n${res.warnings.map((w) => `- ${w}`).join("\n")}` : "") + "\nLook at the changed moments (look) before you render.",
  );
}

/** What an edit changes (and undo puts back): everything but the sources' state, the jobs' results and the rounds of notes. */
const EDITED = ["segs", "ops", "counters", "audio", "captions", "replace", "captionText", "accent", "W", "H", "aspect", "reframe", "transform", "translations"] as const;

function doUndo(args: Args): Result {
  const name = projectName(args.project);
  const steps = Math.max(1, Math.min(40, Number(args.steps) || 1));
  const h = history(name);
  if (!h.length) fail("nothing to undo");
  const k = Math.max(0, h.length - steps);
  const target = h[k];
  const snap = JSON.parse(fs.readFileSync(target.file, "utf8")).p as Project;
  const undone = h.slice(k).map((x) => x.what);
  update(name, (q) => {
    mergeSources(snap, q.sources);
    for (const kk of [...EDITED, "sources"] as const) (q as any)[kk] = (snap as any)[kk];
    q.rev++;
  });
  for (const x of h.slice(k)) fs.rmSync(x.file, { force: true });
  return ok(`Undone: ${undone.reverse().join("; ")}. Now ${clock(duration(place(load(name))))}.`);
}

// ---------------------------------------------------------------- preview, render, check

async function doPreview(args: Args): Promise<Result> {
  const p = project(args);
  const c = ctxOf(p, args.in, args.source);
  let r: [number, number];
  if (args.at !== undefined && args.from === undefined) {
    const t = timeOf(c, args.at, "at");
    r = [Math.max(0, t - 4), Math.min(duration(c.pl), t + 4)];
  } else r = rangeOf(c, args);
  if (r[1] - r[0] > 60.001) fail(`a preview is at most 60 s (that's ${secs(r[1] - r[0])}): look at frames of longer stretches, or render`);
  if (r[1] - r[0] < 0.2) fail("give a stretch of at least 0.2 s");
  const { ingestAll } = await import("./renderjob.ts");
  await ingestAll(p, () => {});
  const size = lookSize(p, 960);
  const f0 = Math.round(r[0] * p.fps);
  const f1 = Math.round(r[1] * p.fps);
  const g = build(p, c.pl, size.W, size.H);
  const parts = planParts(p, c.pl, [f0, f1]);
  const d = path.join(dirOf(p.name), "preview");
  fs.mkdirSync(d, { recursive: true });
  const cp = compilePart(p, parts[0], g, size.W, size.H, true, path.join(d, "graphics.ass"));
  const vid = path.join(d, `video-${process.pid}.mp4`);
  const e = { ...encFor(p, "auto", null, r[1] - r[0]), W: size.W, H: size.H, crf: 26, preset: "veryfast", maxrate: 0 };
  await renderPart(cp, e, vid, d);
  const raw = path.join(d, "raw.wav");
  const wav = path.join(d, "sound.wav");
  const samples = Math.round(((f1 - f0) / p.fps) * RATE);
  await assemble(p, c.pl, raw, d, [f0 / p.fps, f1 / p.fps]);
  const loud = await finish(p, raw, wav, samples, null);
  const out = path.join(d, `${p.name}-preview.mp4`);
  await ffmpeg(["-i", vid, "-i", wav, "-map", "0:v", "-map", "1:a", "-c:v", "copy", "-c:a", "aac", "-b:a", "128k", "-movflags", "+faststart", out], "making the preview");
  for (const f of [vid, raw, wav]) fs.rmSync(f, { force: true });
  const times = spread(0, (f1 - f0) / p.fps, Math.min(6, Math.max(2, Math.round((r[1] - r[0]) / 3))));
  const tiles: Tile[] = [];
  for (const [i, t] of times.entries()) {
    const png = path.join(d, `f-${i}.png`);
    await fileFrame(out, t, png, size);
    tiles.push({ png, label: editLabel(p, r[0] + t) });
  }
  const img = await sheet(tiles, path.join(d, "preview.png"));
  for (const t of tiles) fs.rmSync(t.png, { force: true });
  update(p.name, (q) => void (q.looked = Math.max(q.looked ?? 0, p.rev)));
  const l = await loudness(out).catch(() => null);
  void loud;
  return ok(`Preview of ${clock(r[0])}–${clock(r[1])} (540p, everything applied): ${shown(out)}${l && isFinite(l.I) ? `\nLoudness of the stretch: ${l.I.toFixed(1)} LUFS (a short stretch reads a little off the whole)` : ""}\n${times.map((t) => editLabel(p, r[0] + t) + onScreenText(p, r[0] + t)).join("\n")}`, img);
}

function renderText(p: Project): string {
  const r = p.render!;
  const fails = r.checks.filter((c) => !c.ok);
  return (
    `Rendered: ${shown(r.file)} (${clock(r.duration)}, ${r.W}×${r.H} ${r.fps} fps, ${mb(r.size)}, ${r.preset}; ${(r as any).parts} part${(r as any).parts === 1 ? "" : "s"}, ${(r as any).cachedParts} unchanged, ${(r as any).secs} s).\n` +
    `Review copy ${shown(r.review)}, poster ${shown(r.poster)}${r.captions ? `, captions ${shown(r.captions)}` : ""}.\nChecks:\n${checkLines(r.checks)}` +
    (fails.some((c) => c.blocking) ? "\nA blocking check failed: fix it and render again (deliver refuses until then, unless you accept it by name with the reason in summary)." : "\nThe sheet: eight frames of the result. Look at it; then deliver.")
  );
}

async function doRender(args: Args, isMail: IsMail): Promise<Result> {
  const p = project(args);
  const preset = String(args.preset ?? "auto") as Preset;
  if (!PRESETS.includes(preset)) fail(`preset must be one of ${PRESETS.join(", ")}`);
  const maxMb = args.max_mb === undefined || args.max_mb === null ? null : Number(args.max_mb);
  if (maxMb !== null && !(maxMb >= 1 && maxMb <= 4000)) fail("max_mb must be a size in MB (1–4000)");
  encFor(p, preset, maxMb, duration(place(p))); // (its errors now, not in the job)
  if (p.render && p.render.rev === p.rev && p.render.preset === preset && fs.existsSync(p.render.file) && !args.again && (maxMb === null)) {
    update(p.name, (q) => void (q.looked = Math.max(q.looked ?? 0, p.rev)));
    return ok(`Already rendered at this rev.\n${renderText(p)}`, (p.render as any).sheet);
  }
  const key = `${p.rev}:${preset}:${maxMb ?? ""}`;
  startJob(p.name, "render", key, { preset, max_mb: maxMb }, !!args.again);
  return await waitFor(p.name, "render", isMail, (q) => {
    update(q.name, (x) => void (x.looked = Math.max(x.looked ?? 0, x.render?.rev ?? 0)));
    return ok(renderText(load(q.name)), (load(q.name).render as any)?.sheet);
  });
}

/** Waits for a job; done: the callback's answer; failed: the error; else how far it is. */
async function waitFor(name: string, kind: JobKind, isMail: IsMail, done: (p: Project) => Result): Promise<Result> {
  const j = await waitJob(name, kind, isMail);
  if (!j) return err("the job didn't start");
  if (j.state === "done") return done(load(name));
  if (j.state === "failed") {
    let tail = "";
    try {
      tail = fs.readFileSync(path.join(dirOf(name), "jobs", `${kind}.log`), "utf8").trim().split("\n").slice(-3).join(" | ");
    } catch {}
    return err(`${kind} failed: ${j.error}${tail && !j.error?.includes(tail) ? ` (log: ${tail.slice(0, 400)})` : ""}`);
  }
  return ok(`${progressText(j)}. Call ${kind === "deliver" ? "deliver" : kind} again to wait (it goes on in the background).`);
}

async function doCheck(args: Args): Promise<Result> {
  if (args.file !== undefined && args.project === undefined) {
    const f = inWork(String(args.file));
    if (!fs.existsSync(f)) fail(`no file at ${shown(f)}`);
    const fmt = await formatCheck(f);
    const cs = [fmt.check, await loudCheck(f, -14, !!fmt.s.acodec)];
    return ok(`${shown(f)}:\n${checkLines(cs)}`);
  }
  const p = project(args);
  if (!p.render) fail("no render yet: call render (it ends with the checks)");
  const stale = p.render!.rev !== p.rev ? " (from an older rev: render again for the edit as it is now)" : "";
  return ok(`Checks of the last render${stale}:\n${checkLines(p.render!.checks)}`);
}

// ---------------------------------------------------------------- deliver, notes

async function doDeliver(args: Args, isMail: IsMail): Promise<Result> {
  const p = project(args);
  const cur = readJob(p.name, "deliver");
  // a call while it sends: wait for it
  if (cur && (cur.state === "running" || cur.state === "queued") && cur.key === `${p.render?.rev}:${p.render?.at}`) return await waitFor(p.name, "deliver", isMail, delivered);
  if (cur && cur.state === "done" && cur.key === `${p.render?.rev}:${p.render?.at}`) return delivered(p);
  const changes = checkChanges(args.changes);
  const accept = Array.isArray(args.accept) ? args.accept.map(String) : [];
  const why = gate(p, { summary: args.summary, changes, accept }, modelSees());
  if (why) fail(why);
  startJob(p.name, "deliver", `${p.render!.rev}:${p.render!.at}`, { summary: String(args.summary).trim(), changes, title: String(args.title ?? p.title).slice(0, 200) }, true);
  return await waitFor(p.name, "deliver", isMail, delivered);
}

function delivered(p: Project): Result {
  const j = readJob(p.name, "deliver");
  const r = j?.result ?? {};
  return ok(`Delivered as version ${r.version} of [${p.title}](artifact:${r.id}). The user can watch it and leave notes on it; their notes come to you as a .sbnotes.json file (notes reads it).`);
}

async function doNotes(args: Args): Promise<Result> {
  if (!args.file) fail("give file: the .sbnotes.json path from the user's message");
  const { p, text, image } = await loadNotes(String(args.file), Number(args.page) || 1);
  update(p.name, (q) => void (q.notes = p.notes));
  return ok(text, image);
}

void list;
void NAME_RE;
void OPS;
void blackFrozen;
