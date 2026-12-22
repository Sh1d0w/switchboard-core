package runner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image/png"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// switchboard_motion (motion/): the music's analysis on click tracks of known tempo (the beats
// within 30 ms, the bar's first beat found, a double-time track read at its slower tempo); a
// composition fitted to a track and its stills; a composition that flashes white on every beat,
// rendered with its sound, whose flashes land on the beats heard in the MP4 itself (the analysis,
// the renderer and the mux agree); clear errors for a broken composition. In the chat image
// (its renderer, ffmpeg; no browser: render.ts), where a missing one fails; elsewhere it skips.
func TestMotion(t *testing.T) {
	needImage(t, "SB_TEST_RECORD", "node", "ffmpeg", "ffprobe", renderer)
	node := "node"
	work := t.TempDir()
	// click tracks: a kick on every beat from 0.5 s, the bar's first beat louder, a hat between
	click := func(name string, bpm float64, secs int) string {
		p := 60 / bpm
		f := filepath.Join(work, name)
		expr := fmt.Sprintf("0.8*gte(t,0.5)*sin(2*PI*(50+80*exp(-30*mod(t-0.5,%[1]f)))*mod(t-0.5,%[1]f))*exp(-22*mod(t-0.5,%[1]f))*(0.6+0.4*eq(mod(floor((t-0.5)/%[1]f),4),0))"+
			"+0.1*gte(t,0.5)*(random(0)-0.5)*exp(-90*mod(t-0.5+%[1]f/2,%[1]f))", p)
		out, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "aevalsrc='"+expr+"':s=22050:d="+fmt.Sprint(secs), f).CombinedOutput()
		if err != nil {
			t.Fatalf("click track: %v %s", err, out)
		}
		return f
	}
	c120 := click("c120.wav", 120, 12)
	c174 := click("c174.wav", 174, 12)
	comp := func(name, src string) {
		d := filepath.Join(work, ".scratch", "motion", name)
		os.MkdirAll(d, 0o755)
		os.WriteFile(filepath.Join(d, "video.js"), []byte(src), 0o644)
	}
	comp("flash", `export default {
  size: "360x640", fps: 30, audio: { src: "`+c120+`" }, theme: "mono", beat: false, background: { type: "solid" },
  scenes: [{ layout: "html", from: "start", html: '<div id="f" style="position:absolute;inset:0;background:#fff"></div>',
    update: (h) => { h.$("#f").style.opacity = h.beat(0.05) > 0.5 ? "1" : "0"; } }],
};`)
	// a clip, red for a second then black, a white square at (480, 40) all along: two scenes cut
	// from it by trim, the second with the clip whole in the frame and the square highlighted
	clip := filepath.Join(work, "clip.mp4")
	if out, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "color=c=red:s=640x360:d=1:r=30", "-f", "lavfi", "-i", "color=c=black:s=640x360:d=1:r=30",
		"-filter_complex", "[0][1]concat=n=2:v=1,drawbox=x=480:y=40:w=80:h=80:color=white:t=fill,format=yuv420p",
		"-c:v", "libx264", clip).CombinedOutput(); err != nil {
		t.Fatalf("clip: %v %s", err, out)
	}
	if out, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "color=c=red:s=64x64", "-frames:v", "1", filepath.Join(work, "clip-red.png")).CombinedOutput(); err != nil {
		t.Fatalf("picture: %v %s", err, out)
	}
	comp("clips", `export default {
  size: "360x640", duration: 6, theme: "mono", beat: false, background: { type: "solid" },
  scenes: [
    { layout: "video", from: 0, to: 2, src: "`+clip+`", trim: [0, 1], transition: "cut" },
    { layout: "video", from: 2, to: 4, src: "`+clip+`", trim: [1, 2], fit: "contain", transition: "cut",
      annotations: [{ type: "highlight", x: 480, y: 40, w: 80, h: 80, color: "#00ff00", at: "+0.2s" }] },
    { layout: "video", from: 4, to: 6, src: "`+clip+`", trim: [1, 2], device: "browser", url: "example.com", crop: { x: 400, y: 0, w: 240, h: 160 }, title: "A *title*", transition: "cut" },
  ],
};`)
	// a display title whose mask entrance clipped the tops of its capitals and accents: the same
	// title masked (starting late) and not masked, the same size (fitted to its height, not its width)
	comp("mask", `export default {
  size: "360x640", duration: 4, theme: "mono", beat: false, background: { type: "solid" },
  scenes: [
    { layout: "title", from: 0, to: 2, title: "ÉCLAIR", size: 20, delay: 1, transition: "cut" },
    { layout: "title", from: 2, to: 4, title: "ÉCLAIR", size: 20, enter: "none", transition: "cut" },
  ],
};`)
	// lines of display type that touched: a descender over the next line's capitals, accents under
	// a line (the first line in the accent colour, so each line's ink is told apart); and a words
	// stack revealed by the mask, its second item white, with the same stack shown without one
	comp("lines", `export default {
  size: "360x640", duration: 10, theme: "mono", beat: false, background: { type: "solid" },
  scenes: [
    { layout: "title", from: 0, to: 1, title: "*Gypsy*\nHkl", transition: "cut" },
    { layout: "title", from: 1, to: 2, title: "*OHO*\nÉÅÄ", transition: "cut" },
    { layout: "words", from: 2, to: 4, words: ["Go", "Hold it"], every: 1, enter: "mask", mode: "stack", colors: ["#ff3b30", "#fafafa"], transition: "cut" },
    { layout: "words", from: 4, to: 6, words: ["Go", "Hold it"], every: 1, enter: "none", mode: "stack", colors: ["#ff3b30", "#fafafa"], transition: "cut" },
    { layout: "title", from: 6, to: 8, title: "*jig*\nÅre", transition: "cut" },
    { layout: "title", from: 8, to: 9, title: "Go ⚡", transition: "cut" },
    { layout: "title", from: 9, to: 10, title: "Go ⚠️", transition: "cut" },
  ],
};`)
	// the ink past the first and last lines of a title, in faces that have the most of it (Manrope:
	// a low baseline, long descenders; P052's tall accents; Montserrat in a theme of capitals, set in
	// lower case): clear of the kicker (red) and the subtitle (green), inside the frame with the
	// title at its top or bottom, under the mask's edge; each theme in white on black
	look := func(base string) string {
		return `theme: { base: "` + base + `", bg: "#000000", bg2: "#000000", fg: "#ffffff", accent: "#ff0000", accent2: "#ffffff", muted: "#00ff00" }, beat: false, background: { type: "solid" }, overlay: []`
	}
	comp("low", `export default {
  size: "360x640", duration: 10, `+look("ocean")+`,
  scenes: [
    { layout: "title", from: 0, to: 1, kicker: "Kicker", title: "gypsy", subtitle: "A subtitle", transition: "cut" },
    { layout: "title", from: 1, to: 2, kicker: "Kicker", title: "Élan", subtitle: "A subtitle", transition: "cut" },
    { layout: "title", from: 2, to: 3, title: "gy", valign: "bottom", transition: "cut" },
    { layout: "title", from: 3, to: 4, title: "ÉÅ", valign: "top", transition: "cut" },
    { layout: "title", from: 4, to: 6, title: "gypsy", delay: 1, transition: "cut" },
    { layout: "title", from: 6, to: 8, title: "gypsy", enter: "none", transition: "cut" },
    { layout: "list", from: 8, to: 10, items: ["One", "Two"], every: 1, enter: "mask", transition: "cut" },
  ],
};`)
	comp("serif", `export default {
  size: "640x360", duration: 4, `+look("editorial")+`,
  scenes: [
    { layout: "title", from: 0, to: 1, title: "ÉÅ", valign: "top", transition: "cut" },
    { layout: "title", from: 1, to: 2, kicker: "Kicker", title: "Élan", transition: "cut" },
    { layout: "title", from: 2, to: 4, title: "Élan", delay: 1, transition: "cut" },
  ],
};`)
	// lower case in a theme of capitals; a stack of words at one size, broken alike; a stack whose
	// one item's descenders sit over the next one's accents
	comp("caps", `export default {
  size: "360x640", duration: 4, `+look("sunset")+`,
  scenes: [
    { layout: "text", from: 0, to: 1, text: "*gypsy* jig", upper: false, transition: "cut" },
    { layout: "words", from: 1, to: 2, words: ["Hold it", "Uncomfortable"], colors: ["#ff0000", "#ffffff"], enter: "none", mode: "stack", transition: "cut" },
    { layout: "words", from: 2, to: 3, words: ["Gypsy", "ÉÅ"], colors: ["#ff0000", "#ffffff"], enter: "none", mode: "stack", transition: "cut" },
    { layout: "quote", from: 3, to: 4, text: "*gypsy* Élan", size: 30, enter: "none", transition: "cut" },
  ],
};`)
	// a long title in each layout that sets its title's size, and the new themes: inside the frame
	comp("long", `export default {
  size: "360x640", duration: 5, `+look("poster")+`,
  scenes: [
    { layout: "list", from: 0, to: 1, title: "Everything we shipped this quarter", items: ["One"], transition: "cut" },
    { layout: "chart", from: 1, to: 2, title: "Everything we shipped this quarter", data: [{ label: "A", value: 3 }], transition: "cut" },
    { layout: "code", from: 2, to: 3, title: "Everything we shipped this quarter", code: "x = 1", transition: "cut" },
    { layout: "cards", from: 3, to: 4, title: "Everything we shipped this quarter", items: [{ title: "A", text: "b" }], transition: "cut" },
    { layout: "title", from: 4, to: 5, title: "Wonderful", transition: "cut" },
  ],
};`)
	// long two-line headings at a large size in a short frame: the list and the chart under them
	// still inside the frame's padding (the heading capped, the rest fitted to what it leaves)
	comp("heads", `export default {
  size: "640x360", duration: 2, `+look("clean")+`,
  scenes: [
    { layout: "list", from: 0, to: 1, title: "Évery single thing we shipped and launched this quarter", titleSize: 20, items: ["One", "Two", "Three", "Four", "Five", "Six", "Seven", "Eight"], transition: "cut" },
    { layout: "chart", from: 1, to: 2, title: "Évery single thing we shipped", titleSize: 22, data: [{ label: "A", value: 3, color: "#ff0000" }, { label: "B", value: 5, color: "#ff0000" }], transition: "cut" },
  ],
};`)
	// a font file that never comes (a port that takes the connection and never answers): the
	// composition builds with the face's fallback in about the 4 s the fonts get, with a note
	hang, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer hang.Close()
	go func() {
		for {
			c, err := hang.Accept()
			if err != nil {
				return
			}
			defer c.Close()
		}
	}()
	// (and one only a later scene's own CSS uses: its load starts in the build too, not in a seek)
	comp("stall", `export default {
  size: "360x640", duration: 2, beat: false, background: { type: "solid" }, overlay: [],
  theme: { base: "mono", bg: "#000000", bg2: "#000000", fg: "#ffffff", accent: "#ff0000", accent2: "#ffffff", muted: "#00ff00", display: '"Stall", sans-serif' },
  css: '@font-face{font-family:"Stall";src:url(http://`+hang.Addr().String()+`/x.woff2)}@font-face{font-family:"Later";src:url(http://`+hang.Addr().String()+`/y.woff2)}',
  scenes: [
    { layout: "title", from: 0, to: 1, title: "Hello", transition: "cut" },
    { layout: "html", from: 1, to: 2, html: "<div class=y>Later</div>", css: ".y{font:700 60px Later,sans-serif;color:#fff}", transition: "cut" },
  ],
};`)
	comp("terminal", `export default {
  size: "360x640", duration: 1, theme: "terminal", beat: false,
  scenes: [{ layout: "title", from: 0, to: 1, kicker: "Kicker", title: "Hello", subtitle: "A subtitle", transition: "cut" }],
};`)
	// the same frames seen forward and backward: seek(t) draws a frame from t alone
	comp("seek", `export default {
  size: "360x640", duration: 8, audio: { src: "`+c120+`" }, theme: "mono", beat: true, background: { type: "solid" },
  scenes: [
    { layout: "title", from: 0, to: 2, kicker: "Kicker", title: "Moving type", subtitle: "A subtitle", enter: "mask", transition: "cut" },
    { layout: "words", from: 2, to: 4, words: ["One", "Two", "Three"], every: 0.3, enter: "rise", mode: "stack", transition: "zoom" },
    { layout: "title", from: 4, to: 6, title: "Wiped in", transition: "wipe" },
    { layout: "list", from: 6, to: 8, title: "A panel", items: ["One", "Two"], transition: "panel" },
  ],
};`)
	// what the review found: a loop in the page, every 0, a % in a path, an exit in the composition,
	// and a render that failed then was fixed
	comp("loop", `export default { size: "360x640", duration: 2, beat: false, scenes: [{ layout: "html", html: "<div></div>", update: () => { for (;;) {} } }] };`)
	comp("every0", `export default { size: "360x640", duration: 2, beat: false, scenes: [{ layout: "words", words: ["A", "B"], every: 0 }] };`)
	comp("percent", `export default { size: "360x640", duration: 2, beat: false, scenes: [{ layout: "image", src: "/work/100%.png" }] };`)
	comp("exit", `if (typeof process !== "undefined") process.exit(3);
export default { size: "360x640", duration: 2, scenes: [{ layout: "title", title: "x" }] };`)
	comp("later", `export default { size: "360x640", duration: 1.5, beat: false, scenes: [{ layout: "image", src: "/work/later.png" }] };`)
	comp("bad", `export default { size: "wide", duration: 4, scenes: [{ layout: "nope", title: "x" }] };`)
	comp("syntax", `export default { size: "wide", scenes: [ { layout: "title", title: "x" ];`)
	script := `
import { analyze } from "./motion/audio.ts";
import { motion } from "./motion/tool.ts";
import { activity } from "./record.ts";
import fs from "node:fs";
const out = {};
for (const [k, f] of [["c120", "` + c120 + `"], ["c174", "` + c174 + `"]]) {
  const a = await analyze(f);
  out[k] = { bpm: a.bpm, beats: a.beats, downbeats: a.downbeats };
}
const an = await motion({ action: "analyze", audio: "c120.wav" });
out.analyze = { text: an.text, isError: an.isError };
const nw = await motion({ action: "new", name: "song", audio: "c120.wav", title: "Click Track", lines: ["ONE TWO THREE", "FOUR"] });
out.new = { text: nw.text, isError: nw.isError };
const st = await motion({ action: "stills", name: "song", times: ["bar 2", "drop", 3.5] });
out.stills = { text: st.text, isError: st.isError, image: !!st.image };
// the templates without music: their scenes fit the duration they set
for (const [k, template] of [["pres", "presentation"], ["promo", "promo"]]) {
  const n = await motion({ action: "new", name: k, template, title: "No Music", lines: ["one", "two"] });
  out[k] = n.isError ? n : await motion({ action: "stills", name: k });
}
out.clips = await motion({ action: "stills", name: "clips", times: [1, 3.5, 5.5] });
out.mask = await motion({ action: "stills", name: "mask", times: [0.5, 1.9, 3.5] });
out.lines = await motion({ action: "stills", name: "lines", times: [0.9, 1.9, 2.5, 3.9, 5.9, 7.9, 8.9, 9.9] });
out.low = await motion({ action: "stills", name: "low", times: [0.9, 1.9, 2.9, 3.9, 4.5, 5.9, 7.9, 8.7, 9.9] });
out.serif = await motion({ action: "stills", name: "serif", times: [0.9, 1.9, 3.002] });
out.caps = await motion({ action: "stills", name: "caps", times: [0.9, 1.9, 2.9, 3.9] });
out.long = await motion({ action: "stills", name: "long", times: [0.9, 1.9, 2.9, 3.9, 4.9] });
out.terminal = await motion({ action: "stills", name: "terminal", times: [0.9] });
out.heads = await motion({ action: "stills", name: "heads", times: [0.9, 1.9] });
{
  const ts = [0.12, 0.35, 0.6, 2.05, 2.2, 2.4, 4.05, 4.2, 6.05, 6.2, 6.5];
  const d = process.env.SB_WORK_DIR + "/.scratch/motion/seek/";
  out.seek = await motion({ action: "stills", name: "seek", times: ts });
  fs.cpSync(d + "stills", d + "forward", { recursive: true });
  const back = await motion({ action: "stills", name: "seek", times: [...ts].reverse() });
  if (back.isError) out.seek = back;
}
out.loop = await motion({ action: "stills", name: "loop" });
out.every0 = await motion({ action: "stills", name: "every0" });
out.percent = await motion({ action: "stills", name: "percent" });
out.exit = await motion({ action: "stills", name: "exit" });
out.later1 = await motion({ action: "render", name: "later" });
fs.copyFileSync(process.env.SB_WORK_DIR + "/clip-red.png", process.env.SB_WORK_DIR + "/later.png");
out.later2 = await motion({ action: "render", name: "later" });
out.bad = await motion({ action: "stills", name: "bad" });
out.syntax = await motion({ action: "stills", name: "syntax" });
out.nothing = await motion({ action: "render", name: "none" });
out.placeholder = await motion({ action: "render", name: "song" });
const r = await motion({ action: "render", name: "flash" });
out.render = { text: r.text, isError: r.isError, image: !!r.image };
const mp4 = process.env.SB_WORK_DIR + "/.scratch/motion/flash/out/flash.mp4";
// the beats heard in the MP4, and the frames that flash
if (!r.isError) {
  const heard = await analyze(mp4);
  out.heard = heard.beats;
  const fr = await activity(mp4, 30);
  out.flashes = fr.filter((f, i) => f.avg > 128 && (i === 0 || fr[i - 1].avg <= 128)).map((f) => f.t);
}
console.log(JSON.stringify(out));
`
	cmd := exec.Command(node, "--input-type=module", "-e", script)
	cmd.Dir = "."
	// (a page's wait, short for the loop's sake; 3 s was too short for a sheet with the whole
	// runner suite drawing beside it)
	cmd.Env = append(noBrowserEnv(t), "SB_WORK_DIR="+work, "HOME="+work, "SB_MOTION_PAGE_WAIT=8000")
	b, err := cmd.CombinedOutput()
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	var out struct {
		C120, C174 struct {
			Bpm              float64
			Beats, Downbeats []float64
		}
		Analyze, New, Pres, Promo, Bad, Syntax, Nothing, Clips, Mask, Lines, Low, Serif, Caps, Long, Terminal, Seek, Heads, Placeholder, Loop, Every0, Percent, Exit, Later1, Later2 struct {
			Text    string
			IsError bool
		}
		Stills, Render struct {
			Text    string
			IsError bool
			Image   bool
		}
		Heard, Flashes []float64
	}
	if err != nil {
		t.Fatalf("node: %v\n%s", err, b)
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &out); err != nil {
		t.Fatalf("node: %v\n%s", err, b)
	}
	// a page in a loop is ended, with the reason (not a hung call and a spinning Chromium)
	if !out.Loop.IsError || !strings.Contains(out.Loop.Text, "didn't answer") {
		t.Errorf("a loop in a scene: %+v", out.Loop)
	}
	if !out.Every0.IsError || !strings.Contains(out.Every0.Text, "too short") {
		t.Errorf("every 0: %+v", out.Every0)
	}
	// a % in a path: an error for that picture, and the runner still answers (the calls after it ran)
	if !out.Percent.IsError || !strings.Contains(out.Percent.Text, "didn't load") {
		t.Errorf("a %% in a path: %+v", out.Percent)
	}
	// an exit in the composition ends its own reader, not this process
	if !out.Exit.IsError || !strings.Contains(out.Exit.Text, "doesn't load") {
		t.Errorf("process.exit in video.js: %+v", out.Exit)
	}
	// a render that failed (a picture missing), then fixed: rendered again, not the old failure
	if !out.Later1.IsError || out.Later2.IsError {
		t.Errorf("a failed render, fixed: first %+v, then %+v", out.Later1, out.Later2)
	}
	// a final render of a template with its placeholders left is refused, saying which
	if !out.Placeholder.IsError || !strings.Contains(out.Placeholder.Text, "EDIT ME") {
		t.Errorf("final render with placeholders left: %+v", out.Placeholder)
	}
	// clips: each scene its own moment of the recording, annotations on the clip's own pixels
	if out.Clips.IsError {
		t.Errorf("clips: %s", out.Clips.Text)
	} else {
		px := func(at string, x, y float64) (r, g, b uint32) {
			f, err := os.Open(filepath.Join(work, ".scratch/motion/clips/stills/at-"+at+".png"))
			if err != nil {
				t.Fatalf("still: %v", err)
			}
			defer f.Close()
			im, err := png.Decode(f)
			if err != nil {
				t.Fatalf("still: %v", err)
			}
			k := float64(im.Bounds().Dx()) / 360
			r, g, b, _ = im.At(int(x*k), int(y*k)).RGBA()
			return r >> 8, g >> 8, b >> 8
		}
		if r, g, b := px("1.00", 180, 320); r < 180 || g > 80 || b > 80 {
			t.Errorf("scene 1 (trim 0–1 s, red) shows %d,%d,%d", r, g, b)
		}
		if r, g, b := px("3.50", 180, 320); r > 60 || g > 60 || b > 60 {
			t.Errorf("scene 2 (trim 1–2 s, black) shows %d,%d,%d at the clip's centre", r, g, b)
		}
		// the square: (480+40, 40+40) in the clip, which is 0.5625 of its size, 218.75 px down
		if r, g, b := px("3.50", 292.5, 263.75); g < 220 || r > 210 || b > 210 {
			t.Errorf("the highlight isn't on the square (clip pixels): %d,%d,%d there", r, g, b)
		}
		// a browser window cropped round the square: the square, magnified, mid-window (the
		// crop's 240×160 from x 400 is shown 1.356× in the window, whose picture starts 277 px down)
		if r, g, b := px("5.50", 180, 385); r < 200 || g < 200 || b < 200 {
			t.Errorf("device scene: the cropped square isn't where it should be: %d,%d,%d", r, g, b)
		}
	}
	// the masked title: nothing of it before it starts, and at rest whole, as high as the unmasked one
	if out.Mask.IsError {
		t.Errorf("mask: %s", out.Mask.Text)
	} else {
		ink := func(at string) (top, bottom, n int) { return inkRows(t, work, "mask", at, white) }
		if _, _, n := ink("0.50"); n > 0 {
			t.Errorf("a masked title before it starts shows %d pixels (a sliver of its tops)", n)
		}
		mt, mb, _ := ink("1.90")
		ut, ub, _ := ink("3.50")
		if ut < 0 || mt < 0 || math.Abs(float64(mt-ut)) > 1 || math.Abs(float64(mb-ub)) > 1 {
			t.Errorf("a masked title at rest is clipped: its ink spans rows %d–%d, unmasked %d–%d", mt, mb, ut, ub)
		}
	}
	// display lines clear of each other; the masked words stack hidden before its time, whole at rest
	if out.Lines.IsError {
		t.Errorf("lines: %s", out.Lines.Text)
	} else {
		for _, c := range []struct{ at, what string }{{"0.90", "descenders over the next line's capitals"}, {"1.90", "accented capitals under a line"}, {"7.90", "descenders over the next line's accents"}} {
			_, rb, _ := inkRows(t, work, "lines", c.at, red)
			wt, _, _ := inkRows(t, work, "lines", c.at, white)
			if rb < 0 || wt < 0 || rb >= wt {
				t.Errorf("%s: the first line's ink reaches row %d, the second's starts at %d (they touch)", c.what, rb, wt)
			}
		}
		if _, _, n := inkRows(t, work, "lines", "2.50", white); n > 0 {
			t.Errorf("a words stack's masked item before its time shows %d pixels", n)
		}
		mt, mb, mn := inkRows(t, work, "lines", "3.90", white)
		ut, ub, un := inkRows(t, work, "lines", "5.90", white)
		if ut < 0 || mt < 0 || math.Abs(float64(mt-ut)) > 1 || math.Abs(float64(mb-ub)) > 1 || math.Abs(float64(mn-un)) > 0.03*float64(un) {
			t.Errorf("a masked words line at rest: rows %d–%d (%d pixels), unmasked %d–%d (%d pixels)", mt, mb, mn, ut, ub, un)
		}
		// emoji in colour, where the image has the colour emoji font, though a text face has a
		// black-and-white ⚡ (DejaVu) and ⚠ (Inter): their yellow, not the title's white
		if fc, _ := exec.Command("fc-list", ":", "family").Output(); strings.Contains(string(fc), "Noto Color Emoji") {
			for _, c := range []struct{ at, what string }{{"8.90", "⚡"}, {"9.90", "⚠️"}} {
				if _, _, n := inkRows(t, work, "lines", c.at, func(r, g, b uint32) bool { return r > 200 && g > 140 && b < 90 }); n < 50 {
					t.Errorf("%s in a title isn't in colour (%d yellow pixels)", c.what, n)
				}
			}
		}
	}
	// the ink past a title's first and last lines: clear of what's above and below it, of the frame
	if out.Low.IsError || out.Serif.IsError || out.Caps.IsError {
		t.Errorf("low: %s\nserif: %s\ncaps: %s", out.Low.Text, out.Serif.Text, out.Caps.Text)
	} else {
		// a's last row above b's first, with a pixel between
		clear := func(name, at, what string, a, b func(r, g, bl uint32) bool) {
			t.Helper()
			_, ab, _ := inkRows(t, work, name, at, a)
			bt, _, _ := inkRows(t, work, name, at, b)
			if ab < 0 || bt < 0 || ab >= bt-1 {
				t.Errorf("%s (%s at %s): the upper ink reaches row %d, the lower starts at %d", what, name, at, ab, bt)
			}
		}
		clear("low", "0.90", "a title's descenders over its subtitle", white, green)
		clear("low", "1.90", "a title's accent over its kicker", red, white)
		clear("serif", "1.90", "a serif accent over the kicker", red, white)
		clear("caps", "0.90", "lower case measured as capitals: the descenders over the next line", red, white)
		clear("caps", "2.90", "a stack: an item's descenders over the next one's accents", red, white)
		clear("caps", "3.90", "a quote wrapped by itself: its descenders over the next line's accents", red, white)
		// inside the frame, a few pixels clear of its edges
		// (inside the frame's padding: 8 units of a hundredth of its shorter side, 28.8 px here)
		edge := func(name, at, what string) {
			t.Helper()
			f, _ := os.Open(filepath.Join(work, ".scratch/motion", name, "stills/at-"+at+".png"))
			im, err := png.Decode(f)
			f.Close()
			if err != nil {
				t.Fatalf("still: %v", err)
			}
			top, bottom, _ := inkRows(t, work, name, at, white)
			if h := im.Bounds().Dy(); top < 28 || bottom > h-1-28 {
				t.Errorf("%s (%s at %s): its ink spans rows %d–%d of %d, past the frame's padding (28 px)", what, name, at, top, bottom, h)
			}
		}
		edge("low", "2.90", "descenders with the title at the bottom")
		edge("low", "3.90", "accents with the title at the top")
		edge("serif", "0.90", "serif accents with the title at the top")
		// the mask's first moment: an accent doesn't show above its edge before the line rises
		if _, _, n := inkRows(t, work, "serif", "3.00", white); n > 0 {
			t.Errorf("a masked title's first moment shows %d pixels (its accents above the mask's edge)", n)
		}
		// the mask: nothing before its time; at rest the same ink as unmasked, the descenders whole
		if _, _, n := inkRows(t, work, "low", "4.50", white); n > 0 {
			t.Errorf("a masked title before its time shows %d pixels", n)
		}
		mt, mb, mn := inkRows(t, work, "low", "5.90", white)
		ut, ub, un := inkRows(t, work, "low", "7.90", white)
		if ut < 0 || math.Abs(float64(mt-ut)) > 1 || math.Abs(float64(mb-ub)) > 1 || math.Abs(float64(mn-un)) > 0.04*float64(un) {
			t.Errorf("a masked title in a low-baseline face at rest: rows %d–%d (%d pixels), unmasked %d–%d (%d pixels)", mt, mb, mn, ut, ub, un)
		}
		// a list row with the mask comes in whole at its time: its text isn't there before its badge
		if _, _, early := inkRows(t, work, "low", "8.70", white); true {
			_, _, all := inkRows(t, work, "low", "9.90", white)
			if all == 0 || float64(early) > 0.7*float64(all) {
				t.Errorf("a masked list's second row shows before its time: %d white pixels, %d with both rows in", early, all)
			}
		}
		// a stack at one size: its items broken alike (each on one line here, as tall as each other)
		rt, rb, _ := inkRows(t, work, "caps", "1.90", red)
		wt, wb, _ := inkRows(t, work, "caps", "1.90", white)
		if rt < 0 || wt < 0 || math.Abs(float64((rb-rt)-(wb-wt))) > 0.25*float64(wb-wt) {
			t.Errorf("a words stack at one size broke its items differently: rows %d–%d and %d–%d", rt, rb, wt, wb)
		}
	}
	// long titles fitted to the frame's width, and the new themes: nothing outside the frame
	if out.Long.IsError || out.Terminal.IsError {
		t.Errorf("long: %s\nterminal: %s", out.Long.Text, out.Terminal.Text)
	} else {
		for _, at := range []string{"0.90", "1.90", "2.90", "3.90"} {
			if l, r := inkCols(t, work, "long", at, white); l < 4 || r > 355 {
				t.Errorf("a long title (long at %s) runs out of the frame: columns %d–%d of 360", at, l, r)
			}
		}
		if _, _, n := inkRows(t, work, "long", "4.90", white); n < 500 {
			t.Errorf("poster: a title shows %d pixels", n)
		}
		if _, _, n := inkRows(t, work, "terminal", "0.90", func(r, g, b uint32) bool { return g > 150 }); n < 500 {
			t.Errorf("terminal: a title shows %d pixels", n)
		}
	}
	// two-line headings at a large size: everything inside the frame's padding (28.8 px)
	if out.Heads.IsError {
		t.Errorf("heads: %s", out.Heads.Text)
	} else {
		for _, at := range []string{"0.90", "1.90"} {
			if top, bottom, _ := inkRows(t, work, "heads", at, white); top < 27 || bottom > 359-27 {
				t.Errorf("a long heading at a large size (heads at %s): ink spans rows %d–%d of 360, past the padding", at, top, bottom)
			}
		}
		// and the chart's heading ends above its value labels: the left edge (the title's ink
		// only, above the bars) clear of the taller bar's top by the label's line (3.2u at
		// line-height normal, about 14 px) and its margin (u, 3.6 px)
		barTop, _, _ := inkRows(t, work, "heads", "1.90", red)
		if _, titleEnd := inkRowsIn(t, work, "heads", "1.90", white, 29, 100, barTop); titleEnd > barTop-18 {
			t.Errorf("a two-line chart heading at a large size runs into the chart: its ink ends at row %d, the bar starts at %d", titleEnd, barTop)
		}
	}
	// a font that never loads (from the network: the renderer is offline and refuses it at once;
	// one that takes too long is dropped after 4 s): the build goes on with its fallback, saying so
	{
		st := exec.Command(node, "--input-type=module", "-e", `
import { motion } from "./motion/tool.ts";
const t0 = Date.now();
const r = await motion({ action: "stills", name: "stall", times: [0.9, 1.9] });
console.log(JSON.stringify({ text: r.text, isError: r.isError, ms: Date.now() - t0 }));`)
		st.Dir = "."
		st.Env = append(noBrowserEnv(t), "SB_WORK_DIR="+work, "HOME="+work, "SB_MOTION_PAGE_WAIT=20000")
		b, _ := st.CombinedOutput()
		ls := strings.Split(strings.TrimSpace(string(b)), "\n")
		var r struct {
			Text    string
			IsError bool
			Ms      int
		}
		if err := json.Unmarshal([]byte(ls[len(ls)-1]), &r); err != nil {
			t.Errorf("stall: %v\n%s", err, b)
		} else if r.IsError || r.Ms > 7500 || !strings.Contains(r.Text, `font "Stall" didn't load`) || !strings.Contains(r.Text, `font "Later" didn't load`) {
			t.Errorf("a font file that never answers: %d ms, error %v: %s", r.Ms, r.IsError, r.Text)
		} else {
			t.Logf("a font file that never answers: built and shot in %d ms", r.Ms)
			for _, at := range []string{"0.90", "1.90"} {
				if _, _, n := inkRows(t, work, "stall", at, white); n < 200 {
					t.Errorf("a font file that never answers (stall at %s): %d white pixels, the text isn't drawn in its fallback", at, n)
				}
			}
		}
	}
	// seek(t) is pure: the same frames seen forward and backward
	if out.Seek.IsError {
		t.Errorf("seek: %s", out.Seek.Text)
	} else {
		d := filepath.Join(work, ".scratch/motion/seek")
		fw, _ := filepath.Glob(filepath.Join(d, "forward", "at-*.png"))
		if len(fw) != 11 {
			t.Errorf("seek: %d stills forward", len(fw))
		}
		for _, f := range fw {
			a, _ := os.ReadFile(f)
			b, _ := os.ReadFile(filepath.Join(d, "stills", filepath.Base(f)))
			if n := diffPixels(t, a, b); n != 0 {
				t.Errorf("seek: %s differs by %d pixels seen forward and backward", filepath.Base(f), n)
			}
		}
	}
	// the tempo, the beats, the bars
	if math.Abs(out.C120.Bpm-120) > 1.5 {
		t.Errorf("120 BPM read as %.1f", out.C120.Bpm)
	}
	for _, x := range out.C120.Beats {
		k := math.Round((x - 0.5) / 0.5)
		if math.Abs(x-(0.5+k*0.5)) > 0.03 {
			t.Errorf("beat at %.3f s is off the 120 BPM grid", x)
		}
	}
	if len(out.C120.Beats) < 20 || out.C120.Beats[0] > 0.55 {
		t.Errorf("beats: %d from %v (want ~23 from 0.5 s)", len(out.C120.Beats), out.C120.Beats)
	}
	for _, d := range out.C120.Downbeats {
		if k := math.Round((d - 0.5) / 0.5); int(k)%4 != 0 {
			t.Errorf("downbeat at %.3f s is beat %d of its bar, not the first", d, int(k)%4+1)
		}
	}
	if math.Abs(out.C174.Bpm-87) > 1.5 {
		t.Errorf("174 BPM (off-beat hats) read as %.1f, want its half time 87", out.C174.Bpm)
	}
	if out.Analyze.IsError || !strings.Contains(out.Analyze.Text, "BPM") || !strings.Contains(out.Analyze.Text, "bar") {
		t.Errorf("analyze: %+v", out.Analyze)
	}
	// a composition from the template, and its stills
	if out.New.IsError || !strings.Contains(out.New.Text, `title: "Click Track"`) || !strings.Contains(out.New.Text, `"ONE TWO THREE"`) || !strings.Contains(out.New.Text, `"FOUR"`) {
		t.Errorf("new: %+v", out.New)
	}
	if out.Stills.IsError || !out.Stills.Image || !strings.Contains(out.Stills.Text, "Timeline") || !strings.Contains(out.Stills.Text, "EDIT ME") {
		t.Errorf("stills: %+v", out.Stills)
	}
	for name, r := range map[string]struct {
		Text    string
		IsError bool
	}{"presentation": out.Pres, "promo": out.Promo} {
		if r.IsError {
			t.Errorf("the %s template without music doesn't build: %s", name, r.Text)
		}
	}
	// errors that say what's wrong
	if !out.Bad.IsError || !strings.Contains(out.Bad.Text, `layout "nope" doesn't exist`) {
		t.Errorf("an unknown layout: %+v", out.Bad)
	}
	if !out.Syntax.IsError || !strings.Contains(out.Syntax.Text, "doesn't load") {
		t.Errorf("a syntax error: %+v", out.Syntax)
	}
	if !out.Nothing.IsError || !strings.Contains(out.Nothing.Text, `start one with action "new"`) {
		t.Errorf("no composition: %+v", out.Nothing)
	}
	// the render: with its sound, and its flashes on the beats it plays
	if out.Render.IsError || !out.Render.Image || !strings.Contains(out.Render.Text, "H.264 + AAC") || !strings.Contains(out.Render.Text, "Sync:") {
		t.Fatalf("render: %+v", out.Render)
	}
	if len(out.Heard) < 20 || len(out.Flashes) < 20 {
		t.Fatalf("heard %d beats, saw %d flashes", len(out.Heard), len(out.Flashes))
	}
	near := func(x float64, ys []float64) float64 {
		best := math.Inf(1)
		for _, y := range ys {
			best = math.Min(best, math.Abs(x-y))
		}
		return best
	}
	for _, f := range out.Flashes {
		if d := near(f, out.Heard); d > 1.5/30 {
			t.Errorf("a flash at %.3f s is %.0f ms from the nearest beat heard in the video", f, d*1000)
		}
	}
	for _, h := range out.Heard {
		if h > 11.5 {
			continue
		}
		if d := near(h, out.Flashes); d > 1.5/30 {
			t.Errorf("the beat heard at %.3f s has no flash (nearest %.0f ms away)", h, d*1000)
		}
	}
	t.Logf("render: %s", strings.SplitN(out.Render.Text, "\n", 2)[0])
}

// light text on mono's dark background, and its accent (red)
func white(r, g, b uint32) bool { return r > 150 && g > 150 && b > 150 }
func red(r, g, b uint32) bool   { return r > 140 && g < 110 && b < 110 }
func green(r, g, b uint32) bool { return g > 140 && r < 110 && b < 110 }

// inkCols: a still's first and last columns with pixels of a kind, or -1, -1 for none
func inkCols(t *testing.T, work, name, at string, kind func(r, g, b uint32) bool) (left, right int) {
	t.Helper()
	f, err := os.Open(filepath.Join(work, ".scratch/motion", name, "stills/at-"+at+".png"))
	if err != nil {
		t.Fatalf("still: %v", err)
	}
	defer f.Close()
	im, err := png.Decode(f)
	if err != nil {
		t.Fatalf("still: %v", err)
	}
	left, right = -1, -1
	b := im.Bounds()
	for x := b.Min.X; x < b.Max.X; x++ {
		for y := b.Min.Y; y < b.Max.Y; y++ {
			if r, g, bl, _ := im.At(x, y).RGBA(); kind(r>>8, g>>8, bl>>8) {
				if left < 0 {
					left = x
				}
				right = x
				break
			}
		}
	}
	return
}

// diffPixels: how many pixels of two PNGs differ
func diffPixels(t *testing.T, a, b []byte) int {
	t.Helper()
	ia, err := png.Decode(bytes.NewReader(a))
	if err != nil {
		t.Fatalf("still: %v", err)
	}
	ib, err := png.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatalf("still: %v", err)
	}
	if ia.Bounds() != ib.Bounds() {
		return ia.Bounds().Dx() * ia.Bounds().Dy()
	}
	n := 0
	r := ia.Bounds()
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			if ia.At(x, y) != ib.At(x, y) {
				n++
			}
		}
	}
	return n
}

// inkRows: a still's rows with pixels of a kind (first, last, how many pixels), or -1, -1 for none
// inkRowsIn: inkRows within columns [x0, x1) and above row y1
func inkRowsIn(t *testing.T, work, name, at string, kind func(r, g, b uint32) bool, x0, x1, y1 int) (top, bottom int) {
	t.Helper()
	f, err := os.Open(filepath.Join(work, ".scratch/motion", name, "stills/at-"+at+".png"))
	if err != nil {
		t.Fatalf("still: %v", err)
	}
	defer f.Close()
	im, err := png.Decode(f)
	if err != nil {
		t.Fatalf("still: %v", err)
	}
	top, bottom = -1, -1
	for y := im.Bounds().Min.Y; y < y1; y++ {
		for x := x0; x < x1; x++ {
			if r, g, bl, _ := im.At(x, y).RGBA(); kind(r>>8, g>>8, bl>>8) {
				if top < 0 {
					top = y
				}
				bottom = y
				break
			}
		}
	}
	return top, bottom
}

func inkRows(t *testing.T, work, name, at string, kind func(r, g, b uint32) bool) (top, bottom, n int) {
	t.Helper()
	f, err := os.Open(filepath.Join(work, ".scratch/motion", name, "stills/at-"+at+".png"))
	if err != nil {
		t.Fatalf("still: %v", err)
	}
	defer f.Close()
	im, err := png.Decode(f)
	if err != nil {
		t.Fatalf("still: %v", err)
	}
	top, bottom = -1, -1
	b := im.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			if r, g, bl, _ := im.At(x, y).RGBA(); kind(r>>8, g>>8, bl>>8) {
				if top < 0 {
					top = y
				}
				bottom = y
				n++
			}
		}
	}
	return
}
