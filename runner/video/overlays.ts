// switchboard_video: what the ops lay over the timeline, placed in the edit's time: the libass
// events (text, callouts, captions, title cards' words), the punch-ins, the blurs and patches, the
// pictures and clips laid over the picture. Built from the project for a render, a look, show and
// the checks alike, so what the model reads is what is rendered.

import fs from "node:fs";
import { callout, metrics, textEvents, type Ev } from "./ass.ts";
import { captionEvents } from "./captions.ts";
import { opRange, type Op, type Placed, type Project, type Source } from "./project.ts";

export type Zoom = { id: string; a: number; b: number; scale: number; cx: number; cy: number; ease: number; track?: { t: number; x: number; y: number }[] };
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
};
export type Shade = { id: string; a: number; b: number; eq: string };

export type Graphics = {
  evs: Ev[];
  zooms: Zoom[];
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
  const g: Graphics = { evs: [], zooms: [], patches: [], layers: [], shades: [], lost: [], placed: new Map() };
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
        g.evs.push(...callout({ id: o.id, shape: o.shape, box: o.box, tail: o.tail, tip: o.tip, color: o.color || p.accent, label: o.label, animate: o.animate, exit: o.exit, start: a, end: Math.max(b, a + 0.2) }, W, H, p.fps));
        break;
      case "text":
        g.evs.push(...textEvents({ text: o.text, sub: o.sub, style: o.style, pos: o.pos, start: a, end: Math.max(b, a + 0.3), plate: o.plate, anim: o.anim, color: o.color || p.accent }, W, H, p.fps));
        break;
      case "zoom":
        g.zooms.push({ id: o.id, a, b, scale: o.scale, cx: o.center[0], cy: o.center[1], ease: o.ease, track: o.track ? shiftTrack(o.track, pl, o) : undefined });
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
          box: o.box, fit: o.fit ?? "fit", opacity: o.opacity ?? 1, push: !!o.push,
        });
        break;
      }
      case "color":
        g.shades.push({ id: o.id, a, b, eq: o.eq });
        break;
    }
  }
  g.evs.push(...cardEvents(p, pl, W, H));
  g.evs.push(...captionEvents(p, pl, W, H, g));
  void m;
  return g;
}

/** A tracked path, from its source times to edit times (it moves with the stretch it follows). */
function shiftTrack(track: { t: number; x: number; y: number }[], pl: Placed[], o: Op) {
  const r = opRange(pl, o);
  if (!r || !o.from) return undefined;
  // the track's times are seconds after the op's start in the source: the same after it in the edit (at its rate)
  const seg = pl.find((s) => s.src === o.from!.src && o.from!.t >= s.a - 1e-6 && o.from!.t <= s.b + 1e-6);
  const rate = seg?.rate || 1;
  return track.map((k) => ({ t: r[0] + k.t / rate, x: k.x, y: k.y }));
}
