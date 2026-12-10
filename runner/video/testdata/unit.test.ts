// Unit tests of switchboard_video's pure parts (node --test): ops' checks and their words, time
// mapping through cuts and speed, ASS escaping, part hashing.
import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { test } from "node:test";

const work = fs.mkdtempSync(path.join(os.tmpdir(), "sbv-"));
process.env.SB_WORK_DIR = work;

const { esc, callout, script } = await import("../ass.ts");
const { newProject, place, toSource, toEdit, duration, opRange, removeRange, splitAt } = await import("../project.ts");
const { applyOps } = await import("../ops.ts");
const { anchor, ctxOf, rangeOf, timeOf } = await import("../refs.ts");
const { compilePart, planParts } = await import("../render.ts");
const { build } = await import("../overlays.ts");
const { ribbon, circleMark, arrowMark, rng } = await import("../sketch.ts");
const { UserError } = await import("../media.ts");

function proj(len = 60, fps = 30) {
  const p = newProject("t", "T", "source");
  p.fps = fps;
  p.W = 1920;
  p.H = 1080;
  p.sources = [{ id: "A", kind: "video", file: path.join(work, "a.mp4"), name: "a.mp4", demux: "mov", dur: len, w: 1920, h: 1080, fps, audio: true, notes: [], conform: [] }];
  p.segs = [{ id: "k1", src: "A", a: 0, b: len }];
  p.counters.k = 1;
  return p;
}

const throwsText = async (f: () => Promise<unknown>, re: RegExp) => {
  try {
    await f();
  } catch (e: any) {
    assert.ok(e instanceof UserError, `not a UserError: ${e}`);
    assert.match(e.message, re);
    return;
  }
  assert.fail(`no error, expected ${re}`);
};

test("ops: errors say what to send instead, and a call is all or none", async () => {
  const p = proj();
  await throwsText(() => applyOps(p, [{ op: "cut", from: 2, to: 95.2 }]), /to 95\.2 is past the end \(60\)\. Did you mean 60\?/);
  await throwsText(() => applyOps(p, [{ op: "callout", shape: "circle", box: [0.4, 0.4, 0.2, 0.2], form: 1 }]), /form isn't a field of callout\. Its fields: shape, box/);
  await throwsText(() => applyOps(p, [{ op: "callout", shape: "blob", box: "center" }]), /shape "blob" isn't one of circle, box, arrow/);
  await throwsText(() => applyOps(p, [{ op: "zoom", box: [100, 200, 300, 400], from: 1, to: 2 }]), /fractions of the frame \(0–1\), not pixels/);
  await throwsText(() => applyOps(p, [{ op: "frobnicate" }]), /no op "frobnicate"\. The ops: cut, keep/);
  await throwsText(() => applyOps(p, [{ op: "cut", from: "P003", to: "P004" }]), /no phrase ids yet: call transcript first/);
  await throwsText(() => applyOps(p, [{ op: "text", text: "x", style: "title", at: "N2" }]), /no notes loaded: call notes/);
  const before = JSON.stringify(p);
  const work2 = structuredClone(p);
  await throwsText(() => applyOps(work2, [{ op: "cut", from: 2, to: 3 }, { op: "zoom", from: 1, to: 2 }]), /op 2 \(zoom\).*Nothing was changed/);
  assert.equal(JSON.stringify(p), before);
});

test("ops: cut, keep, trim change the timeline by whole frames", async () => {
  const p = proj(60);
  const r = await applyOps(p, [{ op: "cut", from: 10, to: 12.5 }]);
  assert.match(r.lines[0], /cut 0:10\.0–0:12\.5: 2\.50 s out, now 0:57\.5/);
  assert.equal(duration(place(p)), 57.5);
  await applyOps(p, [{ op: "trim", start: 1, end: 50 }]);
  assert.equal(duration(place(p)), 49);
  await applyOps(p, [{ op: "keep", ranges: [{ from: 20, to: 25 }, { from: 0, to: 5 }] }]);
  assert.equal(duration(place(p)), 10);
  // the stretch that plays first now is the one that was at 20–25 (source 23.5–28.5: 21 s into the trimmed edit, past the 2.5 s cut)
  assert.deepEqual(toSource(place(p), 0).point, { src: "A", t: 23.5 });
  assert.deepEqual(toSource(place(p), 5).point, { src: "A", t: 1 });
});

test("time mapping: edit → source → edit round trips within a frame, through cuts and speed", () => {
  const p = proj(120, 30);
  removeRange(p, 10, 15);
  removeRange(p, 40, 41.5);
  // a sped-up stretch: source 80–90 at 2×
  const i = splitAt(p, 60);
  const j = splitAt(p, 70);
  for (let k = i; k < j; k++) p.segs[k].rate = 2;
  // (the 2× stretch covers 10 s of edit for 20 s of source: cut its second half to keep the source contiguous)
  const pl = place(p);
  for (let t = 0; t < duration(pl) - 0.05; t += 0.37) {
    const pt = toSource(pl, t).point;
    const back = toEdit(pl, pt);
    assert.ok(back !== null && Math.abs(back - t) <= 1 / 30 + 1e-6, `t ${t} → ${JSON.stringify(pt)} → ${back}`);
  }
  // a range's anchors land on the frames of its ends
  const c = ctxOf(p);
  const r: [number, number] = [20, 30];
  const a = anchor(c, r);
  const o = { id: "x", op: "callout", ...a };
  const rr = opRange(c.pl, o)!;
  assert.ok(Math.abs(rr[0] - 20) < 1 / 30 && Math.abs(rr[1] - 30) < 1 / 30, `${rr}`);
  // a range that crosses a cut ends where its end plays
  const a2 = anchor(c, [8, 12]);
  const rr2 = opRange(c.pl, { id: "y", op: "callout", ...a2 })!;
  assert.ok(Math.abs(rr2[0] - 8) < 1 / 30 && Math.abs(rr2[1] - 12) < 1 / 30, `${rr2}`);
});

test("refs: clocks, start/end, at + for", () => {
  const p = proj(100);
  const c = ctxOf(p);
  assert.equal(timeOf(c, "1:02.5", "at"), 62.5);
  assert.equal(timeOf(c, "end", "to"), 100);
  assert.deepEqual(rangeOf(c, { at: 10, for: 2 }), [10, 12]);
  assert.throws(() => timeOf(c, "soon", "at"), /isn't a time\. Give seconds/);
});

test("ops: anchored ops move with the edit; an op on a cut stretch is reported", async () => {
  const p = proj(60);
  await applyOps(p, [{ op: "callout", shape: "circle", box: "center", from: 30, to: 32 }]);
  await applyOps(p, [{ op: "cut", from: 5, to: 10 }]);
  const r = opRange(place(p), p.ops[0])!;
  assert.ok(Math.abs(r[0] - 25) < 0.04 && Math.abs(r[1] - 27) < 0.04, `${r}`);
  const res = await applyOps(p, [{ op: "cut", from: 24, to: 28 }]);
  assert.ok(res.warnings.some((w) => /c1 \(callout\) is on a stretch that was cut/.test(w)), res.warnings.join("|"));
});

test("ASS: what a caption or label says is never read as tags", () => {
  const s = esc("{\\an8}x \\N y {\\b1}");
  assert.ok(!/(^|[^\\])\{/.test(s.replace(/\\\{/g, "")), s);
  assert.ok(!s.includes("\\N"), s);
  assert.ok(!/\\b1/.test(s), s);
});

test("callouts: hand-drawn and stable: the same mark in every frame, an open loop that overshoots", () => {
  const evs1 = callout({ id: "c1", shape: "circle", box: [0.4, 0.4, 0.2, 0.2], start: 1, end: 3 }, 1920, 1080, 30);
  const evs2 = callout({ id: "c1", shape: "circle", box: [0.4, 0.4, 0.2, 0.2], start: 1, end: 3 }, 1920, 1080, 30);
  assert.deepEqual(evs1, evs2);
  // draws on frame by frame (about half a second), then holds
  const ink = evs1.filter((e) => e.layer === 11);
  assert.ok(ink.length >= 15 && ink.length <= 20, `${ink.length} ink events`);
  for (let i = 1; i < ink.length; i++) assert.ok(ink[i].start >= ink[i - 1].end - 1e-9, "events overlap");
  // the loop's end runs past its start (it doesn't close exactly)
  const m = circleMark(800, 400, 300, 200, 10, rng("c1:circle"));
  const pts = m.strokes[0].pts;
  const a0 = Math.atan2(pts[0][1] - 500, pts[0][0] - 950);
  let turned = 0;
  for (let i = 1; i < pts.length; i++) {
    let d = Math.atan2(pts[i][1] - 500, pts[i][0] - 950) - Math.atan2(pts[i - 1][1] - 500, pts[i - 1][0] - 950);
    if (d > Math.PI) d -= 2 * Math.PI;
    if (d < -Math.PI) d += 2 * Math.PI;
    turned += d;
  }
  assert.ok(Math.abs(turned) > 2 * Math.PI * 1.05, `turns ${turned}`);
  void a0;
  assert.ok(ribbon(m.strokes[0], 0.5).startsWith("m "));
  const sc = script(1920, 1080, evs1, 0, 2);
  assert.match(sc, /Dialogue: 11,/);
});

test("callouts: a marker's look: shadowed edge, a label after the stroke lands, two highlighter passes, an arrow short of its target, a glow", () => {
  const evs = callout({ id: "c2", shape: "circle", box: [0.4, 0.4, 0.2, 0.2], label: "Look", start: 1, end: 3 }, 1920, 1080, 30);
  const shadow = evs.filter((e) => e.layer === 10);
  assert.ok(shadow.length > 0 && shadow.every((e) => /\\1c&H000000&\\1a&HA6&/.test(e.text)), "a ~35% dark edge under the ink");
  const lastInk = evs.filter((e) => e.layer === 11).reduce((a, e) => (e.start > a.start ? e : a));
  const label = evs.find((e) => e.layer === 12)!;
  assert.ok(Math.abs(label.start - lastInk.start) < 1e-6, `the label pops in as the stroke lands (${label.start} vs ${lastInk.start})`);
  assert.match(label.text, /\\fscx90\\fscy90\\t\(0,130,\\fscx103\\fscy103\)\\t\(130,220,\\fscx100\\fscy100\)/);
  assert.match(label.text, new RegExp(`\\\\fs${Math.round(1080 * 0.042)}\\b`));
  // a highlighter: two see-through passes, each its own event (darker where they overlap), no shadow
  const hi = callout({ id: "h", shape: "highlight", box: [0.1, 0.5, 0.3, 0.05], start: 1, end: 3 }, 1920, 1080, 30);
  assert.equal(hi.filter((e) => e.layer === 10).length, 0);
  const held = hi.filter((e) => e.layer === 11 && e.end === 3);
  assert.equal(held.length, 2, "two passes held");
  assert.ok(held.every((e) => e.style === "Hi" && /\\1a&H70&/.test(e.text)), "multiplied ink");
  // an arrow stops a few pixels short of what it points at; its head's wings differ
  const r = rng("t");
  const am = arrowMark([400, 700], [1000, 400], 11, r);
  const tip = am.strokes[1].pts[0];
  const short = Math.hypot(1000 - tip[0], 400 - tip[1]);
  assert.ok(short > 4 && short < 20, `short by ${short}`);
  const wl = (s: { pts: number[][] }) => Math.hypot(s.pts[s.pts.length - 1][0] - s.pts[0][0], s.pts[s.pts.length - 1][1] - s.pts[0][1]);
  assert.ok(Math.abs(wl(am.strokes[1]) - wl(am.strokes[2])) > 2, "asymmetric head");
  // its middle bows up
  const mid = am.strokes[0].pts[30];
  assert.ok(mid[1] < (700 + 400) / 2 - 20, `bows up: ${mid[1]}`);
  // glow: a halo of the ink's own colour, white by default
  const gl = callout({ id: "g", shape: "underline", box: [0.1, 0.5, 0.3, 0.05], style: "glow", start: 1, end: 3 }, 1920, 1080, 30);
  assert.ok(gl.filter((e) => e.layer === 10).every((e) => /\\1c&HFFFFFF&\\1a&H90&/.test(e.text)));
  // a spotlight dims ~60%, easing in
  const sp = callout({ id: "s", shape: "spotlight", box: [0.4, 0.3, 0.2, 0.4], start: 1, end: 3 }, 1920, 1080, 30);
  assert.match(sp[0].text, /\\1a&HFF&\\t\(0,450,0\.5,\\1a&H64&\)/);
  // ragged edges: a stroke's outline isn't the same as a smooth one's
  const s0 = { pts: [[0, 0], [500, 0]] as [number, number][], width: 10, rough: 0 };
  assert.notEqual(ribbon({ ...s0, rough: 0.07 }), ribbon(s0));
});

test("parts: an op at 0:19 changes exactly one part's hash", async () => {
  const p = proj(60);
  const keys = () => {
    const pl = place(p);
    const g = build(p, pl, 1920, 1080);
    return planParts(p, pl).map((part) => compilePart(p, part, g, 1920, 1080, false, path.join(work, "g.ass")).key);
  };
  const k1 = keys();
  assert.equal(k1.length, 3);
  await applyOps(p, [{ op: "callout", shape: "box", box: "center", from: 19, to: 19.9 }]);
  const k2 = keys();
  assert.equal(k2.filter((k, i) => k !== k1[i]).length, 1, `${k1} → ${k2}`);
  // and a cut in the first part leaves the third part's picture as it was (its frames moved, not changed)
  await applyOps(p, [{ op: "cut", from: 2, to: 3 }]);
  const k3 = keys();
  assert.ok(k3.includes(k2[2]), "the last part was made again");
});

test("listen-back: the same word as two decodes spell it", async () => {
  const { sameWord } = await import("../speech.ts");
  for (const [x, y] of [["discussions", "discussion"], ["organizers", "organizer"], ["wikimedia", "wikimedia"], ["namaskar", "namaskaar"], ["shared", "share"]]) assert.ok(sameWord(x, y), `${x} ~ ${y}`);
  for (const [x, y] of [["this", "that"], ["to", "too"], ["know", "now"], ["the", "they"], ["strategy", "strategic"], ["event", "evening"]]) assert.ok(!sameWord(x, y), `${x} !~ ${y}`);
});

test("highlighters: a marker's ink is multiplied onto the picture, a glow's screened, each from its own script", async () => {
  const p = proj(20);
  await applyOps(p, [
    { op: "callout", shape: "highlight", box: [0.1, 0.5, 0.3, 0.05], from: 2, to: 4 },
    { op: "callout", shape: "highlight", box: [0.1, 0.6, 0.3, 0.05], style: "glow", from: 3, to: 5 },
    { op: "callout", shape: "circle", box: "center", from: 2, to: 4 },
  ]);
  const pl = place(p);
  const g = build(p, pl, 1920, 1080);
  const c = compilePart(p, planParts(p, pl)[0], g, 1920, 1080, false, path.join(work, "g.ass"));
  const fc = c.args[c.args.indexOf("-filter_complex") + 1];
  assert.match(fc, /color=c=white.*ass=filename=[^:]*g\.hi\.ass:.*blend=all_mode=multiply/);
  assert.match(fc, /color=c=black.*ass=filename=[^:]*g\.lit\.ass:.*blend=all_mode=screen/);
  assert.ok(fc.indexOf("blend=all_mode=screen") < fc.indexOf("ass=filename=" + path.join(work, "g.ass")), "highlighters under the other marks");
  assert.ok(c.hi && /\nDialogue: 11,.*,Hi,/.test(c.hi) && !/,Shape,/.test(c.hi));
  assert.ok(c.lit && /,Lit,/.test(c.lit));
  assert.ok(c.ass && !/,Hi,|,Lit,/.test(c.ass) && /,Shape,/.test(c.ass));
});

test("speech: words moved off silences onto the side their sound is on; uncovered speech found", async () => {
  const { fixWords, uncovered, silences, buildPhrases } = await import("../speech.ts");
  // an envelope: speech 1.0–2.0 s and 3.0–4.5 s, room tone elsewhere (10 ms frames)
  const env = new Float32Array(600).fill(-60);
  for (let i = 100; i < 200; i++) env[i] = -30;
  for (let i = 300; i < 450; i++) env[i] = -30;
  const E = { env, floor: -60, speech: -30 };
  const sil = silences(E);
  assert.deepEqual(sil.map(([a, b]) => [a, b]), [[0, 1], [2, 3], [4.5, 6]]);
  // whisper ran "two" on into the pause, and started "three" inside it
  const w = fixWords([{ w: "one", s: 1.0, e: 1.4 }, { w: "two", s: 1.5, e: 2.6 }, { w: "three", s: 2.3, e: 3.4 }], sil);
  assert.deepEqual(w.map((x) => [x.w, x.s, x.e]), [["one", 1, 1.4], ["two", 1.5, 2], ["three", 3, 3.4]]);
  // speech at 3.4–4.5 has no word: found (a phrase said twice comes out once)
  assert.deepEqual(uncovered(E, w).map(([a, b]) => [a, Math.round(b * 100) / 100]), [[3.45, 4.5]]);
  // phrases split at the pause; a retake flagged
  const ws = [["I", 1.0], ["wanted", 1.2], ["to", 1.5], ["share", 1.7], ["this", 1.9]].map(([x, s]) => ({ w: x as string, s: s as number, e: (s as number) + 0.15 }))
    .concat([["I", 3.0], ["wanted", 3.2], ["to", 3.5], ["share", 3.7], ["this", 3.9], ["brief.", 4.2]].map(([x, s]) => ({ w: x as string, s: s as number, e: (s as number) + 0.15 })));
  const ph = buildPhrases(ws, E);
  assert.equal(ph.length, 2);
  assert.ok(ph[0].flags.includes("retake->1"), JSON.stringify(ph[0].flags));
  assert.ok(ph[1].flags.includes("retake-of 0"));
});

test("tracking: an expression that is the track's straight lines, holding its ends", async () => {
  const { trackExpr, trackAt } = await import("../track.ts");
  const keys = [{ t: 0, v: 0.2 }, { t: 1, v: 0.4 }, { t: 2, v: 0.4 }];
  const e = trackExpr(keys);
  const at = (t: number) => Function("t", `const lt=(a,b)=>a<b?1:0; const iff=(c,a,b)=>c?a:b; return ${e.replace(/if\(/g, "iff(")}`)(t);
  for (const [t, v] of [[-1, 0.2], [0.5, 0.3], [1.5, 0.4], [3, 0.4]]) assert.ok(Math.abs(at(t) - v) < 1e-6, `${t}: ${at(t)}`);
  assert.deepEqual(trackAt([{ t: 0, x: 0, y: 0 }, { t: 2, x: 1, y: 0.5 }], 1), { x: 0.5, y: 0.25 });
});

test("ops: move, speed, freeze change the timeline as they say; transitions sit on a cut", async () => {
  const p = proj(30);
  await applyOps(p, [{ op: "cut", from: 10, to: 12 }]);
  await applyOps(p, [{ op: "move", from: 20, to: 25, before: "start" }]);
  let pl = place(p);
  assert.equal(pl[0].a, 22);
  assert.equal(Math.round(duration(pl) * 30), 28 * 30);
  await applyOps(p, [{ op: "speed", from: 0, to: 4, rate: 2 }]);
  pl = place(p);
  assert.equal(Math.round(duration(pl) * 30), 26 * 30);
  await throwsText(() => applyOps(p, [{ op: "transition", at: 7.3, kind: "dissolve" }]), /isn't at a cut/);
  const cut = place(p)[1].t0;
  await applyOps(p, [{ op: "transition", at: cut + 0.1, kind: "dip-black" }]);
  const g = build(p, place(p), 1920, 1080);
  assert.ok(g.evs.filter((e) => e.layer === 90).length >= 10, "a dip is drawn frame by frame");
  await throwsText(() => applyOps(p, [{ op: "repair", from: 3, to: 4 }]), /at most 0\.5 s/);
  await throwsText(() => applyOps(p, [{ op: "speed", from: 1, to: 2, rate: 20 }]), /rate must be a number from 0\.25 to 8/);
});

test("speech: whisper's word order kept; a second listen's overlap with its neighbours dropped; false starts over phrase runs", async () => {
  const { ordered, spliceIn, buildPhrases } = await import("../speech.ts");
  const W = (x: [string, number, number][]) => x.map(([w, s, e]) => ({ w, s, e }));
  // "threads" timed a second early: kept after "the", its time moved forward
  const o = ordered(W([["the", 37.6, 37.9], ["event", 37.9, 38.2], ["was", 38.2, 38.5], ["the", 39.0, 39.1], ["threads", 38.3, 39.0]]));
  assert.deepEqual(o.map((w) => w.w), ["the", "event", "was", "the", "threads"]);
  assert.ok(o.every((w, i) => !i || w.s >= o[i - 1].s));
  // the relisten of "conversations" heard "and the streams" again
  const words = W([["and", 39.0, 39.4], ["the", 39.4, 39.8], ["streams", 39.8, 40.5], ["conversations", 40.5, 42.3], ["were", 42.3, 42.6]]);
  const nw = W([["the", 39.5, 39.7], ["streams", 39.9, 40.4], ["of", 40.6, 40.8], ["conversations", 40.8, 41.4]]);
  assert.deepEqual(spliceIn(words, 3, 4, nw).map((w) => w.w), ["and", "the", "streams", "of", "conversations", "were"]);
  // ... with the first decode's times bunched up (1.4 s off), and after one misheard word
  const nw2 = W([["and", 40.42, 40.6], ["the", 40.6, 40.79], ["streams", 40.79, 41.25], ["of", 41.56, 41.78], ["conversations", 41.78, 42.33]]);
  assert.deepEqual(spliceIn(words, 3, 4, nw2).map((w) => w.w), ["and", "the", "streams", "of", "conversations", "were"]);
  const ws2 = W([["it,", 20.98, 21.32], ["months", 21.32, 21.83], ["of", 21.83, 22.0], ["discussions,", 22.0, 23.3], ["a", 23.89, 24.0]]);
  const nw3 = W([["with", 21.9, 22.16], ["months", 22.16, 22.39], ["of", 22.93, 23.06], ["discussions", 23.06, 23.31]]);
  assert.deepEqual(spliceIn(ws2, 3, 4, nw3).map((w) => w.w), ["it,", "months", "of", "discussions", "a"]);
  // a quick restart (a second after the false start) keeps its words when spliced as a restart
  const fs4 = W([["I", 0.6, 0.7], ["wanted", 0.7, 0.95], ["to", 1.3, 1.5], ["share", 1.5, 1.7]]);
  const re4 = W([["I", 2.9, 3.0], ["wanted", 3.0, 3.2], ["to", 3.2, 3.3], ["share", 3.3, 3.5], ["this", 3.5, 3.7], ["brief", 3.7, 4.0]]);
  assert.deepEqual(spliceIn(fs4, 4, 4, re4, false).map((w) => w.w), ["I", "wanted", "to", "share", "I", "wanted", "to", "share", "this", "brief"]);
  // a word really said twice stays ("really really"): one word only counts when it's close in time
  const ws3 = W([["I", 89.1, 89.2], ["really", 89.2, 89.5], ["look", 91.5, 91.8]]);
  assert.deepEqual(spliceIn(ws3, 2, 2, W([["really", 90.9, 91.2]])).map((w) => w.w), ["I", "really", "really", "look"]);
  // a false start over two phrases (split at a pause) before the full take
  const env = new Float32Array(2000).fill(-30);
  for (const [a, b] of [[95, 130], [300, 420], [598, 610]]) for (let i = a; i < b; i++) env[i] = -60;
  const E = { env, floor: -60, speech: -30 };
  const ws = W([["I", 0.6, 0.7], ["wanted", 0.7, 0.95], ["to", 1.3, 1.5], ["share", 1.5, 2.9],
    ["I", 4.3, 4.4], ["wanted", 4.4, 4.6], ["to", 4.6, 4.7], ["share", 4.7, 4.9], ["this", 4.9, 5.1], ["brief", 5.1, 5.4], ["video.", 5.4, 5.9]]);
  const ph = buildPhrases(ws, E);
  assert.equal(ph.length, 3, JSON.stringify(ph.map((p) => p.text)));
  assert.ok(ph[0].flags.includes("retake->2") && ph[1].flags.includes("retake->2"), JSON.stringify(ph.map((p) => p.flags)));
  assert.ok(!ph[2].flags.some((f) => f.startsWith("retake->")));
});
