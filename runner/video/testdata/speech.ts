// The prototype's test, in the tool: a raw take with six planted mistakes (dead air before the
// first word, a false start retaken, a 3.3 s pause, a second false start retaken, a 2.2 s pause,
// dead air after the last word). auto must remove all six and clip no word. Needs the chat image
// (whisper.cpp and its models). Env: SB_WORK_DIR (raw.mp4 in it), HOME. Prints one JSON line.
import fs from "node:fs";
import path from "node:path";
import { video } from "../tool.ts";
import { envelope, mono16, silences } from "../speech.ts";
import { phrasesOf } from "../transcript.ts";
import { load, place } from "../project.ts";

const work = process.env.SB_WORK_DIR!;
const raw = process.env.SB_RAW || "/work/raw.mp4";
process.env.SB_VIDEO_WAIT = "280";
const out: any = {};
const t = (k: string, r: any) => (out[k] = { text: r.text, isError: r.isError });
const until = async (args: any, again: RegExp, tries = 12) => {
  let r: any;
  for (let i = 0; i < tries; i++) {
    r = await video(args);
    if (r.isError || !again.test(r.text)) break;
  }
  return r;
};

const t0 = Date.now();
t("new", await video({ action: "new", project: "raw", sources: [raw], title: "Thank you" }));
t("transcript", await until({ action: "transcript", project: "raw" }, /call transcript again/i));
out.speechSecs = Math.round((Date.now() - t0) / 1000);
t("auto", await video({ action: "auto", project: "raw", goal: "clean" }));
t("show", await video({ action: "show", project: "raw" }));
const t1 = Date.now();
t("render", await until({ action: "render", project: "raw" }, /call render again/i));
out.renderSecs = Math.round((Date.now() - t1) / 1000);

const p = load("raw");
const pl = place(p);
const phs = phrasesOf(p);
const kept = (s: number, e: number) => pl.some((x) => !x.hold && x.a <= s && x.b >= e);
const keptAt = (t: number) => pl.some((x) => !x.hold && x.a <= t && x.b > t);
out.phrases = phs.map((x) => ({ id: x.id, s: x.s, e: x.e, text: x.text, flags: x.flags, kept: x.words.filter((w) => keptAt((w.s + w.e) / 2)).length, of: x.words.length }));
// the false starts: phrases the transcript marks as retaken later ("I wanted to share this" then the
// full take; "the event was so seamless the threads and the streams" then the full take)
const falseStarts = phs.filter((x) => x.flags.some((f) => f.startsWith("retake->")));
out.falseStarts = falseStarts.map((x) => ({ id: x.id, text: x.text, anyKept: x.words.some((w) => keptAt((w.s + w.e) / 2)) }));
const count = (re: RegExp) => phs.flatMap((x) => x.words).filter((w) => re.test(w.w) && keptAt((w.s + w.e) / 2)).length;
out.keptTakes = { wanted: count(/^wanted/i), seamless: count(/^seamless/i) };
// every other word plays, whole (to within 50 ms at its ends: whisper's word times are no finer,
// and a word it ends where the next begins often ends earlier in the sound)
const dropped: string[] = [];
for (const x of phs) {
  if (falseStarts.includes(x)) continue;
  for (const w of x.words) if (!kept(Math.min(w.s + 0.05, (w.s + w.e) / 2), Math.max(w.e - 0.05, (w.s + w.e) / 2))) dropped.push(`${x.id} "${w.w}" ${w.s}–${w.e}`);
}
out.droppedWords = dropped;
out.segs = pl.map((x) => [x.a, x.b]);
out.duration = pl.length ? pl[pl.length - 1].t1 : 0;
// the result's sound: no pause over 1.0 s, speech from the start, no dead air at the end
if (p.render?.file) {
  const wav = path.join(work, "check16.wav");
  await mono16(p.render.file, wav);
  const E = envelope(wav);
  const sil = silences(E, 0.25);
  out.longPauses = sil.filter(([a, b]) => b - a > 1.0).map(([a, b]) => [a, b]);
  out.leadSilence = sil.length && sil[0][0] < 0.05 ? sil[0][1] : 0;
  const end = E.env.length / 100;
  const last = sil[sil.length - 1];
  out.tailSilence = last && last[1] >= end - 0.05 ? end - last[0] : 0;
  out.checks = p.render.checks;
  fs.rmSync(wav, { force: true });
}
console.log(JSON.stringify(out));
process.exit(0);
