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
const { ribbon, circleMark, rng } = await import("../sketch.ts");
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
