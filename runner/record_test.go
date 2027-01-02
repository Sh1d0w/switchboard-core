package runner

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// switchboard_record (record.ts) and the look before attach, run by Node where the chat image's
// tools are (Xvfb, ffmpeg, xdotool, the renderer as a stand-in for the chat's browser; there a
// missing one fails, elsewhere it skips): a web flow driven by browser.ts, filmed by the browser
// (its screencast frames at a constant rate), trimmed to what was drawn, its changes found, a frame
// sheet and the full last frame made; the same page at device scale 2, filmed by screenshots at
// the recording's size; a flow in a chat with no browser says why; the browser is the chat's: the
// flows leave it running with none of their contexts; a recording of a screen nothing drew on,
// refused; arguments it refuses; and attach: an unseen picture comes back to look at first, then
// goes; a broken file never goes; a model without vision gets no look; a recording it made goes
// at once. (The sidecar's own ways, its relay and lazy start, are the e2e's: standInBrowser.)
func TestRecord(t *testing.T) {
	// (it starts X servers and a browser: in the chat image, or when asked, never on a desktop by surprise)
	needImage(t, "SB_TEST_RECORD", "node", "Xvfb", "ffmpeg", "ffprobe", "xdotool", renderer)
	node := "node"
	cdp := standInBrowser(t)
	work := t.TempDir()
	page := filepath.Join(work, "page.html")
	os.WriteFile(page, []byte(`<!doctype html><style>body{font:20px sans-serif;margin:40px}
#d{position:fixed;left:0;top:0;bottom:0;width:300px;background:#334;color:#fff;transform:translateX(-100%);transition:transform .3s}
#d.open{transform:none}</style><button id=m>Menu</button><input id=q placeholder=Name><div id=d>Drawer</div>
<script>m.onclick=()=>d.classList.toggle('open');addEventListener('keydown',e=>{if(e.key==='Escape')d.classList.remove('open')})</script>`), 0o644)
	os.Symlink("/etc/passwd", filepath.Join(work, "link"))
	sharp := filepath.Join(work, "sharp.mjs")
	os.WriteFile(sharp, []byte(`import { open } from "`+mustAbs(t, "browser.ts")+`";
const p = await open("file://`+page+`", { width: 640, height: 400, scale: 2 });
await p.click("#m");
await p.wait(800);
await p.close();
`), 0o644)
	flow := filepath.Join(work, "flow.mjs")
	os.WriteFile(flow, []byte(`import { open } from "`+mustAbs(t, "browser.ts")+`";
const p = await open("file://`+page+`");
await p.wait(500);
await p.click("#m");
await p.wait(600);
await p.press("Escape");
await p.wait(400);
await p.type("#q", "Buy milk");
await p.wait(400);
await p.close();
`), 0o644)
	script := `
import fs from "node:fs";
import { record, beforeAttach } from "./record.ts";
const out = {};
const r = await record({ command: "node ` + flow + `", name: "web-flow", timeout_seconds: 60 });
out.web = { text: r.text, isError: r.isError, image: !!r.image };
const s2 = await record({ command: "node ` + sharp + `", name: "sharp", size: "1280x800", timeout_seconds: 60 });
out.sharp = { text: s2.text, isError: s2.isError, image: !!s2.image };
// the browser lives on, and holds none of the flows' contexts or pages
const v = await (await fetch(process.env.SB_BROWSER_CDP + "/json/version")).json();
const { attachBrowser } = await import("./browser.ts");
const b = await attachBrowser();
out.contexts = (await b.send("Target.getBrowserContexts")).browserContextIds.length;
out.pages = (await b.send("Target.getTargets")).targetInfos.filter((t) => t.type === "page" && t.url !== "about:blank").length;
out.browser = String(v.Browser);
b.close();
// a file:// page's server gives the page's folder (the workspace), not the machine's files
{
  const { open } = await import("./browser.ts");
  const p = await open("file://` + page + `");
  out.files = await p.eval(async (inside, link) => { const t = "/" + location.pathname.split("/")[1]; const st = async (f) => (await fetch(t + f)).status; return [await st(inside), await st("/etc/passwd"), await st("/proc/self/environ"), await st(link)]; }, "` + page + `", "` + filepath.Join(work, "link") + `");
  await p.close();
}
// a chat with no browser: the flow fails, and the tool says why
const keep = process.env.SB_BROWSER_CDP;
delete process.env.SB_BROWSER_CDP;
const none = await record({ command: "node ` + flow + `", name: "none", timeout_seconds: 30 });
out.none = { text: none.text, isError: none.isError };
process.env.SB_BROWSER_CDP = keep;
const blank = await record({ command: "sleep 1.5; xsetroot -solid '#336'; sleep 1.5", name: "blank", timeout_seconds: 30 });
out.blank = { text: blank.text, isError: blank.isError };
// a low frame rate still gets its sheet (its last frame is one frame before the end)
const slow = await record({ command: "node ` + flow + `", name: "slow", fps: 12, timeout_seconds: 60 });
out.slow = { text: slow.text, isError: slow.isError, image: !!slow.image };
// a blank recording isn't sent unseen: attach refuses it
const blankAttach = await beforeAttach("` + work + `/.scratch/recordings/blank.mp4", true);
out.blankAttach = blankAttach && { text: blankAttach.text, isError: blankAttach.isError };
// an animated GIF is a picture; a tiny icon is refused once, then goes
const { execFileSync } = await import("node:child_process");
const d = "` + work + `/.scratch";
execFileSync("ffmpeg", ["-loglevel", "error", "-f", "lavfi", "-i", "testsrc=s=160x120:d=1:r=10", d + "/anim.gif"]);
execFileSync("ffmpeg", ["-loglevel", "error", "-f", "lavfi", "-i", "testsrc=s=16x16:d=1", "-frames:v", "1", d + "/icon.png"]);
const gif = await beforeAttach(d + "/anim.gif", true);
out.gif = gif && { text: gif.text, isError: gif.isError };
const icon1 = await beforeAttach(d + "/icon.png", true);
out.icon1 = icon1 && { text: icon1.text, isError: icon1.isError };
out.icon2 = await beforeAttach(d + "/icon.png", true);
// nothing left running: no Xvfb of its own (another program's may run beside the test)
out.xvfb = execFileSync("sh", ["-c", "pgrep -c -P " + process.pid + " Xvfb || true"]).toString().trim();
out.noCommand = await record({});
out.badSize = await record({ command: "true", size: "big" });
const dir = "` + work + `/.scratch/recordings";
out.lastFrame = fs.existsSync(dir + "/web-flow.last.png");
// attach: the recording was seen with its sheet; a new picture is looked at first
out.attachVideo = await beforeAttach(dir + "/web-flow.mp4", true);
const pic = dir + "/web-flow.last.png";
const first = await beforeAttach(pic, true);
out.attachPic1 = first && { text: first.text, isError: first.isError, image: !!first.image };
out.attachPic2 = await beforeAttach(pic, true);
fs.writeFileSync(dir + "/broken.mp4", "not a video");
const broken = await beforeAttach(dir + "/broken.mp4", true);
out.attachBroken = broken && { text: broken.text, isError: broken.isError };
fs.copyFileSync(pic, dir + "/copy-unseen.png");
fs.appendFileSync(dir + "/copy-unseen.png", "x"); // (other bytes: not seen)
out.attachBlind = await beforeAttach(dir + "/copy-unseen.png", false);
fs.writeFileSync(dir + "/notes.txt", "hello");
out.attachText = await beforeAttach(dir + "/notes.txt", true);
console.log(JSON.stringify(out));
`
	cmd := exec.Command(node, "--input-type=module", "-e", script)
	cmd.Dir = "."
	cmd.Env = append(noBrowserEnv(t), "SB_WORK_DIR="+work, "HOME="+work, "SB_BROWSER_CDP="+cdp)
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, b)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	var out struct {
		Files                                       []int
		Contexts, Pages                             int
		Browser                                     string
		Web, Sharp, None, Blank, NoCommand, BadSize struct {
			Text    string
			IsError bool
			Image   bool
		}
		LastFrame                bool
		AttachVideo              *json.RawMessage
		AttachPic1, AttachBroken *struct {
			Text    string
			IsError bool
			Image   bool
		}
		AttachPic2, AttachBlind, AttachText *json.RawMessage
		Slow                                struct {
			Text    string
			IsError bool
			Image   bool
		}
		BlankAttach, Gif, Icon1 *struct {
			Text    string
			IsError bool
		}
		Icon2 *json.RawMessage
		Xvfb  string
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &out); err != nil {
		t.Fatalf("output: %v\n%s", err, b)
	}
	t.Logf("web: %s", out.Web.Text)
	if out.Web.IsError || !out.Web.Image || !strings.Contains(out.Web.Text, "Recorded ") || !strings.Contains(out.Web.Text, "h264") ||
		!strings.Contains(out.Web.Text, "The screen changed at") {
		t.Errorf("web flow: %+v", out.Web)
	}
	// the whole flow (~5 s with the pointer's glides), not only its most colourful part: a sparse
	// page (a button and a field on white) is the app, not an empty screen
	var secs float64
	if i := strings.Index(out.Web.Text, ".mp4 ("); i < 0 {
		t.Errorf("no duration: %q", out.Web.Text)
	} else if fmt.Sscanf(out.Web.Text[i+6:], "%f s", &secs); secs < 4 {
		t.Errorf("the video is %.1f s: trimmed into the flow", secs)
	}
	// filmed by the browser, at the recording's size; at scale 2 by screenshots, fitted to it
	if !strings.Contains(out.Web.Text, "1280×800") || !strings.Contains(out.Web.Text, "CSS pixels") {
		t.Errorf("the web flow wasn't filmed by the browser at 1280×800: %q", out.Web.Text)
	}
	if out.Sharp.IsError || !out.Sharp.Image || !strings.Contains(out.Sharp.Text, "1280×800") {
		t.Errorf("a page at scale 2: %+v", out.Sharp)
	}
	if !strings.Contains(out.Browser, "Chrome") || out.Contexts != 0 || out.Pages != 0 {
		t.Errorf("after the flows the browser (%q) holds %d contexts, %d pages", out.Browser, out.Contexts, out.Pages)
	}
	if fmt.Sprint(out.Files) != "[200 403 403 403]" {
		t.Errorf("a file:// page's server: %v for a file beside the page, /etc/passwd, /proc/self/environ and a link out of the workspace; want [200 403 403 403]", out.Files)
	}
	if !out.None.IsError || !strings.Contains(out.None.Text, "Web recordings need the chat's browser") {
		t.Errorf("a flow in a chat with no browser: %+v", out.None)
	}
	if !out.LastFrame || !strings.Contains(out.Web.Text, "web-flow.last.png") {
		t.Errorf("no full-size last frame: %v %q", out.LastFrame, out.Web.Text)
	}
	if !out.Blank.IsError || !strings.Contains(out.Blank.Text, "nothing was drawn") {
		t.Errorf("a screen nothing drew on: %+v", out.Blank)
	}
	if out.Slow.IsError || !out.Slow.Image {
		t.Errorf("12 fps: no sheet: %+v", out.Slow)
	}
	if out.BlankAttach == nil || !out.BlankAttach.IsError {
		t.Errorf("a blank recording went out unseen: %+v", out.BlankAttach)
	}
	if out.Gif == nil || out.Gif.IsError || !strings.Contains(out.Gif.Text, "Not sent yet: look first") {
		t.Errorf("an animated GIF should be a picture to look at: %+v", out.Gif)
	}
	if out.Icon1 == nil || !out.Icon1.IsError || !strings.Contains(out.Icon1.Text, "attach it again") {
		t.Errorf("a tiny icon, first time: %+v", out.Icon1)
	}
	if out.Icon2 != nil && string(*out.Icon2) != "null" {
		t.Errorf("a tiny icon attached again should go: %s", *out.Icon2)
	}
	if out.Xvfb != "0" {
		t.Errorf("Xvfb left running: %s", out.Xvfb)
	}
	if !out.NoCommand.IsError || !strings.Contains(out.NoCommand.Text, "command is required") {
		t.Errorf("no command: %+v", out.NoCommand)
	}
	if !out.BadSize.IsError || !strings.Contains(out.BadSize.Text, "size must be") {
		t.Errorf("bad size: %+v", out.BadSize)
	}
	if out.AttachVideo != nil && string(*out.AttachVideo) != "null" {
		t.Errorf("a recording it made, already seen, should go at once: %s", *out.AttachVideo)
	}
	if out.AttachPic1 == nil || out.AttachPic1.IsError || !out.AttachPic1.Image || !strings.Contains(out.AttachPic1.Text, "Not sent yet: look first") {
		t.Errorf("an unseen picture: %+v", out.AttachPic1)
	}
	if out.AttachPic2 != nil && string(*out.AttachPic2) != "null" {
		t.Errorf("the picture, once looked at, should go: %s", *out.AttachPic2)
	}
	if out.AttachBroken == nil || !out.AttachBroken.IsError || !strings.Contains(out.AttachBroken.Text, "Not sent: broken.mp4 is broken") {
		t.Errorf("a broken video: %+v", out.AttachBroken)
	}
	for name, r := range map[string]*json.RawMessage{"without vision": out.AttachBlind, "a text file": out.AttachText} {
		if r != nil && string(*r) != "null" {
			t.Errorf("%s should go at once: %s", name, *r)
		}
	}
}

// Pacing (record.ts pace, encodeFlow), without a screen: a clip made by ffmpeg of what a test run
// records (a state, a quick change, the window closing to the empty screen, the next window, a
// last state) comes out with each step's state held at least 0.7 s, 1.5 s before the next window
// and at the end, the empty stretch cut, every frame drawn; with pacing off it keeps its length.
// The plan alone: a long empty stretch is cut to 1 s, a script that already waits gets nothing
// added, an empty recording is left alone.
func TestRecordPace(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed (it is in the chat image)", tool)
		}
	}
	work := t.TempDir()
	script := `
import { execFileSync } from "node:child_process";
import { activity, encodeFlow, pace, posterFor, probe, qtDelays } from "./record.ts";
const d = ` + "`" + work + "`" + `;
const out = {};
// 25 fps, 320×240: A 0.6 s, B 0.3 s (a quick change), the empty screen 0.5 s, C 0.6 s
const seg = (c, x, s) => ` + "`" + `color=c=0x223344:s=320x240:r=25:d=${s},drawbox=x=${x}:y=60:w=120:h=60:c=${c}:t=fill,format=yuv420p` + "`" + `;
const blank = (s) => ` + "`" + `color=c=0xf2f2f2:s=320x240:r=25:d=${s},format=yuv420p` + "`" + `;
execFileSync("ffmpeg", ["-loglevel", "error", "-y",
  "-f", "lavfi", "-i", seg("white", 20, 0.6), "-f", "lavfi", "-i", seg("yellow", 160, 0.3),
  "-f", "lavfi", "-i", blank(0.5), "-f", "lavfi", "-i", seg("white", 100, 0.6),
  "-filter_complex", "[0:v][1:v][2:v][3:v]concat=n=4:v=1[v]", "-map", "[v]",
  "-c:v", "libx264", "-preset", "ultrafast", "-crf", "17", d + "/raw.mkv"]);
const frames = await activity(d + "/raw.mkv", 25);
out.rawFrames = frames.length;
const paced = encodeFlow(d + "/raw.mkv", d + "/paced.mp4", frames, 25, true);
out.paced = { ok: paced.ok, err: paced.err, cut: paced.plan?.cut, holds: paced.plan?.holds.length, end: paced.plan?.end,
  planned: paced.frames.length, dur: probe(d + "/paced.mp4")?.duration };
const done = await activity(d + "/paced.mp4", 25);
out.paced.decoded = done.length;
out.paced.blank = done.filter((f) => f.drawn < 0.00035).length;
const real = encodeFlow(d + "/raw.mkv", d + "/real.mp4", frames, 25, false);
out.real = { ok: real.ok, plan: real.plan, dur: probe(d + "/real.mp4")?.duration };
// the plan alone, on made-up frames (10 fps): drawn, a change at 0 and 1 s
const f = (drawn, changed) => ({ t: 0, drawn, changed, avg: 50, mode: 50 });
const steady = [f(0.5, 0), ...Array(9).fill(f(0.5, 0)), f(0.5, 0.2), ...Array(14).fill(f(0.5, 0))];
out.steady = pace(steady, 10); // (1 s after the first step, 1.5 s at the end already: nothing to do)
const longBlank = [...Array(10).fill(f(0.5, 0)), ...Array(40).fill(f(0, 0)), f(0.5, 0.9), ...Array(9).fill(f(0.5, 0))];
const lb = pace(longBlank, 10);
out.longBlank = lb && { drop: lb.drop, cut: lb.cut, frames: lb.frames.length };
out.empty = pace(Array(30).fill(f(0, 0)), 10);
// a sparse page (little drawn, on its own background) for a second between two states is the app,
// kept when the empty screen's shade is known; the same stretch in that shade is cut
const g = (drawn, changed, mode) => ({ t: 0, drawn, changed, avg: 50, mode });
const sparse = (mode) => [...Array(10).fill(g(0.5, 0, 50)), g(0.0001, 0.9, mode), ...Array(9).fill(g(0.0001, 0, mode)), g(0.5, 0.9, 50), ...Array(14).fill(g(0.5, 0, 50))];
out.sparseCut = pace(sparse(254), 10, 0.7, 1.5, 242)?.cut ?? 0;
out.rootCut = pace(sparse(242), 10, 0.7, 1.5, 242)?.cut ?? 0;
// the same through the encode, as a recording comes: the empty screen first (0.4 s), A, the empty
// screen (0.5 s: cut), a page of the app with nothing on it yet (0.5 s, its own background: kept),
// C, the empty screen
const bare = "color=c=0x223344:s=320x240:r=25:d=0.5,format=yuv420p";
execFileSync("ffmpeg", ["-loglevel", "error", "-y",
  "-f", "lavfi", "-i", blank(0.4), "-f", "lavfi", "-i", seg("white", 20, 0.6), "-f", "lavfi", "-i", blank(0.5),
  "-f", "lavfi", "-i", bare, "-f", "lavfi", "-i", seg("white", 100, 0.6), "-f", "lavfi", "-i", blank(0.3),
  "-filter_complex", "[0:v][1:v][2:v][3:v][4:v][5:v]concat=n=6:v=1[v]", "-map", "[v]",
  "-c:v", "libx264", "-preset", "ultrafast", "-crf", "17", d + "/raw2.mkv"]);
const frames2 = await activity(d + "/raw2.mkv", 25);
const paced2 = encodeFlow(d + "/raw2.mkv", d + "/paced2.mp4", frames2, 25, true);
const done2 = await activity(d + "/paced2.mp4", 25);
out.opensEmpty = { ok: paced2.ok, cut: paced2.plan?.cut ?? 0, bare: done2.filter((f) => f.drawn < 0.00035 && f.mode < 100).length,
  empty: done2.filter((f) => f.drawn < 0.00035 && f.mode > 200).length };
// Qt Test's delays: for a paced recording only, and never over the command's own
out.qt = [qtDelays("./t"), qtDelays("./t", false), qtDelays("QTEST_KEYEVENT_DELAY=5 ./t")].map((e) => Object.keys(e).length);
// the poster: a video that opens on 1.2 s of black gets a picture of what comes after, not black
execFileSync("ffmpeg", ["-loglevel", "error", "-y", "-f", "lavfi", "-i", "color=c=black:s=320x240:r=25:d=1.2,format=yuv420p",
  "-f", "lavfi", "-i", seg("white", 40, 1), "-filter_complex", "[0:v][1:v]concat=n=2:v=1[v]", "-map", "[v]",
  "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", d + "/black-start.mp4"]);
const poster = posterFor(d + "/black-start.mp4", d + "/poster.jpg");
const pp = poster && probe(poster);
out.poster = { made: !!poster, kind: pp?.kind, w: pp?.width, drawn: poster ? (await activity(poster, 0))[0]?.drawn : 0 };
out.noPoster = posterFor(d + "/poster.jpg", d + "/poster2.jpg"); // (a picture isn't a video)
// a video whose name holds a pattern ffmpeg's image writer would number still gets its poster
execFileSync("cp", [d + "/black-start.mp4", d + "/a%03d.mp4"]);
out.patternPoster = !!posterFor(d + "/a%03d.mp4", d + "/a%03d.mp4.poster.jpg");
console.log(JSON.stringify(out));
`
	cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e", script)
	cmd.Dir = "."
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, b)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	var out struct {
		RawFrames int
		Paced     struct {
			OK                                       bool
			Err                                      string
			Cut, Holds, End, Planned, Decoded, Blank int
			Dur                                      float64
		}
		Real struct {
			OK   bool
			Plan *json.RawMessage
			Dur  float64
		}
		Steady    *json.RawMessage
		LongBlank *struct {
			Drop   [][2]int
			Cut    int
			Frames int
		}
		Empty         *json.RawMessage
		SparseCut     int
		RootCut       int
		Qt            []int
		PatternPoster bool
		OpensEmpty    struct {
			OK               bool
			Cut, Bare, Empty int
		}
		Poster struct {
			Made  bool
			Kind  string
			W     int
			Drawn float64
		}
		NoPoster *string
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &out); err != nil {
		t.Fatalf("output: %v\n%s", err, b)
	}
	t.Logf("%s", lines[len(lines)-1])
	if out.RawFrames < 49 || out.RawFrames > 52 { // (2 s at 25 fps, give or take a segment's rounding)
		t.Fatalf("the clip has %d frames, want about 50", out.RawFrames)
	}
	p := out.Paced
	if !p.OK || p.Cut != 1 || p.Holds != 2 || p.End == 0 {
		t.Errorf("paced: %+v", p)
	}
	// A 0.6 → 0.7 s, B 0.3 → 1.5 s (the next window follows), the empty 0.5 s cut, C 0.6 → 1.5 s:
	// 3.7 s (25 fps: 18 + 38 + 38 frames)
	if p.Planned != 94 || p.Decoded != p.Planned || p.Dur < 3.6 || p.Dur > 3.85 {
		t.Errorf("paced: %d frames planned, %d in the video, %.2f s; want 94, 94, 3.76 s", p.Planned, p.Decoded, p.Dur)
	}
	if p.Blank != 0 {
		t.Errorf("paced: %d empty frames left", p.Blank)
	}
	if !out.Real.OK || (out.Real.Plan != nil && string(*out.Real.Plan) != "null") || out.Real.Dur < 1.9 || out.Real.Dur > 2.1 {
		t.Errorf("real time: %+v", out.Real)
	}
	if out.Steady != nil && string(*out.Steady) != "null" {
		t.Errorf("states already held 1 s got a plan: %s", *out.Steady)
	}
	// 4 s of empty screen: cut to 1 s, not out: a long blank may be the point (and the last
	// state, 1 s, held to 1.5 s)
	if lb := out.LongBlank; lb == nil || lb.Cut != 1 || len(lb.Drop) != 1 || lb.Drop[0] != [2]int{20, 49} || lb.Frames != 35 {
		t.Errorf("a long empty stretch: %+v", out.LongBlank)
	}
	if out.Empty != nil && string(*out.Empty) != "null" {
		t.Errorf("an empty recording got a plan: %s", *out.Empty)
	}
	if out.SparseCut != 0 || out.RootCut != 1 {
		t.Errorf("a sparse page of the app: %d cut (want 0); the empty screen: %d cut (want 1)", out.SparseCut, out.RootCut)
	}
	// (the bare page: its 0.5 s, 12 or 13 frames, topped up to a step's 0.7 s)
	if o := out.OpensEmpty; !o.OK || o.Cut != 1 || o.Bare < 12 || o.Empty != 0 {
		t.Errorf("a recording that opens on the empty screen: %+v, want 1 cut, the app's bare page kept (12 frames or more), no empty frame", o)
	}
	if len(out.Qt) != 3 || out.Qt[0] != 2 || out.Qt[1] != 0 || out.Qt[2] != 0 {
		t.Errorf("Qt Test delays (paced, real time, the command's own): %v, want [2 0 0]", out.Qt)
	}
	if !out.PatternPoster {
		t.Error("a video with %03d in its name got no poster")
	}
	if p := out.Poster; !p.Made || p.Kind != "image" || p.W != 320 || p.Drawn < 0.01 {
		t.Errorf("poster of a video opening on black: %+v", p)
	}
	if out.NoPoster != nil {
		t.Errorf("a picture got a poster: %s", *out.NoPoster)
	}
}

func mustAbs(t *testing.T, p string) string {
	a, err := filepath.Abs(p)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// record with device: true (record.ts recordDevice), against a stand-in adb: screenrecord runs
// on the "device" while the command drives it, stops with SIGINT when the command ends, is
// pulled, removed from the device and finished like a screen recording (paced, a sheet, the last
// frame in the device's pixels). With no device running it says how to start one.
func TestRecordDevice(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed (it is in the chat image)", tool)
		}
	}
	work, bin, dev := t.TempDir(), t.TempDir(), t.TempDir()
	// the stand-in: the device's files are in $DEV; screenrecord draws a moving picture until SIGINT
	adb := `#!/bin/bash
DEV=` + dev + `
[ -f "$DEV/state" ] || { echo "error: no devices/emulators found" >&2; exit 1; }
case "$1" in
get-state) # (offline for the first calls when asked: a fresh adb server)
  n=$(cat "$DEV/offline" 2>/dev/null || echo 0)
  if [ "$n" -gt 0 ]; then echo $((n-1)) > "$DEV/offline"; echo "error: device offline" >&2; exit 1; fi
  cat "$DEV/state" ;;
pull) cp "$DEV/files/$(basename "$2")" "$3" ;;
shell)
  shift
  case "$1" in
  screenrecord)
    out="$DEV/files/$(basename "$6")"; echo "$*" >> "$DEV/args"
    ffmpeg -loglevel error -re -f lavfi -i "testsrc2=s=360x640:r=25" -t "$5" -c:v libx264 -pix_fmt yuv420p "$out" & f=$!
    echo $f > "$DEV/rec.pid"; trap 'kill -INT $f; wait $f; exit 0' INT TERM; wait $f ;;
  ls) [ -f "$DEV/files/$(basename "$2")" ] ;;
  stat) s=$(stat -c %s "$DEV/files/$(basename "${@: -1}")" 2>/dev/null) && echo "$s" ;;
  pkill) p=$(cat "$DEV/rec.pid"); kill -INT "$p" 2>/dev/null; while kill -0 "$p" 2>/dev/null; do sleep 0.1; done ;;
  rm) shift 2; for f in "$@"; do rm -f "$DEV/files/$(basename "$f")"; done ;;
  input) echo "$*" >> "$DEV/inputs" ;;
  esac ;;
esac
`
	os.MkdirAll(filepath.Join(dev, "files"), 0o755)
	if err := os.WriteFile(filepath.Join(bin, "adb"), []byte(adb), 0o755); err != nil {
		t.Fatal(err)
	}
	script := `
import { record } from "./record.ts";
import fs from "node:fs";
const out = {};
fs.writeFileSync("` + dev + `/offline", "3");
const r = await record({ device: true, command: "sleep 1.5; adb shell input tap 100 200; sleep 1.5", name: "device-flow", timeout_seconds: 30 });
out.rec = { text: r.text, isError: r.isError, image: !!r.image };
out.left = fs.readdirSync("` + dev + `/files");
// past screenrecord's limit (3 s here): parts, joined
process.env.SB_RECORD_DEVICE_PART_S = "3";
const { record: record2 } = await import("./record.ts?parts");
const long = await record2({ device: true, command: "sleep 7.5", name: "device-long", timeout_seconds: 30, pace: false });
out.long = { text: long.text, isError: long.isError };
out.leftLong = fs.readdirSync("` + dev + `/files");
fs.rmSync("` + dev + `/state");
const none = await record({ device: true, command: "true" });
out.none = { text: none.text, isError: none.isError };
console.log(JSON.stringify(out));
`
	os.WriteFile(filepath.Join(dev, "state"), []byte("device\n"), 0o644)
	cmd := exec.Command(node, "--input-type=module", "-e", script)
	cmd.Dir = "."
	cmd.Env = append(os.Environ(), "SB_WORK_DIR="+work, "HOME="+work, "PATH="+bin+":"+os.Getenv("PATH"))
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, b)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	var out struct {
		Rec struct {
			Text           string
			IsError, Image bool
		}
		Left []string
		Long struct {
			Text    string
			IsError bool
		}
		LeftLong []string
		None     struct {
			Text    string
			IsError bool
		}
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &out); err != nil {
		t.Fatalf("output: %v\n%s", err, b)
	}
	t.Logf("device: %s", out.Rec.Text)
	if out.Rec.IsError || !out.Rec.Image || !strings.Contains(out.Rec.Text, "device-flow.mp4") || !strings.Contains(out.Rec.Text, "the device's own pixels") ||
		!strings.Contains(out.Rec.Text, "360×640") {
		t.Errorf("device recording: %+v", out.Rec)
	}
	if _, err := os.Stat(filepath.Join(work, ".scratch", "recordings", "device-flow.mp4")); err != nil {
		t.Errorf("no MP4: %v", err)
	}
	if args, _ := os.ReadFile(filepath.Join(dev, "args")); !strings.Contains(string(args), "--bit-rate 4000000") {
		t.Errorf("screenrecord's arguments: %q", args)
	}
	if in, _ := os.ReadFile(filepath.Join(dev, "inputs")); !strings.Contains(string(in), "tap 100 200") {
		t.Errorf("the command didn't drive the device: %q", in)
	}
	if len(out.Left) != 0 {
		t.Errorf("left on the device: %v", out.Left)
	}
	// three parts (3 + 3 + the rest), joined: about the command's 7.5 s
	var secs float64
	if i := strings.Index(out.Long.Text, ".mp4 ("); i < 0 || out.Long.IsError {
		t.Errorf("long recording: %+v", out.Long)
	} else if fmt.Sscanf(out.Long.Text[i+6:], "%f s", &secs); secs < 6.5 {
		t.Errorf("the joined video is %.1f s: a part is missing (%s)", secs, out.Long.Text)
	}
	if args, _ := os.ReadFile(filepath.Join(dev, "args")); strings.Count(string(args), "screenrecord") < 4 {
		t.Errorf("no parts: %q", args)
	}
	if len(out.LeftLong) != 0 {
		t.Errorf("parts left on the device: %v", out.LeftLong)
	}
	if !out.None.IsError || !strings.Contains(out.None.Text, "switchboard_device_start") {
		t.Errorf("no device: %+v", out.None)
	}
}
