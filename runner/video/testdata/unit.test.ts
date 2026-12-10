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
const { cameraFilter, cameraPath, curve, easeFor, pushFilter, windowAt, EASE_MIN } = await import("../camera.ts");
const { ribbon, circleMark, arrowMark, keepIn, rng } = await import("../sketch.ts");
const { roomIn, roomOf, busyIn, parsePgm, GRID_W } = await import("../room.ts");
const { audioCtx } = await import("../speech.ts");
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
  // (applyOps works on what it is given: the caller, tool.ts, hands it a copy and saves only on success; what must hold here is that the failure is reported as whole)
  // off-frame times and NTSC rates: speed finds its stretch, a part's length is whole frames
  const q = proj(60, 30000 / 1001);
  const r = await applyOps(q, [{ op: "speed", from: 1.01, to: 3.01, rate: 2 }]);
  assert.match(r.lines[0], /speed|2/);
  assert.ok(Math.abs(duration(place(q)) - 59) < 0.05, `now ${duration(place(q))}`);
  // a box at the frame's very edge is moved in, a crop to a speck is refused, a forced punch-in stops at 4×
  const e = proj();
  await applyOps(e, [{ op: "blur", box: [1, 1, 0.2, 0.2], from: 1, to: 2 }]);
  assert.deepEqual(e.ops[0].box, [0.8, 0.8, 0.2, 0.2]);
  await throwsText(() => applyOps(e, [{ op: "crop", box: [0.5, 0.5, 0.005, 0.005] }]), /at least an eighth/);
  await applyOps(e, [{ op: "zoom", box: [0.5, 0.5, 0.005, 0.005], force: true, from: 3, to: 5 }]);
  assert.equal(e.ops.find((o) => o.op === "zoom")!.scale, 4);
  await throwsText(() => applyOps(e, [{ op: "captions", mode: "file", lang: "english" }]), /language code/);
  await throwsText(() => applyOps(e, [{ op: "keep", ranges: [null] }]), /isn't a stretch/);
  // a title card given a colour is a card of that colour
  await applyOps(e, [{ op: "title-card", text: "Part two", color: "#102030", at: 20 }]);
  assert.deepEqual([e.sources.at(-1)!.card!.background, e.sources.at(-1)!.card!.color], ["color", "#102030"]);
  // set: a forced punch-in stays forced; what can't be made again in place says to replace it
  const zid = e.ops.find((o) => o.op === "zoom")!.id;
  // (a zoom's moves are as long as they are far unless given; a given ease under 0.35 s is a jerk: raised, and said)
  assert.deepEqual([e.ops.find((o) => o.id === zid)!.ease, e.ops.find((o) => o.id === zid)!.eased], [1.5, undefined]);
  const jerk = await applyOps(e, [{ op: "set", id: zid, ease: 0.2 }]);
  assert.deepEqual([e.ops.find((o) => o.id === zid)!.scale, e.ops.find((o) => o.id === zid)!.ease, e.ops.find((o) => o.id === zid)!.eased], [4, 0.35, true]);
  assert.match(jerk.warnings.join(" "), /ease 0\.2 s is a jerk: it is 0\.35 s/);
  await applyOps(e, [{ op: "set", id: zid, blur: true }]);
  assert.deepEqual([e.ops.find((o) => o.id === zid)!.ease, e.ops.find((o) => o.id === zid)!.eased], [0.35, true], "a given ease is kept by a later set");
  // a new box frames a zoom again (scale and centre from it), and what set says is under the op's own id
  await applyOps(e, [{ op: "zoom", box: [0.2, 0.1, 0.48, 0.8], from: 30, to: 33 }]);
  const z2 = e.ops.filter((o) => o.op === "zoom").at(-1)!;
  assert.equal(z2.scale, 1.05);
  assert.deepEqual([z2.ease, z2.eased], [0.398, undefined]);
  const said = await applyOps(e, [{ op: "set", id: z2.id, box: [0.4, 0.2, 0.25, 0.5] }]);
  const z2now = e.ops.find((o) => o.id === z2.id)!;
  assert.ok(z2now.scale! > 1.2, `scale ${z2now.scale}`); // (1.4 asked, this source sharp to 1.3)
  assert.deepEqual(z2now.center, [0.525, 0.45]);
  assert.equal(z2now.eased, undefined, "a default ease became a given one through set");
  assert.match(said.lines[0], new RegExp(`^${z2.id} changed \\(box\\): ${z2.id} zoom 1\\.\\d+×`));
  assert.equal(e.ops.filter((o) => o.op === "zoom").length, 2);
  await applyOps(e, [{ op: "crop", box: [0.25, 0.25, 0.5, 0.5], from: 10, to: 12 }]);
  const cid = e.ops.find((o) => o.crop)!.id;
  await throwsText(() => applyOps(e, [{ op: "set", id: cid, ease: 0.3 }]), /can't be changed in place: remove it/);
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
  // (the mark's own last state: the tie's events come after it)
  const landed = evs.filter((e) => e.layer === 11 && e.end === 3).reduce((a, e) => (e.start < a.start ? e : a));
  void lastInk;
  // the label: a soft shadow, a strip of tape and the words, one place, one tilt, one pop, just after the stroke lands
  const [shade, tapeEv, words] = [12, 13, 14].map((l) => evs.find((e) => e.layer === l)!);
  assert.ok(words.start > landed.start && words.start - landed.start < 0.12, `the label pops in once the stroke has landed (${words.start} vs ${landed.start})`);
  for (const e of [shade, tapeEv, words]) assert.match(e.text, /\\fscx88\\fscy88\\t\(0,126,0\.5,\\fscx103\\fscy103\)\\t\(126,210,1\.7,\\fscx100\.9\\fscy100\.9\)\\t\(210,300,0\.6,\\fscx100\\fscy100\)/); // (every leg eased)
  const frz = (e: { text: string }) => /\\frz(-?[\d.]+)/.exec(e.text)![1];
  assert.ok(frz(shade) === frz(tapeEv) && frz(tapeEv) === frz(words) && Math.abs(Number(frz(words))) <= 2.5, "one slight tilt");
  const posOf = (e: { text: string }) => /\\pos\((-?[\d.]+),(-?[\d.]+)\)/.exec(e.text)!.slice(1, 3).map(Number);
  assert.deepEqual(posOf(tapeEv).map(Math.round), [posOf(words)[0], posOf(words)[1] - Math.round(1080 * 0.042) * 0.02].map(Math.round));
  assert.match(shade.text, /\\1c&H000000&\\1a&H8C&\\bord0\\shad0\\blur5/, "a soft shadow, not a hard edge");
  assert.match(tapeEv.text, /\\blur1\.1.*\\p4\}m /, "the tape is drawn (rounded, its edge softened), not a box border");
  assert.match(script(1920, 1080, evs), /Style: Sticker,Comfortaa,\d+,[^,]+,[^,]+,[^,]+,[^,]+,1,0,0,0,100,100,0,0,1,0,0,/, "the words' style has no box");
  assert.match(words.text, new RegExp(`\\\\fs${Math.round(1080 * 0.042)}\\b`));
  // tied to the stroke: a short stroke from the mark to the tape, drawn once the mark has landed, starting near the loop
  const tieEvs = evs.filter((e) => e.layer === 11 && e.start >= landed.start - 1e-9 && e !== landed);
  assert.ok(tieEvs.length >= 2, "the tie draws on, then holds");
  const ptsOf = (e: { text: string }) => [...e.text.matchAll(/(-?\d+) (-?\d+)/g)].map((q) => [Number(q[1]) / 8, Number(q[2]) / 8]);
  const loop = ptsOf(landed);
  const tiePts = ptsOf(tieEvs[tieEvs.length - 1]);
  const dist = (a: number[], b: number[]) => Math.hypot(a[0] - b[0], a[1] - b[1]);
  const nearLoop = Math.min(...tiePts.map((t) => Math.min(...loop.map((q) => dist(t, q)))));
  const [lx, ly] = posOf(tapeEv);
  const nearTape = Math.min(...tiePts.map((t) => Math.max(Math.abs(t[0] - lx) - 80, Math.abs(t[1] - ly) - 32, 0)));
  assert.ok(nearLoop < 14 && nearTape < 6, `the tie runs from the loop (${nearLoop.toFixed(1)} px) to the tape (${nearTape.toFixed(1)} px)`);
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

test("refs: phrases with for run from where the phrase starts, that long", async () => {
  const { speechFile } = await import("../transcript.ts");
  const p = proj();
  p.sources[0].speech = "done";
  const f = speechFile(p, p.sources[0]);
  fs.mkdirSync(path.dirname(f), { recursive: true });
  const words = [{ w: "WikiMeet", s: 10, e: 10.5 }, { w: "India", s: 10.5, e: 10.8 }];
  fs.writeFileSync(f, JSON.stringify({ lang: "en", model: "t", secs: 1, dur: 60, words, phrases: [{ s: 10, e: 10.8, text: "WikiMeet India", words, flags: [] }], floor: -60, speech: -30 }));
  const c = ctxOf(p);
  const [a, b] = rangeOf(c, { phrases: "P001.w2" });
  assert.ok(b - a < 0.6, `the word alone: ${a}–${b}`);
  const [a2, b2] = rangeOf(c, { phrases: "P001.w2", for: 2.6 });
  assert.ok(Math.abs(a2 - a) < 1e-6 && Math.abs(b2 - a2 - 2.6) < 0.05, `with for: ${a2}–${b2}`);
  await throwsText(async () => rangeOf(c, { phrases: "P001", for: 0 }), /for must be/);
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

// ---------------------------------------------------------------- marks fitted to their target

/** A plain grey frame with blocks of "words" (noise) at the given boxes (x, y, w, h px). */
function frameWith(w: number, h: number, blocks: number[][], ground = 235) {
  const g = new Uint8Array(w * h).fill(ground);
  const r = rng("frame");
  for (const [bx, by, bw, bh] of blocks) for (let y = by; y < by + bh; y++) for (let x = bx; x < bx + bw; x++) g[y * w + x] = r() < 0.5 ? 30 : ground;
  return { g, w, h };
}
const inkOf = (evs: { layer: number; end: number; start: number; text: string }[], end: number) => {
  const held = evs.filter((e) => e.layer === 11 && e.end === end).reduce((a, e) => (e.start < a.start ? e : a));
  return [...held.text.matchAll(/(-?\d+) (-?\d+)/g)].map((q) => [Number(q[1]) / 8, Number(q[2]) / 8]);
};

test("room: what is in a loose box, the plain ground round it; a photo has none", () => {
  // a number (318..482 × 186..222) with a label 18 px over it and a line 10 px under it, as on a dashboard
  const f = frameWith(1920, 1080, [[318, 186, 164, 36], [318, 156, 66, 12], [318, 232, 166, 13]]);
  const room = roomIn(f, [0.166, 0.167, 0.091, 0.044])!; // (the model's box: 319..493 × 180..228)
  assert.deepEqual([room.box[0] * 1920, room.box[1] * 1080, room.box[2] * 1920, room.box[3] * 1080].map(Math.round), [319, 186, 163, 36]);
  assert.equal(Math.round(room.clear[0]! * 1080), 18);
  assert.equal(Math.round(room.clear[2]! * 1080), 10);
  assert.equal(room.clear[1], null, "plain as far as was looked: no limit");
  // noise everywhere: not on plain ground
  assert.equal(roomIn(frameWith(640, 360, [[0, 0, 640, 360]]), [0.3, 0.3, 0.3, 0.3]), null);
  // the busy cells: the words' are, the ground's aren't
  const grid = roomOf(f, null).grid!;
  assert.equal(grid.length % GRID_W, 0);
  assert.ok(busyIn(grid, [318 / 1920, 186 / 1080, 482 / 1920, 222 / 1080]) > 0.9);
  assert.equal(busyIn(grid, [0.5, 0.5, 0.7, 0.7]), 0);
  assert.equal(busyIn("garbage", [0, 0, 1, 1]), 0);
  // a PGM's bytes
  const pgm = parsePgm(Buffer.concat([Buffer.from("P5\n3 2\n255\n"), Buffer.from([1, 2, 3, 4, 5, 200])]))!;
  assert.deepEqual([pgm.w, pgm.h, pgm.g[5]], [3, 2, 200]);
  assert.equal(parsePgm(Buffer.from("P6\n1 1\n255\nabc")), null);
});

test("callouts: a circle round words fits them: never through them, never through what is over or under them", () => {
  const f = frameWith(1920, 1080, [[318, 186, 164, 36], [318, 156, 66, 12], [318, 232, 166, 13]]);
  const box = [0.166, 0.167, 0.091, 0.044];
  for (const id of ["a", "b", "c", "d", "e", "f", "g", "h"]) {
    const evs = callout({ id, shape: "circle", box, room: roomOf(f, box), start: 1, end: 3 }, 1920, 1080, 30);
    const ink = inkOf(evs, 3);
    // the ink's outline: outside the number, under the label's lower edge (168), over the next line (232)
    assert.ok(!ink.some((p) => p[0] > 319 && p[0] < 482 && p[1] > 186 && p[1] < 222), `${id}: the loop runs through the number`);
    const top = Math.min(...ink.map((p) => p[1]));
    const bottom = Math.max(...ink.map((p) => p[1]));
    assert.ok(top > 168 && bottom < 232, `${id}: the loop reaches ${top.toFixed(1)}..${bottom.toFixed(1)}, past 168..232`);
    assert.ok(Math.min(...ink.map((p) => p[0])) < 319 && Math.max(...ink.map((p) => p[0])) > 482, `${id}: it goes round`);
  }
  // with no measure: a box much wider than tall is still gone round, not through (its line outside the box)
  for (const [w, h] of [[400, 60], [300, 40], [60, 300], [800, 90]]) {
    for (const seed of ["1", "2", "3", "4", "5", "6"]) {
      const m = circleMark(500, 400, w, h, 10, rng(seed));
      // (the box's very corners are let go: letters don't fill them)
      const c = Math.min(w, h) * 0.25;
      const inX = (p: number[], d: number) => p[0] > 500 + d && p[0] < 500 + w - d;
      const inY = (p: number[], d: number) => p[1] > 400 + d && p[1] < 400 + h - d;
      assert.ok(!m.strokes[0].pts.some((p) => (inX(p, c) && inY(p, -5)) || (inX(p, -5) && inY(p, c))), `${w}×${h} ${seed}: through the box`);
      // and stays close: within 4 line widths and a third of the short side
      const far = Math.max(...m.strokes[0].pts.map((p) => Math.max(500 - p[0], p[0] - 500 - w, 400 - p[1], p[1] - 400 - h)));
      assert.ok(far < 10 * 3.6 * 1.5 + 10, `${w}×${h} ${seed}: ${far.toFixed(0)} px away`);
    }
  }
});

test("callouts: strokes stay inside the frame's safe margin; a label stays off its mark and what it marks", () => {
  // a face at the top of the frame: the loop flattens under the edge instead of being cut off
  for (const id of ["a", "b", "c", "d", "e"]) {
    const evs = callout({ id, shape: "circle", box: [0.345, 0.02, 0.21, 0.55], label: "The host", start: 1, end: 3 }, 1920, 1080, 30);
    const ink = inkOf(evs, 3);
    assert.ok(Math.min(...ink.map((p) => p[1])) >= 1080 * 0.02 - 1, `${id}: the loop's top is at ${Math.min(...ink.map((p) => p[1])).toFixed(1)}`);
    const [lx, ly] = /\\pos\((-?[\d.]+),(-?[\d.]+)\)/.exec(evs.find((e) => e.layer === 13)!.text)!.slice(1, 3).map(Number);
    assert.ok(lx > 96 && lx < 1824 && ly > 30 && ly < 1050, `${id}: the label is in the frame`);
    assert.ok(!(lx > 0.345 * 1920 && lx < 0.555 * 1920 && ly > 0.02 * 1080 && ly < 0.57 * 1080), `${id}: the label is on the face`);
  }
  const m = keepIn(circleMark(100, 10, 300, 200, 10, rng("k")), [250, 110], [20, 20, 1900, 1060]);
  assert.ok(m.strokes[0].pts.every((p) => p[0] >= 26 - 1e-6 && p[1] >= 26 - 1e-6));
  // an arrow whose tail is given off the frame starts inside it
  const ar = inkOf(callout({ id: "ar", shape: "arrow", tip: [0.5, 0.5], tail: [1.4, -0.3], start: 1, end: 3 }, 1920, 1080, 30), 3);
  assert.ok(ar.every((p) => p[0] < 1920 - 12 && p[1] > 12), "the arrow is in the frame");
});

test("callouts: a mark that follows moves with its track, its animations kept", () => {
  const track = [0, 0.5, 1, 1.5, 2].map((t) => ({ t: 1 + t, x: 0.5 + t * 0.1, y: 0.5 }));
  const evs = callout({ id: "f", shape: "circle", box: [0.4, 0.4, 0.2, 0.2], label: "It", track, start: 1, end: 3 }, 1920, 1080, 30);
  const tapeEvs = evs.filter((e) => e.layer === 13).sort((a, b) => a.start - b.start);
  assert.ok(tapeEvs.length >= 2, "cut at the track's keys");
  for (let i = 1; i < tapeEvs.length; i++) assert.ok(Math.abs(tapeEvs[i].start - tapeEvs[i - 1].end) < 1e-9, "no gap between its pieces");
  const last = tapeEvs[tapeEvs.length - 1];
  const mv = /\\move\((-?[\d.]+),(-?[\d.]+),(-?[\d.]+),(-?[\d.]+)\)/.exec(last.text)!.slice(1).map(Number);
  assert.ok(Math.abs(mv[2] - mv[0] - (3 - last.start) * 0.1 * 1920) < 1.5 && mv[1] === mv[3], `slides with the track: ${mv}`);
  assert.ok(!/\\fscx88/.test(last.text) || /\\t\(-\d+,-\d+,/.test(last.text), "its pop is over, not played again");
  assert.match(last.text, /\\fad\(0,180\)/);
  // no track: nothing moves
  assert.ok(!callout({ id: "f", shape: "circle", box: [0.4, 0.4, 0.2, 0.2], start: 1, end: 3 }, 1920, 1080, 30).some((e) => /\\move/.test(e.text)));
});

test("speech: a short piece's audio window is its own size with quiet after it; a long one's is the full window", () => {
  assert.equal(audioCtx(4), 640);
  assert.equal(audioCtx(10), 800);
  assert.equal(audioCtx(24), 0);
  assert.equal(audioCtx(28), 0);
});

test("tracking: a thing that doesn't move stays where it is, among look-alikes", async (t) => {
  const { follow } = await import("../track.ts");
  const { spawnSync } = await import("node:child_process");
  // lines of the same "text" every 28 px, standing still for a second
  const f = path.join(work, "lines.mp4");
  const made = spawnSync("ffmpeg", ["-v", "error", "-y", "-f", "lavfi", "-i", "color=c=black:s=640x360:r=15:d=1,format=gray,geq=lum='128+100*sin(X*0.45)*lt(mod(Y\\,28)\\,12)'", "-c:v", "libx264", "-pix_fmt", "yuv420p", f]);
  if (made.status !== 0) return t.skip("no ffmpeg here");
  const src: any = { id: "L", kind: "video", file: f, demux: "mov", dur: 1, w: 640, h: 360, fps: 15 };
  const tr = await follow(src, f, "mov", 0, 1, [0.3, 0.46, 0.3, 0.05]);
  assert.equal(tr.lostAt, null);
  assert.ok(tr.keys.length >= 3);
  // (its first key is the box's centre, to within a pixel of the 320-px picture it is followed in)
  assert.ok(Math.abs(tr.keys[0].x - 0.45) < 0.004 && Math.abs(tr.keys[0].y - 0.485) < 0.006, `starts at ${tr.keys[0].x}, ${tr.keys[0].y}`);
  for (const k of tr.keys) assert.ok(Math.abs(k.x - tr.keys[0].x) < 0.004 && Math.abs(k.y - tr.keys[0].y) < 0.004, `moved to ${k.x}, ${k.y} at ${k.t} (from ${tr.keys[0].x}, ${tr.keys[0].y})`);
});

test("the tool: an edit that fails changes nothing on disk; calls on one project take turns; set, shift, replace, ids, six eased zooms", async () => {
  const { video } = await import("../tool.ts");
  const { save, load } = await import("../project.ts");
  const { applyReplace } = await import("../transcript.ts");
  const { bornOf, alive } = await import("../jobs.ts");
  const p = proj();
  p.name = "turns";
  save(p);
  const text = (r: any) => String(r.content?.[0]?.text ?? r.text ?? JSON.stringify(r));
  // all or none, on disk: the first op is good, the second fails, and nothing of the call is kept
  const bad = await video({ action: "edit", project: "turns", ops: [{ op: "cut", from: 2, to: 3 }, { op: "zoom", from: 1, to: 2 }] });
  assert.ok(bad.isError, text(bad));
  assert.match(text(bad), /Nothing was changed/);
  assert.equal(load("turns").segs.length, 1);
  assert.equal(load("turns").ops.length, 0);
  // two calls sent at once: both land (the second works on what the first saved, not on what was there before)
  const both = await Promise.all([
    video({ action: "edit", project: "turns", ops: [{ op: "blur", box: [0.1, 0.1, 0.2, 0.2], from: 1, to: 2 }] }),
    video({ action: "edit", project: "turns", ops: [{ op: "text", text: "Hello", style: "title", at: 5, for: 2 }] }),
  ]);
  assert.ok(!both[0].isError && !both[1].isError, text(both[0]) + text(both[1]));
  assert.deepEqual(load("turns").ops.map((o: any) => o.op).sort(), ["blur", "text"]);

  // set still makes again what it can: a blur, a text, a callout (its measured room and all), a logo; not a transition
  const q = proj();
  fs.writeFileSync(path.join(work, "logo.png"), Buffer.from("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg==", "base64"));
  await applyOps(q, [
    { op: "blur", box: [0.1, 0.1, 0.2, 0.2], from: 1, to: 2 },
    { op: "text", text: "Hello", style: "title", at: 5, for: 2 },
    { op: "callout", shape: "circle", box: [0.4, 0.4, 0.2, 0.2], from: 8, to: 10, label: "This" },
  ]);
  const id = (op: string) => q.ops.find((o: any) => o.op === op)!.id;
  (q.ops.find((o: any) => o.op === "callout") as any).room = { box: [0.42, 0.42, 0.16, 0.16] };
  await applyOps(q, [{ op: "set", id: id("blur"), box: [0.5, 0.5, 0.2, 0.2] }, { op: "set", id: id("text"), text: "Hello there" }, { op: "set", id: id("callout"), label: "That" }]);
  assert.deepEqual(q.ops.find((o: any) => o.op === "blur")!.box, [0.5, 0.5, 0.2, 0.2]);
  assert.equal(q.ops.find((o: any) => o.op === "text")!.text, "Hello there");
  assert.equal(q.ops.find((o: any) => o.op === "callout")!.label, "That");
  // shift moves a timed op; a transition stays on its cut
  await applyOps(q, [{ op: "shift", id: id("blur"), by: 0.5 }]);
  assert.deepEqual(opRange(place(q), q.ops.find((o: any) => o.op === "blur")!)!.map((x: number) => Math.round(x * 10) / 10), [1.5, 2.5]);
  await applyOps(q, [{ op: "cut", from: 20, to: 22 }, { op: "transition", at: 20 }]);
  const tr = q.ops.find((o: any) => o.op === "transition")!;
  assert.equal(tr.for, 0.3);
  await throwsText(() => applyOps(q, [{ op: "shift", id: tr.id, by: 1 }]), /is a transition: it sits on its cut/);
  await throwsText(() => applyOps(q, [{ op: "set", id: tr.id, kind: "dip-black" }]), /can't be changed in place/);

  // a replacement is put in as written ("$&" and "$1" are words, not patterns)
  const r = proj();
  await applyOps(r, [{ op: "caption-replace", find: "cash", replace: "$& money $1" }]);
  assert.equal(applyReplace(r, "the cash here"), "the $& money $1 here");

  // source ids past Z: S27, S28 …, never a symbol
  const s = proj();
  for (let i = 0; i < 26; i++) s.sources.push({ ...s.sources[0], id: String.fromCharCode(66 + i > 90 ? 65 : 66 + i) + (i === 25 ? "A" : "") });
  await applyOps(s, [{ op: "title-card", text: "x", at: 1 }]); // (a card's id is its own: T1)
  assert.ok(s.sources.every((x: any) => /^[A-Za-z0-9-]+$/.test(x.id)), s.sources.map((x: any) => x.id).join(" "));

  // six eased punch-ins in one part, a second apart: one move in, a glide to each next, one move out,
  // each with its own ease in the filter (no st() variables to run out of)
  const z = proj(20);
  await applyOps(z, Array.from({ length: 6 }, (_, i) => ({ op: "zoom", box: [0.1 + 0.08 * i, 0.3, 0.4, 0.4], from: 1 + i * 3, to: 3 + i * 3, ease: 0.4 })));
  const pl = place(z);
  const part = planParts(z, pl)[0];
  const c = compilePart(z, part, build(z, pl, 1920, 1080), 1920, 1080, false, "/tmp/x.ass");
  const graph = c.args[c.args.indexOf("-filter_complex") + 1] ?? c.args.join(" ");
  assert.ok(!/\bst\(|\bld\(/.test(graph), "the ease uses st()/ld() variables");
  assert.ok(!/scale=w='2\*trunc/.test(graph), "a zoom in whole pixels");
  const x0 = /perspective=x0='([^']+)'/.exec(graph)![1];
  assert.ok(x0.includes("clip((in-31)/12,0,1)"), "no move in at 1 s");
  for (let i = 0; i < 5; i++) assert.ok(x0.includes(`clip((in-${(3.5 + i * 3 - 0.2) * 30 + 1})/12,0,1)`), `no glide after zoom ${i + 1}`);
  assert.ok(x0.includes(`clip((in-${(18 - 0.4) * 30 + 1})/12,0,1)`), "no move out");
  assert.equal(x0.match(/clip\(/g)!.length, 7);
  assert.match(graph, /:enable='between\(n,30,539\)'/);

  // a process is known by its start time too: this one is alive as itself, not under another's
  const born = bornOf(process.pid);
  if (born) {
    assert.equal(alive(process.pid, born), true);
    assert.equal(alive(process.pid, String(Number(born) + 7)), false);
  }
  assert.equal(bornOf(0x3fffff0), "");
});

test("the skill names only ops, fields and values the tool has", async () => {
  const { OPS } = await import("../ops.ts");
  const skill = fs.readFileSync(path.join(import.meta.dirname, "../../../internal/core/skills/video-edit.md"), "utf8");
  // every op written as JSON in the skill is an op, and its fields are that op's
  const common = new Set(["op", "id", "from", "to", "at", "for", "phrases", "in", "source"]);
  let seen = 0;
  for (const m of skill.matchAll(/\{"op":"([a-z-]+)"([^{}]*)\}/g)) {
    const spec = OPS[m[1]];
    assert.ok(spec, `the skill's op "${m[1]}" isn't one`);
    for (const f of m[2].matchAll(/"([a-z_]+)":/g)) assert.ok(common.has(f[1]) || spec.fields.includes(f[1]) || spec.fields.includes("*") || m[1] === "shift" || m[1] === "remove", `${m[1]} has no field "${f[1]}"`);
    seen++;
  }
  assert.ok(seen >= 8, `only ${seen} ops read from the skill`);
  // the phrase book: the first thing in each row's "You do" is an op or an action of the tool
  const actions = ["new", "probe", "transcript", "look", "notes", "auto", "edit", "show", "undo", "preview", "render", "check", "deliver", "export", "say"];
  let rows = 0;
  for (const m of skill.matchAll(/^\| "[^|]+\| (?:[a-z ]+)?`([a-z-]+)`/gm)) {
    assert.ok(OPS[m[1]] || actions.includes(m[1]), `the phrase book's \`${m[1]}\` is neither an op nor an action`);
    rows++;
  }
  assert.ok(rows >= 25, `only ${rows} rows read`);
  // the examples in the skill apply as written (times as numbers: there is no transcript here)
  const p = proj();
  await applyOps(p, [
    { op: "zoom", box: [0.55, 0.1, 0.3, 0.25], from: 3, to: 6 },
    { op: "callout", shape: "arrow", tip: [0.71, 0.22], at: 9, label: "Deploy" },
    { op: "text", style: "lower-third", text: "Mira Kovac", sub: "Product lead", at: 1, for: 4 },
    { op: "captions", mode: "burn", style: "bold" },
    { op: "style", accent: "#FFD400" },
    { op: "trim", start: 0.5, end: 50 },
    { op: "caption-add", from: 12, to: 14, text: "(music)" },
    { op: "transition", at: 0, kind: "dissolve" },
  ].slice(0, 7));
  for (const shape of ["check", "cross", "bracket", "box", "underline", "highlight", "spotlight"]) await applyOps(p, [{ op: "callout", shape, box: [0.4, 0.4, 0.2, 0.1], from: 20, to: 22 }]);
  for (const style of ["title", "lower-third", "label", "keyword", "end-card"]) await applyOps(p, [{ op: "text", style, text: "Word", at: 30, for: 2 }]);
});

// ffmpeg's expressions, as far as the camera writes them
function ffexpr(e: string): (frame: number) => number {
  const f = new Function("clip", "lt", "iff", "pow", "exp", "W", "H", "inn", `return ${e.replace(/\bif\(/g, "iff(").replace(/\bin\b/g, "inn")};`);
  return (frame) => f((x: number, a: number, b: number) => Math.min(b, Math.max(a, x)), (a: number, b: number) => (a < b ? 1 : 0), (c: number, a: number, b: number) => (c ? a : b), Math.pow, Math.exp, 1920, 1080, frame + 1);
}

const r3 = (x: number) => Math.round(x * 1000) / 1000;
test("the camera: one curve, scale in log space, a point held still, glides between punch-ins, crops composed, drawn between pixels", () => {
  // the curve: from rest to rest, never back, fastest before the middle, a long settle
  assert.deepEqual([curve(0), curve(1)], [0, 1]);
  let peak = 0;
  let peakAt = 0;
  for (let i = 1; i <= 1000; i++) {
    const v = (curve(i / 1000) - curve((i - 1) / 1000)) * 1000;
    assert.ok(v >= 0);
    if (v > peak) (peak = v), (peakAt = i / 1000);
  }
  assert.ok(peak < 2.2 && peakAt > 0.38 && peakAt < 0.5, `peak ${peak} at ${peakAt}`);
  assert.ok(curve(0.001) * 1000 < 0.001 && (1 - curve(0.999)) * 1000 < 0.001 && curve(0.7) > 0.92);
  // how long: half a second for 1.15×, a second for 1.5×, never under 0.35 s, a pan counted too
  const wide = { L: 0, cx: 0.5, cy: 0.5 };
  assert.deepEqual([1.02, 1.15, 1.5, 2, 4].map((k) => easeFor(wide, { L: Math.log(k), cx: 0.5, cy: 0.5 })), [0.352, 0.544, 0.969, 1.429, 1.5]);
  assert.ok(easeFor({ L: Math.log(1.5), cx: 0.35, cy: 0.5 }, { L: Math.log(1.5), cx: 0.65, cy: 0.5 }) > 1.1);

  // one punch-in (off centre: a little longer than the 0.969 s of 1.5× alone): in, held, out; the scale's log moves on the curve; the point that
  // is in the same place before and after stays there all the way; the window never leaves the picture
  const one = cameraPath([{ id: "z1", a: 2, b: 7, scale: 1.5, cx: 0.7, cy: 0.4, ease: null }]);
  assert.deepEqual(one.map((s) => [r3(s.a), r3(s.b), !!s.to]), [[2, 3.022, true], [3.022, 5.978, false], [5.978, 7, true]]);
  const fx = (0.5 - 1.5 * (2 / 3)) / (1 - 1.5); // (the centre is kept in: 0.7 → 2/3)
  let last = 1;
  for (let t = 1.9; t < 7.2; t += 1 / 60) {
    const w = windowAt(one, t);
    assert.ok(w.cx - 0.5 / w.scale > -1e-9 && w.cx + 0.5 / w.scale < 1 + 1e-9, `out of the picture at ${t}`);
    assert.ok(Math.abs((fx - w.cx) * w.scale - (fx - 0.5)) < 1e-9, `the still point moved at ${t}`);
    assert.ok(t < 4 ? w.scale >= last - 1e-12 : w.scale <= last + 1e-12, `the zoom went back at ${t}`);
    last = w.scale;
  }
  assert.ok(Math.abs(Math.log(windowAt(one, 2 + 1.022 / 2).scale) - Math.log(1.5) * curve(0.5)) < 1e-9);
  // given: as given; 0: a cut; too short for its moves: they share nine tenths of it
  assert.deepEqual(cameraPath([{ id: "z", a: 2, b: 7, scale: 1.5, cx: 0.5, cy: 0.5, ease: 0.6 }]).map((s) => [r3(s.a), r3(s.b)]), [[2, 2.6], [2.6, 6.4], [6.4, 7]]);
  assert.deepEqual(cameraPath([{ id: "z", a: 2, b: 7, scale: 1.5, cx: 0.5, cy: 0.5, ease: 0 }]).map((s) => [s.a, s.b, !!s.to]), [[2, 7, false]]);
  const short = cameraPath([{ id: "z", a: 2, b: 3, scale: 1.5, cx: 0.5, cy: 0.5, ease: null }]);
  assert.ok(Math.abs(short[0].b - 2.45) < 1e-9 && Math.abs(short.at(-1)!.a - 2.55) < 1e-9);

  // back to back (a second between): a glide, never back to the whole picture; two seconds: out and in
  const two = (gap: number) => cameraPath([{ id: "a", a: 1, b: 4, scale: 1.5, cx: 0.3, cy: 0.4, ease: null }, { id: "b", a: 4 + gap, b: 8 + gap, scale: 1.3, cx: 0.7, cy: 0.6, ease: null }]);
  const least = (segs: ReturnType<typeof cameraPath>, a: number, b: number) => {
    let m = 9;
    for (let t = a; t <= b; t += 1 / 60) m = Math.min(m, windowAt(segs, t).scale);
    return m;
  };
  assert.ok(least(two(1), 2, 8) >= 1.3 - 1e-9);
  assert.ok(Math.abs(least(two(2), 2, 9) - 1) < 1e-9);
  // (not over a cut to another shot: out before it, in after it)
  assert.ok(Math.abs(least(cameraPath([{ id: "a", a: 1, b: 4, scale: 1.5, cx: 0.3, cy: 0.4, ease: null }, { id: "b", a: 5, b: 9, scale: 1.3, cx: 0.7, cy: 0.6, ease: null }], [4.5]), 2, 8) - 1) < 1e-9);
  const glide = two(1).find((s) => s.to && s.from.L > 0 && s.to.L > 0)!;
  assert.ok(Math.abs((glide.a + glide.b) / 2 - 4.5) < 1e-9 && glide.b - glide.a >= EASE_MIN, `${glide.a}–${glide.b}`);
  // (no jump anywhere on the way: a sixtieth of a second moves the window less than 2% of the picture)
  for (const segs of [two(1), two(2), two(0)]) {
    let prev = windowAt(segs, 0.5);
    for (let t = 0.5; t < 11; t += 1 / 60) {
      const w = windowAt(segs, t);
      assert.ok(Math.hypot(w.cx - prev.cx, w.cy - prev.cy) < 0.02 && Math.abs(Math.log(w.scale / prev.scale)) < 0.02, `a jump at ${t}`);
      prev = w;
    }
  }
  // one inside another (a zoom within a jump cut's punch-in): from it and back to it, its own edges cuts
  const nested = cameraPath([{ id: "j", a: 0, b: 10, scale: 1.15, cx: 0.5, cy: 0.5, ease: 0 }, { id: "z", a: 3, b: 6, scale: 1.6, cx: 0.4, cy: 0.5, ease: null }]);
  assert.ok(Math.abs(least(nested, 0, 9.99) - 1.15) < 1e-9 && windowAt(nested, 10.01).scale === 1 && Math.abs(windowAt(nested, 4.5).scale - 1.6) < 1e-9);
  // a crop is the picture the zooms are in
  const cropped = cameraPath([{ id: "c", a: 0, b: 20, scale: 2, cx: 0.25, cy: 0.25, ease: 0, crop: true }, { id: "z", a: 3, b: 8, scale: 1.5, cx: 0.5, cy: 0.5, ease: null }]);
  const held = windowAt(cropped, 5);
  assert.ok(Math.abs(held.scale - 3) < 1e-9 && Math.abs(held.cx - 0.25) < 1e-9 && Math.abs(windowAt(cropped, 1).scale - 2) < 1e-9 && Math.abs(windowAt(cropped, 19).scale - 2) < 1e-9);

  // the filter says what the path says, frame by frame, in fractions of a pixel (1920×1080, 30 a second, a part from 0:01)
  for (const segs of [one, two(1), nested, cropped]) {
    const cam = cameraFilter(segs, 1920, 1080, 30, "30", 1, 9)!;
    const ex = Object.fromEntries([...cam.filter.matchAll(/([xy][0-3])='([^']+)'/g)].map((m) => [m[1], ffexpr(m[2])]));
    for (let n = 0; n < 240; n++) {
      const w = windowAt(segs, 1 + n / 30);
      if (w.scale === 1) continue;
      const want = { x0: 1920 * w.cx - 959.5 / w.scale - 0.5, x1: 1920 * w.cx + 960.5 / w.scale - 0.5, y0: 1080 * w.cy - 539.5 / w.scale - 0.5, y3: 1080 * w.cy + 540.5 / w.scale - 0.5 };
      for (const [k, v] of Object.entries(want)) assert.ok(Math.abs(ex[k](n) - v) < 2e-3, `${k} at frame ${n}: ${ex[k](n)}, not ${v}`);
    }
    assert.ok(!/\bst\(|\bld\(|\bt\b/.test(cam.filter.replace(/:enable=.*/, "")));
  }
  // on only while the window isn't the whole picture; a part it is whole in has no filter; one held all through is worked out once
  assert.match(cameraFilter(one, 1920, 1080, 30, "30", 0, 10)!.filter, /eval=frame:enable='between\(n,60,209\)'$/);
  assert.equal(cameraFilter(one, 1920, 1080, 30, "30", 10, 20), null);
  assert.match(cameraFilter(one, 1920, 1080, 30, "30", 3.5, 5.5)!.filter, /^perspective=x0='639\.833333':y0='71\.833333':x1='1919\.833333'.*eval=init$/);
  // a followed zoom: the centre is its track's, kept in the picture
  const followed = cameraPath([{ id: "f", a: 1, b: 6, scale: 2, cx: 0.5, cy: 0.5, ease: null, track: [{ t: 1, x: 0.5, y: 0.1 }, { t: 3, x: 0.6, y: 0.5 }, { t: 6, x: 0.9, y: 0.5 }] }]);
  const ff = cameraFilter(followed, 1920, 1080, 30, "30", 0, 10)!.filter;
  const fx0 = ffexpr(/x0='([^']+)'/.exec(ff)![1]);
  const fy0 = ffexpr(/y0='([^']+)'/.exec(ff)![1]);
  assert.ok(Math.abs(fx0(90) - (1920 * 0.6 - 959.5 / 2 - 0.5)) < 0.05, `x0 ${fx0(90)}`);
  assert.ok(fx0(170) + 1920 / 2 <= 1920 + 1e-6 && fy0(30) >= -0.5 - 1e-6);
  // keys far apart (slowed footage): a part that starts between two of them is on the line between them from its first frame
  const slow = cameraPath([{ id: "s", a: 0, b: 12, scale: 2, cx: 0.5, cy: 0.5, ease: 0, track: [{ t: 0, x: 0.3, y: 0.5 }, { t: 2.4, x: 0.3, y: 0.5 }, { t: 3.2, x: 0.7, y: 0.5 }, { t: 12, x: 0.7, y: 0.5 }] }]);
  const sx0 = ffexpr(/x0='([^']+)'/.exec(cameraFilter(slow, 1920, 1080, 30, "30", 3, 9)!.filter)![1]);
  assert.ok(Math.abs(sx0(0) - (1920 * 0.6 - 959.5 / 2 - 0.5)) < 0.05 && Math.abs(sx0(6) - (1920 * 0.7 - 959.5 / 2 - 0.5)) < 0.05, `x0 ${sx0(0)}, ${sx0(6)}`);
  // motion blur: the frames of the moves of a zoom that asks for it
  assert.deepEqual(cameraFilter(cameraPath([{ id: "z", a: 2, b: 7, scale: 1.5, cx: 0.5, cy: 0.5, ease: 0.5, blur: true }]), 1920, 1080, 30, "30", 0, 10)!.moving, [[60, 74], [195, 209]]);
  // (drawn as the open shutter saw it: the path 0.3 of a frame before and after too, on for those frames only)
  const blurred = cameraFilter(cameraPath([{ id: "z", a: 2, b: 7, scale: 1.5, cx: 0.5, cy: 0.5, ease: 0.5, blur: true }]), 1920, 1080, 30, "30", 0, 10)!;
  assert.deepEqual(blurred.blur.map((f) => [/clip\(\(\(in([-+]0\.3)\)-61\)\/15,0,1\)/.exec(f)?.[1], /eval=frame:enable='between\(n,60,74\)\+between\(n,195,209\)'$/.test(f)]), [["-0.3", true], ["+0.3", true]]);
  assert.deepEqual(cameraFilter(one, 1920, 1080, 30, "30", 0, 10)!.blur, []);
  // a still's slow push: 3.5% over its length, between pixels
  const push = pushFilter(30, 90);
  const px0 = ffexpr(/x0='([^']+)'/.exec(push)![1]);
  assert.ok(Math.abs(px0(0) - (960 - 0.5 - 959.5 / (1 + 0.035 * 30 / 90))) < 1e-9 && /eval=frame$/.test(push));
});

test("a zoom's ease: the default is as long as the move is far, 0.4 from before the camera is read as the default, a given one is kept", async () => {
  const p = proj(30);
  await applyOps(p, [{ op: "zoom", point: [0.5, 0.5], scale: 1.5, force: true, from: 2, to: 8 }, { op: "zoom", point: [0.5, 0.5], scale: 1.5, force: true, from: 12, to: 18, ease: 0.6 }, { op: "zoom", point: [0.5, 0.5], scale: 1.3, at: 22 }]);
  p.ops.push({ id: "z9", op: "zoom", from: { src: "A", t: 26 }, to: { src: "A", t: 29 }, scale: 1.5, center: [0.5, 0.5], ease: 0.4 });
  const g = build(p, place(p), 1920, 1080);
  assert.deepEqual(g.zooms.map((z) => z.ease), [null, 0.6, null, null]);
  assert.deepEqual(p.ops.slice(0, 3).map((o) => [o.ease, o.eased]), [[0.969, undefined], [0.6, true], [0.74, undefined]]);
  // (a zoom at a moment lasts its moves and a good second held)
  const r = opRange(place(p), p.ops[2])!;
  assert.ok(Math.abs(r[1] - r[0] - (2 * 0.74 + 1.2)) < 0.01, `${r}`);
  const moves = g.camera.filter((s) => s.to).map((s) => Math.round((s.b - s.a) * 1000) / 1000);
  // (the last follows the third within a second and a half: one glide between them, as long as it is far)
  assert.deepEqual(moves, [0.969, 0.969, 0.6, 0.6, 0.74, 0.549, 0.969]);
  // a cut stays a cut through a set of something else
  await applyOps(p, [{ op: "zoom", point: [0.5, 0.5], scale: 1.2, from: 19, to: 20.5, ease: 0 }]);
  const cutId = p.ops.at(-1)!.id;
  await applyOps(p, [{ op: "set", id: cutId, scale: 1.25 }]);
  assert.deepEqual([p.ops.find((o) => o.id === cutId)!.ease, p.ops.find((o) => o.id === cutId)!.scale, build(p, place(p), 1920, 1080).zooms.find((z) => z.id === cutId)!.ease], [0, 1.25, 0]);
  // too short for its moves: said
  const w = await applyOps(p, [{ op: "zoom", point: [0.5, 0.5], scale: 1.5, force: true, from: 9, to: 10 }]);
  assert.match(w.warnings.join(" "), /too short for a calm move in and out \(1\.94 s\)/);
});

test("text and captions come and go eased: a rise and a slide frame by frame on an ease-out, pops with every leg eased, captions never on or off in one frame", async () => {
  const { textEvents, popTags } = await import("../ass.ts");
  assert.equal(popTags(78, 105, 380), "\\fscx78\\fscy78\\t(0,160,0.5,\\fscx105\\fscy105)\\t(160,266,1.7,\\fscx101.5\\fscy101.5)\\t(266,380,0.6,\\fscx100\\fscy100)");
  // a title rises 3% of the frame: each frame a smaller step than the one before, to its place, fading in; no linear \move
  const title = textEvents({ text: "Smooth moves", sub: "and soft landings", style: "title", start: 1, end: 4 }, 1920, 1080, 30).filter((e) => e.style === "Title");
  assert.ok(title.every((e) => !/\\move/.test(e.text)));
  const ys = title.map((e) => Number(/\\pos\([\d.]+,([\d.]+)\)/.exec(e.text)![1]));
  assert.equal(title.length, 18);
  assert.ok(Math.abs(ys[0] - ys.at(-1)! - 1080 * 0.03 * Math.pow(1 - 1 / 17, 3)) < 0.02 && ys.at(-1) === ys.at(-2));
  for (let i = 2; i < ys.length; i++) assert.ok(ys[i - 1] - ys[i] <= ys[i - 2] - ys[i - 1] + 0.011, `step ${i} is larger than the one before`);
  for (let i = 1; i < title.length; i++) assert.ok(Math.abs(title[i].start - title[i - 1].end) < 1e-9);
  assert.match(title[0].text, /\\alpha&H[C-F][0-9A-F]&/);
  assert.match(title.at(-1)!.text, /\\fad\(0,300\)/);
  // a keyword pops a little past its size (5%), not 10
  assert.match(textEvents({ text: "Now", style: "keyword", start: 1, end: 2.5 }, 1920, 1080, 30)[0].text, /\\fad\(90,180\)\\fscx78\\fscy78\\t\(0,160,0\.5,\\fscx105\\fscy105\)/);
});

test("a note's mark on a zoomed frame is read on the picture, through the camera's path kept with the version: held, mid-move, in a glide's gap; a version kept before has none and reads as it did", async () => {
  const { cameraOf } = await import("../overlays.ts");
  const { windowIn } = await import("../notes.ts");
  const cam = await import("../camera.ts");
  const toPicture = (w: number[] | null, v: number[]) => cam.toPicture({ scale: w![0], cx: w![1], cy: w![2] }, v);
  const { timelineOf } = await import("../project.ts");
  const p = proj(30);
  await applyOps(p, [{ op: "zoom", point: [0.3, 0.4], scale: 1.5, force: true, from: 2, to: 6 }, { op: "zoom", point: [0.7, 0.6], scale: 1.3, from: 7, to: 11 }]);
  // (as a render keeps it, and as it comes back from the version's file)
  const { versionTimeline } = await import("../overlays.ts");
  const v = { timeline: JSON.parse(JSON.stringify(versionTimeline(p))) };
  const A = { s: 1.5, cx: 1 / 3, cy: 0.4 }; // (kept inside the picture: 0.3 → 1/3)
  const B = { s: 1.3, cx: 1 - 0.5 / 1.3, cy: 0.6 };
  const near = (got: number[], want: number[], what: string) => got.forEach((x, i) => assert.ok(Math.abs(x - want[i]) < 1.5e-3, `${what}: ${got}, not ${want}`));
  // held: the middle of the frame is the zoom's centre, a box is a 1.5th the size
  near(toPicture(windowIn(v, 4), [0.5, 0.5]), [A.cx, A.cy], "held");
  near(toPicture(windowIn(v, 4), [0.2, 0.2, 0.3, 0.3]), [A.cx - 0.2, A.cy - 0.2, 0.2, 0.2], "held box");
  // mid-move in (0.4 s into a move as long as it is far): the scale on the curve in log space, the centre with it
  const T = p.ops[0].ease;
  const s1 = Math.pow(1.5, curve(0.4 / T));
  const c1 = (k: "cx" | "cy") => 0.5 + ((A[k] - 0.5) * (1 - 1 / s1)) / (1 - 1 / 1.5);
  assert.ok(s1 > 1.1 && s1 < 1.4);
  near(windowIn(v, 2.4)!, [s1, c1("cx"), c1("cy")], "mid-move window");
  near(toPicture(windowIn(v, 2.4), [0.8, 0.3]), [c1("cx") + 0.3 / s1, c1("cy") - 0.2 / s1], "mid-move");
  // in the gap between the two (6–7 s): the ops say the whole picture, the render glided: the mark is read where the glide was
  const glide = v.timeline.camera.find((x: any) => x.to && x.from.L > 0 && x.to.L > 0);
  assert.ok(glide.a < 6.2 && glide.b > 6.8, `${glide.a}–${glide.b}`);
  const e = curve((6.3 - glide.a) / (glide.b - glide.a));
  const s2 = 1.5 * Math.pow(1.3 / 1.5, e);
  const c2 = (k: "cx" | "cy") => A[k] + ((B[k] - A[k]) * (1 - 1.5 / s2)) / (1 - 1.5 / 1.3);
  assert.ok(s2 < 1.49 && s2 > 1.31);
  near(toPicture(windowIn(v, 6.3), [0.25, 0.75]), [c2("cx") - 0.25 / s2, c2("cy") + 0.25 / s2], "in the gap");
  // where the picture is whole; a version kept before the camera's path was has no window
  assert.deepEqual(windowIn(v, 12), [1, 0.5, 0.5]);
  assert.equal(windowIn({ timeline: timelineOf(p) }, 4), null);
  // N1 marked on the zoomed frame at 4 s, N2 where the picture was whole, N3 from a version without the path
  const mark = { text: "here", shape: "box", box: [0.4, 0.4, 0.2, 0.2], tail: null, tip: null, point: null, to: null, vTo: null };
  const list: any[] = [{ ...mark, n: 1, at: { src: "A", t: 4 }, vAt: 4, on: windowIn(v, 4) }, { ...mark, n: 2, at: { src: "A", t: 20 }, vAt: 20, on: windowIn(v, 20) }, { ...mark, n: 3, at: { src: "A", t: 4 }, vAt: 4 }];
  p.notes = { artifact: "a", version: 1, file: "n.json", list };
  const onPic = [A.cx - 0.1 / 1.5, A.cy - 0.1 / 1.5, 0.2 / 1.5, 0.2 / 1.5];
  const boxFor = async (n: string) => {
    await applyOps(p, [{ op: "blur", box: n, at: n, for: 1 }]);
    return p.ops.pop()!.box as number[];
  };
  // what is drawn over the frame, while the edit still shows the same window there: where it was marked
  near(await boxFor("N1"), [0.4, 0.4, 0.2, 0.2], "over the same frame");
  near(await boxFor("N3"), [0.4, 0.4, 0.2, 0.2], "an old version's");
  // a zoom from it is on the picture (no crop here); a crop too
  await applyOps(p, [{ op: "crop", box: "N1", from: 25, to: 27 }]);
  near([p.ops.at(-1)!.scale / 7.5, ...p.ops.at(-1)!.center], [1, A.cx, A.cy], "a crop from a note on a zoomed frame");
  p.ops.pop();
  // the zooms gone from the edit: the mark made on the zoomed frame is where that thing is on the whole picture
  p.ops = p.ops.filter((o) => o.op !== "zoom");
  near(await boxFor("N1"), onPic, "over the whole picture now");
  assert.deepEqual(await boxFor("N3"), [0.4, 0.4, 0.2, 0.2]);
  await applyOps(p, [{ op: "zoom", box: "N1", at: "N1" }, { op: "zoom", box: "N2", at: "N2" }]);
  near(p.ops.at(-2)!.center, [A.cx, A.cy], "a zoom from a note on a zoomed frame");
  near(p.ops.at(-1)!.center, [0.5, 0.5], "a zoom from a note on the whole picture");
  // the other way: marked on the whole picture (N2, 20 s), the edit zoomed there since: over the frame it is where the zoom shows it
  await applyOps(p, [{ op: "remove", id: p.ops.at(-1)!.id }, { op: "zoom", point: [0.5, 0.5], scale: 1.25, force: true, from: 18, to: 22 }]);
  near(await boxFor("N2"), [0.375, 0.375, 0.25, 0.25], "over a frame zoomed since");

  // under a crop of the whole video: a zoom's centre is given in the crop, a crop's on the picture
  const q = proj(30);
  await applyOps(q, [{ op: "crop", box: [0.1, 0.1, 0.5, 0.5] }]);
  const v2 = { timeline: { ...timelineOf(q), camera: cameraOf(q, place(q)) } };
  assert.deepEqual(windowIn(v2, 3), [2, 0.35, 0.35]);
  q.notes = { artifact: "a", version: 1, file: "n.json", list: [{ ...mark, box: [0.6, 0.6, 0.2, 0.2], n: 1, at: { src: "A", t: 3 }, vAt: 3, on: windowIn(v2, 3) }] as any };
  await applyOps(q, [{ op: "zoom", box: "N1", from: 2, to: 8, force: true }]);
  near(q.ops.at(-1)!.center, [0.7, 0.7], "a zoom's centre in the crop");
  const held = cam.windowAt(cameraOf(q, place(q)), 5);
  near([held.cx, held.cy], [0.45, 0.45], "what the camera shows: the thing marked"); // (0.35 + 0.2 / 2)
  await applyOps(q, [{ op: "remove", id: q.ops.at(-1)!.id }, { op: "blur", box: "N1", at: "N1", for: 1 }]);
  near(q.ops.at(-1)!.box, [0.6, 0.6, 0.2, 0.2], "over the cropped frame");
});

test("a mark under a held zoom, a crop or a glide's held framing is fitted to what the camera shows; not while the window moves", async (t) => {
  const { spawnSync } = await import("node:child_process");
  const { windowOf } = await import("../room.ts");
  // (pure: the window's part of a grey picture)
  const g = windowOf(frameWith(640, 360, [[300, 170, 40, 20]]), { scale: 2, cx: 0.5, cy: 0.5 });
  assert.deepEqual([g.w, g.h, g.g[0], g.g.length], [320, 180, 235, 320 * 180]);
  const inW = roomIn(g, [0.4, 0.4, 0.2, 0.2])!;
  assert.deepEqual([inW.box[0] * 640, inW.box[2] * 640].map(Math.round), [280, 80]); // (300..340 of 640, twice as large about the middle)
  // a "word" in the middle of a plain screen, 6 s
  const f = path.join(work, "word.mp4");
  const made = spawnSync("ffmpeg", ["-v", "error", "-y", "-f", "lavfi", "-i", "color=c=white:s=640x360:r=15:d=6,format=gray,geq=lum='if(between(X\\,300\\,339)*between(Y\\,170\\,189)\\,40+180*mod(floor(X/4)+floor(Y/4)\\,2)\\,235)'", "-c:v", "libx264", "-crf", "12", "-pix_fmt", "yuv420p", f]);
  if (made.status !== 0) return t.skip("no ffmpeg here");
  const p = proj(6, 15);
  Object.assign(p, { W: 640, H: 360 });
  Object.assign(p.sources[0], { file: f, w: 640, h: 360 });
  await applyOps(p, [{ op: "zoom", point: [0.5, 0.5], scale: 1.3, from: 0.5, to: 2.5, ease: 0.4 }, { op: "zoom", point: [0.5, 0.5], scale: 1.3, from: 3.5, to: 5.5, ease: 0.4 }]);
  const widthOf = async (from: number, to: number) => {
    await applyOps(p, [{ op: "callout", shape: "circle", box: [0.4, 0.4, 0.2, 0.2], from, to }]);
    const room = p.ops.at(-1)!.room;
    return room?.box ? Math.round(room.box[2] * 640) : null;
  };
  assert.equal(await widthOf(1.2, 2), 52); // held: the word is 40 px × 1.3
  assert.equal(await widthOf(2.7, 3.3), 52); // in the gap the ops leave: the render holds the framing there
  assert.equal(await widthOf(0.5, 2), null); // the window moves under it: not fitted
  assert.equal(await widthOf(0.1, 5.9), null); // whole at both its ends, zoomed between them: not one picture either
  p.ops = p.ops.filter((o) => o.op !== "zoom");
  assert.equal(await widthOf(1.2, 2), 40); // the whole picture
  await applyOps(p, [{ op: "crop", box: [0.25, 0.25, 0.5, 0.5] }]);
  assert.equal(await widthOf(3, 4), 80); // under a crop of the whole video
});

test("notes: format 2's marks and format 1's shapes read alike, said as places, never as shapes", async () => {
  const { readNotes, markWords } = await import("../notes.ts");
  const put = (name: string, j: unknown) => (fs.writeFileSync(path.join(work, name), JSON.stringify(j)), `/work/${name}`);
  const head = { artifact: "ar_1", version: 2, title: "T", duration: 30, width: 1920, height: 1080, fps: 30 };
  const v2 = readNotes(put("v2.sbnotes.json", { sbnotes: 2, ...head, notes: [
    { n: 1, at: 9.1, to: null, mark: "point", area: null, point: [0.59, 0.31], text: "circle this whole row" },
    { n: 2, at: 4, to: 6, mark: "area", area: [0.4, 0.2, 0.38, 0.15], point: null, text: "blur this" },
    { n: 3, at: 7, to: null, mark: null, area: null, point: null, text: "cut the um" },
  ] }));
  assert.deepEqual(v2.notes.map((n) => [n.mark, n.area, n.point]), [["point", null, [0.59, 0.31]], ["area", [0.4, 0.2, 0.38, 0.15], null], [null, null, null]]);
  assert.equal(markWords(v2.notes[0]), "the user pointed at 59% from the left, 31% from the top");
  assert.equal(markWords(v2.notes[1]), "the user marked an area 40–78% from the left, 20–35% from the top");
  // format 1 (files already sent): a box or a circle is the area it covered, an arrow the point it pointed at
  const v1 = readNotes(put("v1.sbnotes.json", { sbnotes: 1, ...head, notes: [
    { n: 1, at: 9.1, to: null, shape: "arrow", box: null, tail: [0.42, 0.62], tip: [0.59, 0.31], point: null, text: "a" },
    { n: 2, at: 1, to: null, shape: "circle", box: [0.819, 0.044, 0.152, 0.106], tail: null, tip: null, point: null, text: "b" },
    { n: 3, at: 2, to: null, shape: "box", box: [0.05, 0.72, 0.4, 0.12], tail: null, tip: null, point: null, text: "c" },
    { n: 4, at: 3, to: 4, shape: "point", box: null, tail: null, tip: null, point: [0.5, 0.333], text: "d" },
  ] }));
  assert.deepEqual(v1.notes.map((n) => [n.mark, n.area, n.point]), [["point", null, [0.59, 0.31]], ["area", [0.819, 0.044, 0.152, 0.106], null], ["area", [0.05, 0.72, 0.4, 0.12], null], ["point", null, [0.5, 0.333]]]);
  // the shared fixture's area, as the apps write it (half up from thousandths: 819 + 152 = 971 → 97)
  assert.equal(markWords(v1.notes[1]), "the user marked an area 82–97% from the left, 4–15% from the top");
  for (const n of [...v1.notes, ...v2.notes]) assert.doesNotMatch(markWords(n), /arrow|circle|box/);
  await throwsText(async () => readNotes(put("v3.sbnotes.json", { sbnotes: 3, ...head, notes: [{ at: 1, text: "x" }] })), /isn't a review notes file \(sbnotes 1 or 2\)/);
  await throwsText(async () => readNotes(put("bad.sbnotes.json", { sbnotes: 2, ...head, notes: [{ at: 1, mark: "arrow", text: "x" }] })), /mark "arrow" isn't point or area/);
});

test("notes: a note's change starts at its moment: no phrase overrides it, a time typed near it is said, deliver's line carries it", async () => {
  const { speechFile } = await import("../transcript.ts");
  const { changeTimes } = await import("../deliver.ts");
  const p = proj();
  p.sources[0].speech = "done";
  const f = speechFile(p, p.sources[0]);
  fs.mkdirSync(path.dirname(f), { recursive: true });
  // a phrase that starts 0.3 s after the note (the user marked 0:09.1; the words start at 9.4)
  const words = [{ w: "all", s: 9.4, e: 9.6 }, { w: "agents", s: 9.6, e: 10.1 }];
  fs.writeFileSync(f, JSON.stringify({ lang: "en", model: "t", secs: 1, dur: 60, words, phrases: [{ s: 9.4, e: 10.1, text: "all agents", words, flags: [] }], floor: -60, speech: -30 }));
  p.notes = { artifact: "ar_1", version: 1, file: "/work/x", answered: false, list: [
    { n: 1, text: "circle this whole row", mark: "point", box: [0.54, 0.26, 0.1, 0.1], point: [0.59, 0.31], at: { src: "A", t: 9.1 }, to: null, vAt: 9.1, vTo: null },
    { n: 2, text: "blur this", mark: "area", box: [0.4, 0.2, 0.38, 0.15], point: null, at: { src: "A", t: 20 }, to: { src: "A", t: 22.5 }, vAt: 20, vTo: 22.5 },
  ] };
  const c = ctxOf(p);
  // the note's moment, exactly; a range note covers its range
  assert.deepEqual(rangeOf(c, { at: "N1" }), [9.1, 9.1]);
  assert.deepEqual(rangeOf(c, { from: "N2" }), [20, 22.5]);
  // a note and a phrase together: said, not settled quietly on the phrase
  await throwsText(async () => rangeOf(c, { at: "N1", phrases: "P001" }), /N1 and phrases name two moments: give at: "N1" alone/);
  // a note's edge isn't moved onto the sound with a phrase's
  const { byPhrase } = await import("../speech.ts");
  assert.equal(byPhrase({ from: "N1", to: "P001" }), false);
  assert.equal(byPhrase({ from: "P001", to: "P001" }), true);
  // the callout on the note starts on it, no warning
  const q = structuredClone(p);
  const ok1 = await applyOps(q, [{ op: "callout", shape: "circle", at: "N1", box: [0.28, 0.2, 0.58, 0.14] }]);
  assert.equal(opRange(place(q), q.ops[0])![0], 9.1);
  assert.ok(!ok1.warnings.some((w) => /N1/.test(w)), ok1.warnings.join("|"));
  // a time typed 0.3 s after it (what happened): said, with the note's id to give
  const late = await applyOps(q, [{ op: "callout", shape: "circle", at: 9.4, for: 1.6, box: [0.28, 0.2, 0.58, 0.14] }]);
  assert.ok(late.warnings.some((w) => /^c2 starts at 0:09\.4, 0\.30 s after N1 \(0:09\.1\): a note's change starts at its moment \(at: "N1"\)/.test(w)), late.warnings.join("|"));
  // the phrase's start (the same 0.3 s): said too
  const byWords = await applyOps(q, [{ op: "zoom", box: [0.28, 0.2, 0.58, 0.3], phrases: "P001" }]);
  assert.ok(byWords.warnings.some((w) => /starts at 0:09\.4, 0\.30 s after N1/.test(w)), byWords.warnings.join("|"));
  // a text-only change to an op near a note moves nothing: nothing said
  const text = await applyOps(q, [{ op: "set", id: "c2", label: "Agents" }]);
  assert.ok(!text.warnings.some((w) => /after N1/.test(w)), text.warnings.join("|"));
  // far from any note: nothing said
  const far = await applyOps(q, [{ op: "callout", shape: "circle", at: 30, box: "center" }]);
  assert.ok(!far.warnings.some((w) => / N\d/.test(w)), far.warnings.join("|"));
  // an op the call didn't place or move isn't told to, though a cut before it moves it in the edit
  const r = structuredClone(p);
  await applyOps(r, [{ op: "callout", shape: "circle", at: 9.4, for: 1.6, box: "center" }]);
  const cutBefore = await applyOps(r, [{ op: "cut", from: 2, to: 3 }]);
  assert.ok(!cutBefore.warnings.some((w) => / N\d/.test(w)), cutBefore.warnings.join("|"));
  // nor one whose length alone changed (its start stays)
  const longer = await applyOps(r, [{ op: "set", id: "c1", at: 8.4, for: 2.5 }]);
  assert.ok(!longer.warnings.some((w) => / N\d/.test(w)), longer.warnings.join("|"));
  // deliver: a note's line carries the note's time, not the model's
  const lines = changeTimes(q, [{ n: 1, status: "done", at: 9.4, text: "Circled the row" }, { n: 2, status: "done", at: null, text: "Blurred" }, { n: 9, status: "skipped", at: 12, text: "x" }], 60);
  assert.deepEqual(lines.map((l) => l.at), [9.1, 20, 12]);
});

test("notes: what the agent reads (format 1 and 2 alike): marks as places, exact timing, the note's ids to give", async () => {
  const { loadNotes } = await import("../notes.ts");
  const { save, dirOf } = await import("../project.ts");
  const p = proj(30);
  p.name = "notes-t";
  p.artifact = "ar_n1";
  save(p);
  fs.mkdirSync(path.join(dirOf(p.name), "versions"), { recursive: true });
  // the version's timeline; its review copy isn't here (no frames drawn: the words are what is checked)
  fs.writeFileSync(path.join(dirOf(p.name), "versions", "v1.json"), JSON.stringify({ version: 1, artifact: "ar_n1", duration: 30, W: 1920, H: 1080, fps: 30, timeline: { segs: [{ src: "A", a: 0, b: 30, t0: 0, t1: 30 }] }, ops: [], review: path.join(work, "gone.mp4") }));
  const head = { artifact: "ar_n1", version: 1, title: "T", duration: 30, width: 1920, height: 1080, fps: 30 };
  const files = {
    v2: { sbnotes: 2, ...head, notes: [{ n: 1, at: 9.1, to: null, mark: "point", area: null, point: [0.59, 0.31], text: "circle this whole row" }, { n: 2, at: 12, to: 14, mark: "area", area: [0.4, 0.2, 0.38, 0.15], point: null, text: "blur this" }] },
    v1: { sbnotes: 1, ...head, notes: [{ n: 1, at: 9.1, to: null, shape: "arrow", box: null, tail: [0.42, 0.62], tip: [0.59, 0.31], point: null, text: "circle this whole row" }, { n: 2, at: 12, to: 14, shape: "circle", box: [0.4, 0.2, 0.38, 0.15], tail: null, tip: null, point: null, text: "blur this" }] },
  };
  for (const [k, j] of Object.entries(files)) {
    fs.writeFileSync(path.join(work, `${k}.notes.sbnotes.json`), JSON.stringify(j));
    const { text, image, p: q } = await loadNotes(`/work/${k}.notes.sbnotes.json`, 1);
    assert.equal(image, null);
    assert.match(text, /Marks show where; the note's words say what to do\. A mark \(a point or an area\) is only the place the note is about, never a shape to draw/);
    assert.match(text, /Timing is exact: a note's change starts at its moment \(at: "N1"\), a range note's covers its range, unless the note's words name another moment/);
    assert.match(text, /Use N1…N2 as a time or a place in edit ops \(at: "N1"; box: "N2" \(the area\); point: "N1" \(the spot\); a range note as from: "N2" \(its whole range\)\)/);
    assert.match(text, /N1 · v1 0:09\.1 · clip A \(a\.mp4 at 0:09\.1\) · now 0:09\.1 · the user pointed at 59% from the left, 31% from the top\n   "circle this whole row"/);
    assert.match(text, /N2 · v1 0:12\.0–0:14\.0 · .* · the user marked an area 40–78% from the left, 20–35% from the top/);
    assert.match(text, /a change you didn't start at its note's moment says why/);
    assert.doesNotMatch(text.replace(/"[^"\n]*"/g, ""), /\b(arrow|circle)\b/i, k);
    assert.deepEqual(q.notes!.list.map((n) => [n.mark, n.point, n.box]), [["point", [0.59, 0.31], [0.54, 0.26, 0.1, 0.1]], ["area", null, [0.4, 0.2, 0.38, 0.15]]]);
  }
});

test("what is drawn a frame at a time shows each step on its own frame, at any rate and from any start (an event's times are hundredths of a second)", async () => {
  const { textEvents } = await import("../ass.ts");
  // the script as ffmpeg's ass filter reads it: an event is on from its start (whole ms) until its end
  const parse = (text: string) =>
    text.split("\n").filter((l) => l.startsWith("Dialogue: ")).map((l) => {
      const f = l.slice(10).split(",");
      const ms = (x: string) => x.split(":").reduce((t, v) => t * 60 + Number(v), 0) * 1000;
      return { layer: Number(f[0]), a: Math.round(ms(f[1])), b: Math.round(ms(f[2])), style: f[3], text: f.slice(9).join(",") };
    });
  const frameMs = (k: number, fps: number) => Math.floor((k * 1000) / fps + 1e-6);
  for (const fps of [24, 25, 30, 30000 / 1001, 60]) {
    for (const start of [1, 1 + 0.4 / fps, 2.37, 7 + 0.5 / fps]) {
      const what = `${fps.toFixed(2)} fps from ${start.toFixed(3)}`;
      // a title's rise: every frame of it a step further up, none shown twice, none left out
      const title = parse(script(1920, 1080, textEvents({ text: "Smooth", style: "title", start, end: start + 3 }, 1920, 1080, fps))).filter((e) => e.style === "Title");
      const steps = Math.round(0.55 * fps);
      const first = Math.ceil(start * fps - 1e-6);
      const shown: number[] = [];
      for (let k = first; k <= first + steps + 2; k++) {
        const on = title.map((e, i) => (e.a <= frameMs(k, fps) && frameMs(k, fps) < e.b ? i : -1)).filter((i) => i >= 0);
        assert.equal(on.length, 1, `${what}: ${on.length} events on frame ${k}`);
        shown.push(on[0]);
      }
      assert.equal(title.length, steps + 1);
      const rising = shown.filter((i) => i < steps);
      for (let i = 1; i < rising.length; i++) assert.equal(rising[i], rising[i - 1] + 1, `${what}: the rise's frames show steps ${rising}`);
      // (off the frame grid the first step can fall before the first frame)
      assert.ok(rising.length >= steps - 1 && rising.at(-1) === steps - 1, `${what}: ${rising.length} frames of ${steps} steps (${rising})`);
      // a circle drawn on: every frame of it more of the stroke
      const ink = parse(script(1920, 1080, callout({ id: "c1", shape: "circle", box: [0.4, 0.4, 0.2, 0.2], start, end: start + 3 }, 1920, 1080, fps))).filter((e) => e.layer === 11);
      const seen: number[] = [];
      for (let k = first; k < first + ink.length + 2; k++) {
        const on = ink.map((e, i) => (e.a <= frameMs(k, fps) && frameMs(k, fps) < e.b ? i : -1)).filter((i) => i >= 0);
        assert.equal(on.length, 1, `${what}: ${on.length} strokes on frame ${k}`);
        seen.push(on[0]);
      }
      const drawing = seen.filter((i) => i < ink.length - 1);
      for (let i = 1; i < drawing.length; i++) assert.equal(drawing[i], drawing[i - 1] + 1, `${what}: the stroke's frames ${drawing}`);
      assert.ok(drawing.length >= ink.length - 2, `${what}: ${drawing.length} frames of ${ink.length - 1} states`);
    }
  }
});

test("a cover of colour that follows moves with the time: no drawbox is given a place that changes (its t is a thickness)", async () => {
  const p = proj(20);
  await applyOps(p, [{ op: "cover", how: "color", color: "#00FF00", box: [0.2, 0.3, 0.1, 0.2], from: 2, to: 8 }, { op: "blur", box: [0.6, 0.3, 0.1, 0.2], from: 2, to: 8 }]);
  const graphOf = () => {
    const pl = place(p);
    const c = compilePart(p, planParts(p, pl)[0], build(p, pl, 1920, 1080), 1920, 1080, false, path.join(work, "g.ass"));
    return { graph: c.args[c.args.indexOf("-filter_complex") + 1], key: c.key };
  };
  const still = graphOf();
  assert.match(still.graph, /drawbox=x=384:y=324:w=192:h=216:color=0x00FF00:t=fill/); // (one place: drawn as it is)
  for (const o of p.ops) o.track = [{ t: 0, x: 0.25, y: 0.4 }, { t: 3, x: 0.55, y: 0.5 }, { t: 6, x: 0.7, y: 0.6 }];
  const moving = graphOf();
  // every filter's place is an expression of the time where the filter reads it each frame (crop, overlay)
  assert.doesNotMatch(moving.graph, /drawbox=x='/); // (no drawbox with a place that is an expression)
  const laid = [...moving.graph.matchAll(/crop=192:216:x='([^']+)':y='[^']+',(drawbox=x=0:y=0:w=iw:h=ih:color=0x00FF00:t=fill|boxblur=[^\[]+)\[(pc\d+)\];\[pa\d+\]\[pc\d+\]overlay=x='([^']+)'/g)];
  assert.deepEqual(laid.map((m) => m[2].split("=")[0]), ["drawbox", "boxblur"], moving.graph);
  for (const m of laid) {
    assert.equal(m[1], m[4]); // (cut from where it is laid back)
    assert.match(m[1], /lt\(t,/);
  }
  assert.notEqual(moving.key, still.key);
});

test("parts: motion blur on another zoom of the same part is another part (its frames are in the hash)", async () => {
  const p = proj(20);
  await applyOps(p, [{ op: "zoom", point: [0.3, 0.4], scale: 1.3, from: 2, to: 6, blur: true }, { op: "zoom", point: [0.7, 0.6], scale: 1.3, from: 10, to: 14 }]);
  const compiled = () => {
    const pl = place(p);
    return compilePart(p, planParts(p, pl)[0], build(p, pl, 1920, 1080), 1920, 1080, false, path.join(work, "g.ass"));
  };
  const one = compiled();
  p.ops[1].blur = true;
  const two = compiled();
  const mixOn = (c: { args: string[] }) => /mix=inputs=3:weights='2 1 1':enable='([^']+)'/.exec(c.args[c.args.indexOf("-filter_complex") + 1])![1];
  assert.equal(mixOn(one).split("+").length, 2); // (the first zoom's move in and its move out)
  assert.equal(mixOn(two).split("+").length, 4);
  assert.notEqual(two.key, one.key);
});

test("the camera: a window is steady only when it is one window all through; a path followed is read through the window at each time", async () => {
  const { steadyWindow, keysSeen } = await import("../camera.ts");
  const { cameraOf } = await import("../overlays.ts");
  const p = proj(30);
  await applyOps(p, [{ op: "zoom", point: [0.5, 0.5], scale: 1.3, from: 3, to: 6, ease: 0.4 }]);
  const cam = cameraOf(p, place(p));
  assert.deepEqual(steadyWindow(cam, 0.5, 2), { scale: 1, cx: 0.5, cy: 0.5 });
  assert.ok(Math.abs(steadyWindow(cam, 3.6, 5.4)!.scale - 1.3) < 1e-6);
  assert.equal(steadyWindow(cam, 3, 5), null); // the move in is under it
  assert.equal(steadyWindow(cam, 1, 8), null); // whole at both ends, the zoom between them
  assert.equal(steadyWindow(cam, 5.5, 5.9), null); // the move out is under its end (from 5.6)
  assert.ok(steadyWindow(cam, 5.5, 5.61)); // (its first hundredth of a second moves nothing one can see)
  assert.deepEqual(steadyWindow([], 0, 30), { scale: 1, cx: 0.5, cy: 0.5 });
  // a thing followed on the picture, under a window held at 2× about the middle, then (from 1 s) the whole picture
  const win = (t: number) => (t < 1 ? { scale: 2, cx: 0.5, cy: 0.5 } : { scale: 1, cx: 0.5, cy: 0.5 });
  assert.deepEqual(keysSeen(win, 0, 1, [{ t: 0, x: 0.5, y: 0.5 }, { t: 0.5, x: 0.6, y: 0.45 }, { t: 1.5, x: 0.6, y: 0.45 }]), [{ t: 0, x: 0.5, y: 0.5 }, { t: 0.5, x: 0.7, y: 0.4 }, { t: 1.5, x: 0.6, y: 0.45 }]);
  // (at twice the speed a key 1 s into the source is half a second into the edit)
  assert.deepEqual(keysSeen(win, 0.2, 2, [{ t: 1, x: 0.6, y: 0.5 }]), [{ t: 1, x: 0.7, y: 0.5 }]);
});

test("notes: a mark is read through the camera where its op starts; a range note's zoom keeps its range; an area is never a line, a point's box stays in the frame", async () => {
  const { readNotes, loadNotes } = await import("../notes.ts");
  const { save, dirOf } = await import("../project.ts");
  const { versionTimeline } = await import("../overlays.ts");
  const p = proj(30);
  p.name = "notes-cam";
  p.artifact = "ar_cam";
  // the version the user watched: zoomed 1.25× about the middle from 18 to 22 s
  await applyOps(p, [{ op: "zoom", point: [0.5, 0.5], scale: 1.25, force: true, from: 18, to: 22 }]);
  save(p);
  fs.mkdirSync(path.join(dirOf(p.name), "versions"), { recursive: true });
  fs.writeFileSync(path.join(dirOf(p.name), "versions", "v1.json"), JSON.stringify({ version: 1, artifact: "ar_cam", duration: 30, W: 1920, H: 1080, fps: 30, timeline: versionTimeline(p), ops: p.ops, review: path.join(work, "gone.mp4") }));
  const head = { artifact: "ar_cam", version: 1, title: "T", duration: 30, width: 1920, height: 1080, fps: 30 };
  const file = path.join(work, "cam.sbnotes.json");
  fs.writeFileSync(file, JSON.stringify({ sbnotes: 2, ...head, notes: [
    { n: 1, at: 5, to: null, mark: "area", area: [0.4, 0.4, 0.2, 0.2], point: null, text: "circle this when the zoom is in" },
    { n: 2, at: 10, to: 12, mark: "point", area: null, point: [0.995, 0.004], text: "zoom here" },
    { n: 3, at: 20, to: null, mark: "area", area: [0.3, 0.5, 0.2, 0], point: null, text: "underline" },
    { n: 4, at: 14, to: null, mark: "area", area: [0.95, 0.2, 0.5, 0.1], point: null, text: "over the edge" },
  ] }));
  // an area drawn as a line has a hundredth of the frame to it; one past the edge ends at the edge
  const read = readNotes("/work/cam.sbnotes.json");
  assert.deepEqual(read.notes[2].area, [0.3, 0.5, 0.2, 0.01]);
  assert.deepEqual(read.notes[3].area, [0.95, 0.2, 0.05, 0.1]);
  const { p: q } = await loadNotes("/work/cam.sbnotes.json", 1);
  // each mark with the window its version showed there (the version's own camera, through its file)
  assert.deepEqual(q.notes!.list.map((n) => n.on), [[1, 0.5, 0.5], [1, 0.5, 0.5], [1.25, 0.5, 0.5], [1, 0.5, 0.5]]);
  assert.deepEqual(q.notes!.list[1].box, [0.9, 0, 0.1, 0.1]); // (a point in the corner: its box inside the frame)
  const boxAt = async (o: object) => {
    await applyOps(q, [{ op: "blur", box: "N1", for: 1, ...o }]);
    return q.ops.pop()!.box as number[];
  };
  // on the note's moment the picture is whole: as marked. Put where the zoom is held (the note's words asked), it is where the zoom shows that thing
  assert.deepEqual(await boxAt({ at: "N1" }), [0.4, 0.4, 0.2, 0.2]);
  assert.deepEqual(await boxAt({ at: 20 }), [0.375, 0.375, 0.25, 0.25]);
  // N3 was marked on the zoomed frame: on its own moment it is as marked, where the picture is whole it is smaller
  await applyOps(q, [{ op: "blur", box: "N3", at: "N3", for: 1 }]);
  assert.deepEqual(q.ops.pop()!.box, [0.3, 0.5, 0.2, 0.01]);
  await applyOps(q, [{ op: "blur", box: "N3", at: 5, for: 1 }]);
  assert.deepEqual(q.ops.pop()!.box, [0.34, 0.5, 0.16, 0.008]);
  // a zoom on a range note is the range's length, 2 s here, not a moment's stretched to fit its moves; a zoom at a moment is its moves and a good second
  await applyOps(q, [{ op: "zoom", point: "N2", at: "N2", scale: 1.2 }]);
  assert.deepEqual(opRange(place(q), q.ops.at(-1)!), [10, 12]);
  await applyOps(q, [{ op: "zoom", point: [0.5, 0.5], at: 26, scale: 1.2 }]);
  const r = opRange(place(q), q.ops.at(-1)!)!;
  assert.ok(Math.abs(r[1] - r[0] - (2 * q.ops.at(-1)!.ease + 1.2)) < 0.002, `${r}`);
});
