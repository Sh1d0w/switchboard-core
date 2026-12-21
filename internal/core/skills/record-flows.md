---
name: record-flows
description: Show a change on screen as proof: pick a screenshot or a video, drive any app (web page, desktop or Qt app, emulator, game) on a virtual screen with clicks, typing, keys, scrolls and drags, record the flow with switchboard_record, look at it, attach it
arguments: optional what to show, e.g. "the drawer opening and closing"
---

# Show a change on screen

The user judges your work by what you show them. Show the **result as it is now**, after your
last change, and **look at it yourself before you send it**: a blank page, an error, a cut-off
layout or the wrong state sent as proof costs the user a round trip.

## 1. Screenshot or video?

- **Screenshot**: how something **looks**: a colour, a layout, text, an icon, a static screen.
  One per state that matters (before and after, light and dark, phone and desktop).
- **Video** (`switchboard_record`): how something **behaves**: opening and closing (a drawer, a
  dialog, a menu), clicking through steps, typing into a form, navigation, drag and drop,
  scrolling, an animation, a bug's steps to reproduce and the fix. Add a screenshot of the end state
  when one detail matters.
- When in doubt, and the task names an action ("when I click…", "opens", "closes", "after
  adding"), record a video.

## 2. Plan the flow

Write down the steps the user asked about, in order, from a clean start, and what each one should
show. Keep it short: 5–30 s. Pause about 1 s on every state the viewer must read (`wait(1000)`,
`sleep 1`), between steps and between tests: the viewer should see each result before the next
step starts. Don't rush through it, and don't leave long idle stretches.

`switchboard_record` paces the video for viewing too: the state after each step stays on screen at
least 0.7 s, 1.5 s before the next window (one test's window closing, the next one's opening) and
at the end; the changes play at their own speed, and the empty screen between two windows is cut.
Pacing only holds what your flow shows: steps with no pause between them (three clicks in a row,
nothing settling in between) are one change. `browser.ts` pauses 0.7 s after each action while
recording and types at a readable speed; in your own scripts pause after each step (`sleep 0.7`)
and longer between tests. `pace: false` records real time, when speed is the point: nothing is
held or cut, and neither `browser.ts` nor Qt Test get the pacing pauses.

Start what the app needs in the background first (its server, a database), and wait for it:

```sh
mkdir -p /work/.scratch
cd /work/app && setsid nohup python3 -m http.server 8000 > /work/.scratch/server.log 2>&1 < /dev/null &
```

then `switchboard_wait_for` with `port: 8000`.

## 3a. A web app: `/sb/runner/browser.ts`

A Node script drives the chat's browser (Switchboard runs it beside the chat: nothing to
install, and don't install one). Under `switchboard_record` the browser films the page at the
recording's size and a pointer glides to every click; run alone nothing is filmed, for
screenshots. Each `open()` gets a fresh browser profile of its own, closed with the page. A
`file://` page works too, with the files in its folder (anywhere in `/work` for a page there). In a chat without a browser (the project turned it off, or its
machine can't run one) `open()` says so: then say you couldn't show the page, and why; graphics,
motion videos and HTML to PDF still work there (Switchboard's renderer in the image draws those,
offline: it is those tools', never a browser for you to run or to point Playwright at).

```js
// /work/.scratch/flow.mjs
import { open } from "/sb/runner/browser.ts";
const page = await open("http://127.0.0.1:8000");   // waits for the page to load
await page.wait(1000);                                // the start state
await page.click("#menu");                            // CSS selector, or "text=Settings"
await page.waitFor(".drawer.open");
await page.wait(1000);
await page.press("Escape");
await page.wait(1000);
await page.type("#title", "Buy milk");               // clicks the field, types visibly
await page.press("Enter");
await page.scroll(400);                               // the page, by pixels
await page.wait(1000);
await page.close();                                   // prints the page's errors, if any
```

Also: `hover(t)`, `dblclick(t)`, `click(t, {button: "right"})`, `drag(from, to)`,
`select("#sort", "Newest")`, `visible(t)`, `text(t)`, `eval(js)`,
`screenshot(path, {fullPage: true})`, `goto(url)`. `open(url, {mobile: true})` gives a phone
(390×844, touch: record with `size: "390x844"`), `{dark: true}` the dark scheme.
`open(url, {zoom: 2.77})` with `size: "1080x1920"` fills a vertical screen with the phone layout,
sharp (footage for a vertical video).
`page.errors` lists the page's exceptions and failed requests: a flow with errors isn't done.

Record it:

```
switchboard_record  command: "node /work/.scratch/flow.mjs"  name: "drawer-open-close"
```

A screenshot without recording: run a script that calls `page.screenshot("/work/.scratch/x.png")`.

## 3b. Any other app: xdotool on the virtual screen

`switchboard_record` gives the command its own screen (`DISPLAY` is set, 1280×800 unless you
pass `size`), with OpenGL in software. Anything that opens a window draws there: a Qt or GTK app,
Electron, the Android emulator's window, a Unity or Godot player, this repository's own desktop
app. Start the app in the background, wait for its window, then drive it with `xdotool`:

```sh
# /work/.scratch/flow.sh
set -e
./build/app &                                         # Qt, GTK, SDL and Electron pick this screen by themselves
WIN=$(timeout 30 xdotool search --sync --onlyvisible --name "My App" | head -1)   # its window title
sleep 1                                               # the first paint
xdotool mousemove --sync 226 61 click 1               # move, then left click (3: right; --repeat 2: double)
xdotool type --delay 60 "Buy milk"                    # types visibly, into the focused field
xdotool key Return                                    # also: Escape, Tab, ctrl+s, alt+F4, shift+Tab, Down
sleep 1
xdotool mousemove 640 400 click --repeat 5 --delay 100 5   # scroll down 5 notches (4: up)
xdotool mousemove 200 300 mousedown 1 mousemove --sync 600 300 mouseup 1   # drag
sleep 1
kill %1                                               # the recording ends when this script does
```

A window manager runs on the screen: each app window fills it (no title bar) and has the
keyboard focus. Find the coordinates first: record a short run that only starts the app and
waits (`./build/app & sleep 4`), then read the full-size last frame it saves
(`/work/.scratch/recordings/<name>.last.png`, the screen's own pixels). `xwininfo -root -tree`
lists the windows, `xdotool getmouselocation` says where the pointer is.
Always put `timeout` on a wait (`xdotool search --sync`): an app that fails to start would hold the
recording until its time is up. Read the app's own output after a failed run.

- **Qt**: `QT_QPA_PLATFORM` is set to `xcb` for you (offscreen draws nothing on screen).
- **Qt tests as the flow** (`./tests/app_tests someTest otherTest`): `QTEST_MOUSEEVENT_DELAY=300`
  and `QTEST_KEYEVENT_DELAY=40` are set unless you set a Qt Test delay. Qt waits them before each
  mouse event of a QML `TestCase` and each key sent to a widget, but not for events sent to a
  window (`QTest::mouseClick(&view, …)` on a `QQuickView`): there, pause in the test while
  recording, e.g. `if (qEnvironmentVariableIsSet("SB_RECORDING")) QTest::qWait(700);` after each
  step.
- **Android**: when you have `switchboard_device_start` (the android-device skill), start your
  device with it and record the device itself: `adb shell screenrecord --time-limit 30
  /sdcard/flow.mp4` while `adb shell input tap X Y`, `input text`, `input keyevent KEYCODE_BACK`,
  `input swipe X1 Y1 X2 Y2 300` drive it, then `adb pull`. Without it, an emulator you run in
  your container records like any other window (`emulator -avd X -gpu swiftshader_indirect
  -no-boot-anim &`, then `adb wait-for-device`; it needs `/dev/kvm`).
- **Game engines**: run the player windowed at the screen's size (Unity:
  `-screen-fullscreen 0 -screen-width 1280 -screen-height 800`; Godot: `--windowed --resolution 1280x800`).

## 4. Look at it, fix, repeat

`switchboard_record` answers with a sheet of frames (time in each corner, on the paced video's
clock: the start, every change, the end) and checks: a blank screen, nothing moving, the command
failing, the page's errors.
**Look at every frame.** Does it show the whole flow the user asked about, start to end, every
step readable? Anything broken (blank or error screen, cut-off or overlapping layout, missing
icons or fonts, the wrong state, a stuck spinner, a step that didn't happen)? Then fix the script
or the app and record again. Don't send a video you haven't looked at, and don't describe what
you hoped it shows: describe what the frames show.

## 5. Send it

`switchboard_attach` the video (and any screenshots) with a caption of the steps it shows
("Menu → drawer slides in → Escape closes it → backdrop click closes it"). A picture or video you
haven't looked at yet comes back to you first: look, then call attach again with the same path.
Name the files in your report.

**In a pull request too:** `switchboard_upload_media` the same files (images up to 10 MB; mp4,
mov or webm videos, re-encoded to an H.264 MP4 under 10 MB when larger or in a codec browsers don't play; not mkv), then `update_pull_request`.
Paste an image's markdown as it comes back; a video's URL bare, on a line of its own with a blank
line before and after (as `![](url)` GitHub shows a broken picture, inside a sentence a link). A
`gh` upload doesn't count as showing it. A recording to be cut, captioned or zoomed for others (a demo, a
tutorial) goes on to the `video-edit` skill.
