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
// tools are (Xvfb, ffmpeg, xdotool, Chromium; elsewhere it skips): a web flow driven by
// browser.ts, recorded, trimmed to what was drawn, its changes found, a frame sheet and the full
// last frame made; a recording of a screen nothing drew on, refused; arguments it refuses; and
// attach: an unseen picture comes back to look at first, then goes; a broken file never goes; a
// model without vision gets no look; a recording it made goes at once.
func TestRecord(t *testing.T) {
	// (it starts X servers and a browser: in the chat image, or when asked, never on a desktop by surprise)
	if _, err := os.Stat("/.dockerenv"); err != nil && os.Getenv("SB_TEST_RECORD") == "" {
		t.Skip("runs in a container (the chat image) or with SB_TEST_RECORD=1")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	for _, tool := range []string{"Xvfb", "ffmpeg", "ffprobe", "xdotool", "chromium"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed (it is in the chat image)", tool)
		}
	}
	work := t.TempDir()
	page := filepath.Join(work, "page.html")
	os.WriteFile(page, []byte(`<!doctype html><style>body{font:20px sans-serif;margin:40px}
#d{position:fixed;left:0;top:0;bottom:0;width:300px;background:#334;color:#fff;transform:translateX(-100%);transition:transform .3s}
#d.open{transform:none}</style><button id=m>Menu</button><input id=q placeholder=Name><div id=d>Drawer</div>
<script>m.onclick=()=>d.classList.toggle('open');addEventListener('keydown',e=>{if(e.key==='Escape')d.classList.remove('open')})</script>`), 0o644)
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
// nothing left running: no Xvfb
out.xvfb = execFileSync("sh", ["-c", "pgrep -c Xvfb || true"]).toString().trim();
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
	cmd.Env = append(os.Environ(), "SB_WORK_DIR="+work, "HOME="+work)
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, b)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	var out struct {
		Web, Blank, NoCommand, BadSize struct {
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

func mustAbs(t *testing.T, p string) string {
	a, err := filepath.Abs(p)
	if err != nil {
		t.Fatal(err)
	}
	return a
}
