// switchboard_video: what the ops lay over the timeline, placed in the edit's time: the libass
// events (text, callouts, captions, title cards' words), the punch-ins, the blurs and patches, the
// pictures and clips laid over the picture. Built from the project for a render, a look, show and
// the checks alike, so what the model reads is what is rendered.

import fs from "node:fs";
import { callout, frameEdge, metrics, textEvents, type Ev } from "./ass.ts";
import { cameraPath, type CamSeg, type CamZoom } from "./camera.ts";
import { captionEvents } from "./captions.ts";
import { opRange, place, timelineOf, type Op, type Placed, type Project, type Source } from "./project.ts";

export type Zoom = CamZoom;
export type Patch = { id: string; a: number; b: number; box: number[]; how: "blur" | "pixelate" | "patch" | "color"; color?: string; track?: { t: number; x: number; y: number }[] };
export type Layer = {
  id: string;
  a: number;
  b: number;
  file: string;
  demux: string;
  still: boolean;
  srcT: number; // where in the clip it starts
  as: "cutaway" | "pip" | "image" | "logo";
  box: number[]; // where, in fractions of the frame
  fit: "fill" | "fit" | "blur-fill";
  opacity: number;
  push: boolean;
  fadeOut?: boolean; // a dissolve's outgoing clip: fades out over its length
  aspect?: number; // its picture's width / height
  inPlace?: boolean; // made from the footage itself (stabilized, repaired, frozen, a dissolve's outgoing clip): it takes the footage's place, under the colour, the punch-ins and the graphics, turned and reframed as the footage is
};
export type Shade = { id: string; a: number; b: number; eq: string };

export type Graphics = {
  evs: Ev[];
  zooms: Zoom[];
  camera: CamSeg[]; // the zooms and crops as one path of the picture's window (camera.ts)
  patches: Patch[];
  layers: Layer[];
  shades: Shade[];
  lost: Op[]; // ops on stretches that were cut
  placed: Map<string, [number, number]>; // each op's edit range
};

/** A card's words: its title and subtitle over the background, for as long as the card lasts. */
function cardEvents(p: Project, pl: Placed[], W: number, H: number): Ev[] {
  const out: Ev[] = [];
  for (const s of pl) {
    const src = p.sources.find((x) => x.id === s.src);
    if (src?.kind !== "card" || !src.card) continue;
    out.push(...textEvents({ text: src.card.text, sub: src.card.sub, style: "title", start: s.t0, end: s.t1, plate: false, color: p.accent }, W, H, p.fps));
  }
  return out;
}

export function build(p: Project, pl: Placed[], W: number, H: number): Graphics {
  const g: Graphics = { evs: [], zooms: [], camera: [], patches: [], layers: [], shades: [], lost: [], placed: new Map() };
  const m = metrics(W, H);
  for (const o of p.ops) {
    const r = opRange(pl, o);
    if (!r) {
      g.lost.push(o);
      continue;
    }
    g.placed.set(o.id, r);
    const [a, b] = r;
    switch (o.op) {
      case "callout":
        g.evs.push(...callout({ id: o.id, shape: o.shape, box: o.box, tail: o.tail, tip: o.tip, color: o.color || (o.style === "glow" ? undefined : p.accent), style: o.style, label: o.label, animate: o.animate, exit: o.exit, room: o.room, track: o.track ? shiftTrack(o.track, pl, o) : undefined, start: a, end: Math.max(b, a + 0.2) }, W, H, p.fps));
        break;
      case "text":
        g.evs.push(...textEvents({ text: o.text, sub: o.sub, style: o.style, pos: o.pos, start: a, end: Math.max(b, a + 0.3), plate: o.plate, anim: o.anim, color: o.color || p.accent }, W, H, p.fps));
        break;
      case "zoom":
        g.zooms.push(zoomOf(o, pl, a, b));
        break;
      case "blur":
      case "cover":
        g.patches.push({ id: o.id, a, b, box: o.box, how: o.how, color: o.color, track: o.track ? shiftTrack(o.track, pl, o) : undefined });
        break;
      case "image":
      case "overlay": {
        const src: Source | undefined = p.sources.find((x) => x.id === o.src);
        if (!src || !fs.existsSync(src.file)) {
          g.lost.push(o);
          break;
        }
        g.layers.push({
          id: o.id, a, b, file: src.kind === "video" && src.ready && fs.existsSync(src.ready) ? src.ready : src.file, demux: src.kind === "video" && src.ready && fs.existsSync(src.ready) ? "mov" : src.demux, still: src.kind === "image", srcT: o.srcT ?? 0, as: o.as ?? "logo",
          box: o.box, fit: o.fit ?? "fit", opacity: o.opacity ?? 1, push: !!o.push, aspect: src.w / Math.max(1, src.h),
          inPlace: ["repair", "stabilize", "freeze"].includes(o.made),
        });
        break;
      }
      case "color":
        for (const eq of o.eqs ?? (o.eq ? [o.eq] : [])) g.shades.push({ id: o.id, a, b, eq });
        break;
      case "transition":
        transition(p, pl, o, a, W, H, g);
        break;
    }
  }
  g.camera = cameraPath(g.zooms, cutsOf(pl));
  g.evs.push(...cardEvents(p, pl, W, H));
  g.evs.push(...captionEvents(p, pl, W, H, g));
  void m;
  return g;
}

const zoomOf = (o: Op, pl: Placed[], a: number, b: number): Zoom => ({ id: o.id, a, b, scale: o.scale, cx: o.center[0], cy: o.center[1], ease: easeOf(o), crop: !!o.crop, blur: !!o.blur, track: o.track ? shiftTrack(o.track, pl, o) : undefined });
/** Where the edit goes to another shot: another source, or another place in the same one. */
const cutsOf = (pl: Placed[]) => pl.filter((s, i) => i > 0 && (s.src !== pl[i - 1].src || Math.abs(s.a - pl[i - 1].b) > 0.0015)).map((s) => s.t0);

/**
 * The camera's path of a project as it stands (what a render draws): for a version's timeline,
 * so a note's mark on its frame is read on the picture, and for fitting a mark under a zoom.
 */
export function cameraOf(p: Project, pl: Placed[]): CamSeg[] {
  const zooms: Zoom[] = [];
  for (const o of p.ops) {
    const r = o.op === "zoom" ? opRange(pl, o) : null;
    if (r) zooms.push(zoomOf(o, pl, r[0], r[1]));
  }
  return cameraPath(zooms, cutsOf(pl));
}

/**
 * The timeline kept with a render and its version: the segments and the framing ops, and the
 * camera's path as that render drew it (a note's mark on that version's frame is read through
 * it, notes.ts). A version kept before the path was has no `camera`.
 */
export const versionTimeline = (p: Project) => ({ ...timelineOf(p), camera: cameraOf(p, place(p)) });

/**
 * How long a zoom's moves last: what the op was given (`eased`; 0 is a cut), or null: as long as
 * each move is far (camera.ts). A zoom without `eased` has the default's length written in `ease`
 * for what reads it (the apps' mapping of notes); 0.4, what every zoom had before the camera, is
 * read as the default too.
 */
const easeOf = (o: Op): number | null => (!(o.ease > 0.001) ? 0 : o.eased ? o.ease : null);

/** A tracked path, from its source times to edit times (it moves with the stretch it follows). */
function shiftTrack(track: { t: number; x: number; y: number }[], pl: Placed[], o: Op) {
  const r = opRange(pl, o);
  if (!r || !o.from) return undefined;
  // the track's times are seconds after the op's start in the source: the same after it in the edit (at its rate)
  const seg = pl.find((s) => s.src === o.from!.src && o.from!.t >= s.a - 1e-6 && o.from!.t <= s.b + 1e-6);
  const rate = seg?.rate || 1;
  return track.map((k) => ({ t: r[0] + k.t / rate, x: k.x, y: k.y }));
}

/** A transition at a cut: a dissolve (the outgoing clip goes on under the incoming one, fading out) or a dip to black or white (frame-stepped events over everything). */
function transition(p: Project, pl: Placed[], o: Op, t: number, W: number, H: number, g: Graphics) {
  const i = pl.findIndex((s) => Math.abs(s.t0 - t) < 1e-3);
  if (i <= 0) return;
  const prev = pl[i - 1];
  const len = Math.min(o.for ?? 0.5, pl[i].t1 - pl[i].t0);
  const src = p.sources.find((x) => x.id === prev.src);
  let kind = o.kind;
  if (kind === "dissolve" && (!src || src.kind !== "video" || prev.hold || (prev.rate && prev.rate !== 1))) kind = "dip-black"; // (a card or a still before: a dip reads the same)
  if (kind === "dissolve") {
    const file = src!.ready && fs.existsSync(src!.ready) ? src!.ready : src!.file;
    g.layers.push({ id: o.id, a: t, b: t + len, file, demux: src!.ready && fs.existsSync(src!.ready) ? "mov" : src!.demux, still: false, srcT: prev.b, as: "cutaway", box: [0, 0, 1, 1], fit: (prev.fit as Layer["fit"]) ?? "fill", opacity: 1, push: false, fadeOut: true, aspect: src!.w / Math.max(1, src!.h), inPlace: true });
    return;
  }
  const col = kind === "dip-white" ? "&HFFFFFF&" : "&H000000&";
  const half = len / 2;
  const n = Math.max(1, Math.round(half * p.fps));
  const rect = `m 0 0 l ${W} 0 l ${W} ${H} l 0 ${H}`;
  const edge = frameEdge(t, p.fps); // (a step a frame: its edges between frames, ass.ts)
  for (let k = -n; k < n; k++) {
    // in to full over the half before the cut, out over the half after (an ease each way)
    const x = k < 0 ? (k + n + 1) / n : 1 - (k + 0.5) / n;
    const e = x * x * (3 - 2 * x);
    const al = Math.round(255 * (1 - Math.max(0, Math.min(1, e))));
    g.evs.push({ layer: 90, start: edge(k), end: edge(k + 1), style: "Shape", text: `{\\an7\\pos(0,0)\\1c${col}\\1a&H${al.toString(16).padStart(2, "0").toUpperCase()}&\\bord0\\shad0\\p1}${rect}{\\p0}` });
  }
}
