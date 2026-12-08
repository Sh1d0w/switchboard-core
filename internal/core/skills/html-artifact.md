---
name: html-artifact
description: Write an interactive HTML artifact (a dashboard or report with charts, a tool, a small game) that runs in the app's sandbox and can follow the app's theme
arguments: optional notes, e.g. "a snake game" or "chart of these numbers"
---

# Write an HTML artifact

An HTML artifact is one self-contained page, saved with `switchboard_artifact_create` (kind
`html`) and changed with `switchboard_artifact_update` (which replaces the whole content). The
desktop app and the Android app both show it live, with its scripts running, in a sandbox that
keeps it away from everything: plan the page for that sandbox, or it will break silently.
Notes the user added after `/html-artifact` come first.

## 1. What the sandbox allows

Allowed:
- Inline `<style>` and inline `<script>` (your own code, in the page).
- Images, fonts and audio as `data:` URIs (base64), inline `<svg>`, and `<canvas>` (2D).
- `requestAnimationFrame`, timers, pointer, touch and keyboard events, CSS animations.

Blocked (the call fails or is ignored; don't use it, and never let it stop the page):
- **Anything over the network**: no `<script src>`, CDN libraries, web fonts, `<img src="https:…">`,
  `fetch`, XHR, WebSocket, EventSource, iframes, Web Workers, WebRTC. Write everything inline.
- **`eval`, `new Function`, string timers (`setTimeout("…")`)**: blocked by the policy on both
  apps. Libraries that compile templates at run time won't work.
- **WebGL** (`getContext("webgl")` returns null): use the 2D canvas.
- **Storage**: `localStorage`, `sessionStorage` and IndexedDB are missing or blocked on at least
  one app (code that touches them unguarded throws and stops the whole script). Don't use
  them: keep state in variables. If you must, wrap every call: `try { … } catch (e) {}`.
- `alert`, `confirm`, `prompt` are cancelled; forms never submit (`form-action 'none'`): handle
  `submit` with `preventDefault()` and show the result in the page.
- Links don't navigate: the app only offers an http(s) link to the user, who decides.
- No access to the chat, its attachments, other artifacts, the server or the app. There is no
  bridge in either direction except the theme (below). Never ask the page to "send" anything.

Size: an artifact is at most 2 MB, and every update rewrites all of it (tokens). Aim for
50–150 KB. Base64 adds a third: draw with SVG or canvas rather than embedding big pictures.

## 2. Follow the app's theme (opt in)

A page that doesn't opt in is shown on a white background with its own look, as written.
Add this tag to the page's `<head>` to opt in (the name is what counts; write `content="app"`):

```html
<meta name="switchboard-theme" content="app">
```

The app then defines these CSS variables on `:root` before your own styles (so yours win), sets
`color-scheme`, and puts `data-sb-theme="dark"` or `"light"` on `<html>`. The view's background
becomes `--sb-bg`.

| Variable | Meaning |
|---|---|
| `--sb-bg` | page background |
| `--sb-surface`, `--sb-surface-2` | cards, panels; a raised layer |
| `--sb-line` | borders, dividers |
| `--sb-text`, `--sb-strong`, `--sb-muted` | body text; headings and emphasis; secondary text |
| `--sb-accent`, `--sb-on-accent`, `--sb-accent-soft` | buttons and highlights; text on the accent; a faint accent fill |
| `--sb-ok`, `--sb-warn`, `--sb-bad`, `--sb-info` | green, yellow, red, cyan: states and chart series |
| `--sb-magenta`, `--sb-blue`, `--sb-orange` | more chart series |
| `--sb-radius` | corner radius (px) |
| `--sb-font`, `--sb-mono`, `--sb-font-size` | UI font stack, monospace stack, body size |

Rules:
- **Always give a fallback**: `background: var(--sb-bg, #1a1b26)`. The page must also look right
  outside the app and before the theme lands.
- The palette is the user's and can be **light or dark**, with any accent: never hard-code a
  text colour against a theme background (or the reverse). Use the variables in pairs:
  `--sb-text` on `--sb-bg`/`--sb-surface`, `--sb-on-accent` on `--sb-accent`.
- For light/dark-only tweaks use `[data-sb-theme="light"] …` selectors, not
  `prefers-color-scheme` (the browser doesn't know the app's theme).
- **The theme can change while the page runs.** The app updates the variables in place (no
  reload) and fires a `sb-theme` event on `window`. CSS follows by itself; a canvas must re-read
  the colours: 

```js
let pal = {};
function readTheme() {
  const s = getComputedStyle(document.documentElement);
  const v = (n, d) => s.getPropertyValue(n).trim() || d;
  pal = { bg: v('--sb-bg', '#1a1b26'), fg: v('--sb-text', '#c0caf5'), accent: v('--sb-accent', '#7aa2f7') };
}
readTheme();
addEventListener('sb-theme', readTheme);
```

## 3. How to write it

- Start with `<!doctype html>`, `<meta charset="utf-8">`, a `<meta name="viewport"
  content="width=device-width, initial-scale=1">`, the theme tag, then one `<style>` and one
  `<script>` at the end of `<body>` (or `defer`-style: run after the DOM exists).
- **Responsive**: the desktop panel is narrow (often 400–700 px) and phones are narrower. Use
  flex/grid, `max-width: 100%`, relative units; no fixed widths over ~360 px. Size a canvas to
  its container (`ResizeObserver`) and scale it by `devicePixelRatio`.
- **Conservative CSS and JS**: Android uses the system WebView, which can be older. Avoid very
  new features (CSS nesting, `color-mix`, `:has` as a requirement); plain ES2019 is safe.
- **Input on both apps**: phones have no keyboard for a canvas. Use pointer events
  (`pointerdown/move/up`) so mouse and touch both work, add on-screen buttons for anything a
  key does, and set `touch-action: none` on a play area. Keyboard works on desktop after the
  user clicks the page: show "Click to start". Don't use Esc (the app uses it to close the
  panel).
- **Robust**: wrap optional features in `try`, never let one error stop the page, and show
  errors in the page rather than in the console (nobody sees the console).
- **Accessible**: real `<button>`s and `<label>`s, visible focus, enough contrast (the theme
  pairs above give it), text that says what a colour means.
- Keep state in variables. An `artifact_update` reloads the page and resets it: say so if a
  game's progress or a form's input will be lost.

## 4. Patterns

**Report or dashboard**: semantic HTML, cards on `--sb-surface` with `1px solid var(--sb-line)`
and `border-radius: var(--sb-radius, 8px)`; numbers in `--sb-strong`, labels in `--sb-muted`.

**Chart**: inline SVG built by your script (bars: `<rect>`, lines: `<polyline>`), series colours
from `--sb-accent`, `--sb-info`, `--sb-ok`, `--sb-warn`, `--sb-magenta`, `--sb-orange`. Put the
data in the page as a JS literal. Label the axes and give each series a legend entry.

**Tool or form**: inputs that compute and show the result at once in the page (a converter, a
calculator, a checklist). Nothing is sent anywhere.

**Game** (2D canvas):

```js
const cv = document.querySelector('canvas'), g = cv.getContext('2d');
let last = 0, running = false;
function frame(t) {
  const dt = Math.min(0.05, (t - last) / 1000); last = t;
  update(dt); draw();
  if (running) requestAnimationFrame(frame);
}
function start() { if (!running) { running = true; last = performance.now(); requestAnimationFrame(frame); } }
cv.addEventListener('pointerdown', e => { start(); /* steer by e.offsetX/e.offsetY */ });
addEventListener('keydown', e => { if (['ArrowUp','ArrowDown','ArrowLeft','ArrowRight',' '].includes(e.key)) { e.preventDefault(); start(); } });
```

Pause when the page is hidden (`visibilitychange`), use `dt` so speed doesn't depend on the
frame rate, and draw with the theme palette (`readTheme` above).

## 5. Before you save it

- Search your page for `http`, `src=` pointing at a file or the network (`data:` URLs are fine), `import`, `localStorage`, `sessionStorage`, `indexedDB`, `eval`, `new Function`, `webgl`:
  each must be gone or harmless.
- Check it works without the theme (fallbacks) and with it, light and dark.
- Give it a clear title. Tell the user in one line what it does and how to use it (click to
  start, the controls), and link it as `[Title](artifact:<id>)`.
