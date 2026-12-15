---
name: motion-video
description: Make a video: motion graphics cut to music (on its beats and drops), a lyric or kinetic-type video, an animated presentation or slides as a video, a promo, a showcase of an app or website from real footage of it, a visualizer, an explainer with annotated pictures or clips; edit it on request. Renders an MP4 with sound (switchboard_motion)
arguments: optional what the video is, e.g. "a 45 s vertical video for this song"
---

# Make a motion graphics video

`switchboard_motion` renders a **composition** (`video.js`: scenes, a theme, the music) frame by
frame into an MP4 with its sound. You don't write animation code: you pick layouts and fill in
the words, and every time can be a **music time** ("bar 5", "drop"), so the video lands on the
music by itself. You can't hear: the music's analysis (tempo, bars, sections, drops) is how you
know it. Notes the user added after `/motion-video` come first. Editing footage the user sent (a
talk, a screen recording: cuts, captions, zooms) is the `video-edit` skill, not this one.

## 1. Steps

1. **The music.** A file the user attached is in `/work/.attachments/<id>/<name>` (the message
   names it). No music given and the video should have some: ask, or make it silent and say so
   (you have no music library). Presentations and explainers can be silent.
2. **Start from a template:** `switchboard_motion` `new` with `name` (its folder:
   `/work/.scratch/motion/<name>/`), `template` (`music`, `presentation` or `promo`), `audio`,
   `title` and `lines` (the words the video says, short lines in order, a scene each). For a
   song: `music`, `vertical` for TikTok/Reels/Shorts, `wide` for YouTube or a screen. It writes
   `video.js` fitted to the song (a scene every two bars, the drop marked) and shows it to you.
3. **Make it the user's video:** edit `video.js`: their words in every scene (no `EDIT ME`
   left), the layouts and enters that suit each moment, the theme and colours they asked for.
4. **Look:** `stills` (no times: each scene and drop; or `times: ["drop", "bar 9", 21.5]`). It
   renders those moments in seconds and shows you a sheet. Check every frame (section 4).
   Fix `video.js` and look again until every frame is right.
5. **Render:** `render` (final). A 45 s 1080p video takes about two minutes; if the call
   returns "still rendering", call `render` again: it waits for the same render. You get the
   MP4, a sheet of frames from the video itself and a **sync check** (how many of its hits land
   on a beat; any still stretch). Look at all of it; fix and render again until it's right.
6. **Send it:** `switchboard_attach` the MP4 (`/work/.scratch/motion/<name>/out/<name>.mp4`).
   It plays in the chat with its sound. Say in a line or two what it shows and when (the drop,
   the sections).
7. **Edits** ("make the title bigger", "change the words at the drop", "use blue"): change
   `video.js` (the same file: the video lives there), `stills` at the moments you changed,
   `render`, attach the new MP4. Change only what was asked.

## 2. The composition

`video.js` is a JavaScript module: `export default { … }`.

```js
export default {
  size: "vertical",            // vertical 1080×1920 · wide 1920×1080 · square · portrait 1080×1350 · "1280x720"
  fps: 30,
  audio: { src: "/work/.attachments/ab12…/song.mp3", from: 0, to: 45, fadeIn: 0, fadeOut: 1.5, volume: 1 },
  duration: 30,                // default: the audio's length (or from/to); a silent video needs it (or a last scene's `to`)
  theme: "neon",               // or { base: "neon", accent: "#22d3ee", accent2: "#a3e635", bg: "#05050a" }
  background: { type: "mesh", react: true },
  overlay: ["grain", "vignette", { type: "hud", text: "TITLE" }],
  beat: { pulse: 0.02, flash: "drops", shake: "drops" },   // or beat: false (a calm video)
  transition: "cut",           // the default between scenes
  scenes: [ { layout: "title", from: "start", title: "…" }, … ],
};
```

**Times** — seconds (`12.5`), or music times: `"start"`, `"end"`, `"bar 5"` (bar 5's first beat),
`"beat 12"`, `"drop"` (the first drop), `"drop 2"`, `"section 3"`, and sums: `"drop - 1 beat"`,
`"bar 4 + 2 beats"`, `"bar 9 + 0.5s"`. Durations: `"2 beats"`, `"1 bar"`, `"0.5s"`. A time
starting with `+` counts from its scene's start (`"+2 beats"`).

**Scenes** run from `from` to `to`. `to` defaults to the next scene's `from` (the last: the end),
so give each scene a `from` only. Scenes without `from` share the time until the next one that
has one, cut on downbeats. Every scene can take: `transition` (how it comes in), `enter` (how
its words come in), `align` (`left`, `right`), `valign` (`top`, `bottom`), `color`, `background`
(a CSS colour or gradient behind that scene), `delay`, `exit` (`fade`, `rise`, `blur`…: its words
leave before the next scene), `annotations`.

`*word*` in any text takes the accent colour, `**word**` the second accent; `\n` breaks a line
(otherwise lines are balanced for you, as big as the frame allows).

### Layouts

| layout | what it shows | its fields |
|---|---|---|
| `title` | a big title | `title`, `kicker` (small line above), `subtitle`, `enter`, `size` |
| `words` | kinetic type: a word (or phrase) at a time, big, on the music | `words: ["NO","SLEEP","TONIGHT"]` (or `text`), `every` (`beat`, `half beat`, `2 beats`, `bar`, `onset`), `mode` (`replace` one at a time, `stack` lines adding up), `style` (`echo` outlined copies, `outline`, `box`, `plain`), `invert` (`bars`: the frame fills with the accent on downbeats; `alternate`; `[2,5]`), `colors` |
| `text` | a statement, word by word | `text`, `every` (a word per beat: on the music), `enter`, `big: false` (body size) |
| `list` | points appearing in turn | `title`, `items: [...]`, `every` (default `bar`), `numbered` |
| `stat` | a number counting up | `value`, `prefix`, `suffix`, `decimals`, `label`; or `stats: [{value, label, …}, …]`; `count` (how long: `"2 beats"`) |
| `chart` | an animated chart | `type` (`bar`, `line`, `donut`, `pie`), `title`, `data: [{label, value}]`, `prefix`, `suffix`, `every` |
| `quote` | a quotation | `text`, `author` |
| `image` | a picture, slowly moving | `src`, `fit` (`cover`, `contain`), `motion` (`in`, `out`, `left`, `right`, `up`, `down`, `none`), `caption`, `zoom: {x, y, w, h, at, until}` (into a region), `annotations`, `crop: {x, y, w, h}` (show only that region), `device` (`browser`, `phone`, `window`: in a window floating on the background, tilted as it comes in; `url` for the browser's bar, `title` above it, `tilt: false`), `full: false` (framed) |
| `video` | a clip | `src`, `trim: [start, end]` (seconds of the clip; several scenes can cut one clip), `speed`, `fit`, `caption`, `zoom`, `annotations`, `crop`, `device`, `url`, `title` (the clip's sound isn't used) |
| `split` | picture and text side by side | `image`, `kicker`, `title`, `text`, `flip` |
| `cards` | cards popping in | `title`, `items: [{title, text}]`, `columns`, `every` |
| `code` | code typed out | `code`, `title`, `typeFor` (`"4 bars"`), `size` |
| `captions` | timed lines (lyrics, a voice-over) | `lines: [{at: "bar 3", text}, …]` (or strings, a bar each), `position` (`bottom`, `center`), `size` |
| `visualizer` | bars dancing to the music | `title`, `style` (`mirror`, `bars`, `circle`), `bars` (how many) |
| `countdown` | 3, 2, 1, GO on the beats | `count`, `go`, `every` |
| `outro` | the end card | `title`, `subtitle`, `cta` (a button), `handle` |
| `html` | anything else (section 3) | `html`, `css`, `setup(h)`, `update(h)` |

**enter** (how words come in): `rise`, `mask` (up from behind a line), `slam` (from huge, lands
on its time), `pop`, `zoom`, `blur`, `fade`, `left`, `right`, `drop`, `flip`, `skew`, `stretch`,
`spin`, `glitch`, `type` (letter by letter), `tracking` (letters close in). Impact enters (`slam`,
`pop`, `zoom`) start a hair early so they **land** on the beat.

**transition** (how a scene comes in, on its `from`): `cut`, `flash` (white flash), `glitch`,
`panel` / `panel-up` (an accent panel sweeps across), `fade`, `zoom`, `zoom-out`, `slide-left`,
`slide-right`, `slide-up`, `slide-down`, `wipe`, `wipe-up`, `circle`, `blur`, `spin`, `whip`.
Length: `transition: { type: "zoom", duration: "2 beats" }` (default one beat).

**background** `type`: `solid`, `gradient`, `mesh` (glowing colour blobs), `aurora`, `grid`
(a synthwave floor stepping on the beats), `dots`, `rays`, `particles`, `waves`, `image` (`src`,
`dim`); `react: true` moves it with the bass.

**overlay**: `grain`, `vignette`, `scanlines`, `letterbox`, `progress`, `frame`,
`{ type: "hud", text }` (corner marks, the bar and beat, the time, the tempo),
`{ type: "handle", text, corner }`.

**beat** (the camera): `pulse` (a punch on each beat, 0.01–0.04), `on` (`beat`, `bar`, `onset`),
`flash`, `shake`, `glitch` (each `"drops"`, `"bars"`, `"beats"` or a list of times).

**Themes** (display face / text face): `neon` (black, hot pink, cyan; Bebas Neue caps / Inter),
`retro` (synthwave; Bebas Neue, wide / Inter), `sunset` (Montserrat ExtraBold caps / Montserrat),
`poster` (yellow, black, red; League Spartan caps / Inter), `mono` (black, white, red; Inter
Display / Inter), `swiss` (paper, black, red; tight Helvetica: Nimbus Sans), `editorial` (cream;
P052 italics / Lato), `pastel` (Comfortaa / Manrope), `ocean` (Manrope), `clean` (white, blue:
slides; Inter Display / Inter), `midnight` (navy, periwinkle; Sora / Inter), `terminal` (black,
green; JetBrains Mono).
The video is drawn offline by Switchboard's renderer (the tool's own: not a browser, and not
yours to run; your browser is the chat's): fonts, pictures and clips come from this
machine (`/work`, a font file through `css`), never from a URL (a web font or a remote picture
never loads). Fonts installed: Inter, Inter Display, Montserrat, Lato, Open Sans, Manrope, Sora, Bebas Neue
(capitals only), League Spartan, Comfortaa, JetBrains Mono, Courier Prime, Noto Color Emoji
(emoji show in colour), and the URW faces: Nimbus Sans (Helvetica), Nimbus Sans Narrow, URW Gothic,
P052 (Palatino), C059, plus DejaVu. Another family: a theme override names it, a CSS font list
ending in a fallback, e.g. `theme: { base: "clean", display: '"Manrope", sans-serif', font:
'"Lato", sans-serif', weight: 800, upper: true }` (`display` the big type, `font` the rest,
`mono` code; `weight`, `tracking`, `upper` the display's); a font file of the user's works with
`css: "@font-face{…}"` and its family in `display`/`font` (a font that doesn't load, or not in 4 s, is
dropped: its fallback is drawn, and the result says "font X didn't load"). Sora and League Spartan have no
Cyrillic or Greek, Montserrat and Bebas Neue no Greek: the themes fall back to a face of the same
kind; in an override, follow such a face with Inter or Manrope (both cover them).
Emoji are in colour: those that are emoji by default (😀 🚀 ⚡ ✅ ❌ ❓ ❗ ⭐ ⭕ ➕ ➖ ⬛ ⬜ ◾ ⚫ ⚪
⌛ ⏰ ☕ ⚽ ✨ ✊), ❤ ☀ ✈ ❄, and any symbol followed by U+FE0F (⚠️ ▶️ ✔️ ➡️ ☁️ ⚙️ ♥️) or a
keycap (1️⃣ #️⃣); without U+FE0F, ✓ ✔ → • — ★ ☆ © stay text in the theme's face.

### Annotations (on pictures, clips and any scene)

```js
{ layout: "image", src: "/work/.scratch/shot.png", fit: "contain", annotations: [
  { type: "circle", x: 640, y: 210, w: 180, h: 60, at: "+1 beat", text: "New button" },
  { type: "arrow", from: [300, 700], to: [610, 260], at: "+2 beats" },
  { type: "box", x: 40, y: 400, w: 500, h: 120, at: "+3 beats", until: "+6 beats" },
  { type: "highlight", x: 60, y: 520, w: 420, h: 40, at: "+4 beats" },
  { type: "spotlight", x: 600, y: 180, w: 240, h: 90, at: "+5 beats" },
  { type: "label", x: 900, y: 120, text: "2× faster", at: "+6 beats" },
  { type: "number", x: 120, y: 80, text: "1" },
] }
```

On a picture or clip, x/y/w/h are **its own pixels** (as in the file: measure them on it); on
other scenes, the frame's. `zoom: { x, y, w, h, at, until }` flies the camera into a region.

### Showing an app (a product video, a feature tour)

Show the real app working: video of it being used, never stills of it, and only what it really
does (read its code; don't show a feature it doesn't have).

1. **Plan it first, in your todo list**: analyse the music, then a shot list on its sections:
   the hook (0–2 s: the app's name and its promise), one shot per feature in the order a new
   user meets them, the biggest moment on the drop, the end card. For each shot: what the
   viewer sees happen, the data it needs on screen, the flow that films it, and its bars. Keep
   it to 3–5 features; a 30–45 s video can't show everything.
2. **Set the stage**: a demo copy of the app with mock data that looks real (real-sounding
   tasks, names, numbers; the state each shot starts from), not the user's data and not
   "test 1". Leave the repository as it is unless the user asked.
3. **Film each flow** with `switchboard_record`: start the app's server in the background, then
   a Node script with `/sb/runner/browser.ts` drives it in the chat's browser. For a vertical video, `size: "1080x1920"`
   and `open(url, { zoom: 2.77 })` (its phone layout, filling the screen, sharp); for a wide one
   `size: "1920x1080"`, `zoom: 1.5`. `type("input", "Buy milk")`, `press("Enter")`,
   `click("text=Buy milk")`, `wait(600)` between steps so each one reads, deliberate like a demo. A clip a shot
   (or one with the times of each step noted). Look at each recording's frames; film again
   until every step reads.
4. **Find the moments**: when each step happens in the clip (the recording's sheet shows its
   times) and where things are (its last frame is at full size: measure x/y on it, or take a
   frame with `ffmpeg -ss 3.2 -i clip.mp4 -frames:v 1 f.png`).
5. **Cut it to the music**: a `video` scene a step, `trim` to that step, `speed` to fit its
   bars, in a `device` (`phone` for a phone layout, `browser` with a `url` for a website),
   `crop` to the part of the screen that matters (the app's content, not the empty page under
   it: the bigger the app is in the frame, the better it reads on a phone), a short `title` above
   it saying what it shows ("Add it in one line"), a `zoom` into the detail as it happens (the
   count going up), an annotation or two. Between them: the hook (the app's name, its promise,
   big), the feature names on the beat, an `outro` with what to do (`cta`).
6. **Look and polish**: stills at every shot, then the render; fix whatever reads badly (text
   too small on a phone, a step cut off, a dead moment) and render again.

```js
{ layout: "video", from: "bar 3", src: "/work/.scratch/recordings/add.mp4", trim: [1.2, 4.6],
  device: "phone", crop: { x: 0, y: 0, w: 1080, h: 1200 }, title: "Add it in *one line*",
  zoom: { x: 700, y: 40, w: 340, h: 120, at: "+2 beats", until: "+5 beats" } },
```

## 3. Your own scene (`html`)

When no layout fits: your own HTML and CSS, set for each frame by `update(h)`. Everything must
come from the time (`h.t`), never from timers: the video is rendered frame by frame. CSS
`@keyframes` animations in it run on the video's time from the scene's start.

```js
{ layout: "html", from: "bar 9",
  html: `<div class="ring"></div><h1>OUT NOW</h1>`,
  css: `.ring{position:absolute;left:50%;top:50%;width:600px;height:600px;margin:-300px;border:12px solid var(--accent);border-radius:50%}
        h1{font:900 160px var(--display);color:var(--fg)}`,
  update: (h) => { h.$(".ring").style.transform = `scale(${1 + 0.3 * h.beat()})`; h.enter(h.$("h1"), "slam", "+1 beat"); } }
```

`h`: `t` (the video's time), `lt` (since the scene's start), `p` (0–1 through the scene), `dur`,
`W`, `H`, `u` (1% of the short side), `theme`, `$`/`$$` (querySelector), `beat()` (1 on each beat,
fading), `bar()`, `level("low" | "mid" | "high" | "energy")` (0–1, the music now), `bands(n)` (n
spectrum levels), `time(x)`, `every(x)`, `since(x)`, `ease.out/inOut/back/elastic/outExpo`,
`clamp`, `lerp`, `enter(el, name, at, dur)`. CSS variables: `--fg --bg --accent --accent2
--muted --display --font --mono --u`.

## 4. What makes it good

Look at every still and sheet as the viewer would, and fix what fails:

- **On the music.** Cuts on downbeats (`"bar N"`), words on beats (`every: "beat"`), the biggest
  moment on the drop (`transition: "flash"`, `invert: "bars"`, `slam`), calm parts calmer
  (`blur`, `mask`, `fade`, `every: "bar"`). The sync check should say most hits are on a beat;
  a still stretch over 2–3 s in a music video needs motion.
- **Few words, big.** A kinetic scene: one to three words at a time. A title: two to five words.
  Never a paragraph in a music video. Text fills the frame's width; nothing runs off the edge or
  overlaps.
- **Pace.** A scene every one or two bars (2–5 s); faster in the high sections, slower in the
  low. Vary layouts and enters from scene to scene; repeat a look only on purpose (the hook).
- **One look.** One theme for the whole video; the accent on the one word that matters; strong
  contrast (light on dark or dark on light). A custom colour: `theme: { base: "neon", accent: … }`.
- **Start strong, end clean.** Something on screen from the first frame; the title or the hook
  in the first two seconds; an `outro` to the end of the music.
- **Their content, exactly.** The user's words, names and spelling; no placeholder left; no
  facts you made up (numbers on a chart come from the user or say they're examples).

`render` with `quality: "draft"` (half size, 15 fps) is a quick check of the timing on a long
video; the final render is the one you send. The composition and its renders stay in
`/work/.scratch/motion/<name>/` (`video.js`, `out/`, `stills/`): keep editing that file for
changes. A video the user wants kept in a repository: copy `video.js` and the MP4 there and
commit them.
