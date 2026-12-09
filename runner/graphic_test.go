package runner

import (
	"encoding/json"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// switchboard_graphic (graphic/): a two-page source with a screen in a phone draws two PNGs at
// their sizes (a store screenshot and a feature graphic) and a sheet, with no problems; a title
// too long, a picture that isn't there or is a link out of the workspace, a page of too many blocks, a diagram
// without arrows and arrow labels with no room clear of the things and each other are reported (a label too wide for
// every gap of its chain too: it isn't put far from its arrow instead; a chain whose labels are wider than its gaps
// has them in a lane over the arrows: no problem); a path outside the workspace, a bad name and an empty source are refused. Names
// every object has ("constructor") are no size, theme, block or place; "image:" inside a block is no picture; a
// run of fewer pages leaves none of the run before.
// In the chat image (Chromium); elsewhere it skips.
func TestGraphic(t *testing.T) {
	if _, err := os.Stat("/.dockerenv"); err != nil && os.Getenv("SB_TEST_RECORD") == "" {
		t.Skip("runs in a container (the chat image) or with SB_TEST_RECORD=1")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	if _, err := exec.LookPath("chromium"); err != nil {
		t.Skip("chromium is not installed (it is in the chat image)")
	}
	work := t.TempDir()
	cmd := exec.Command(node, "--input-type=module", "-e", graphicScript)
	cmd.Dir = "."
	cmd.Env = append(os.Environ(), "SB_WORK_DIR="+work, "HOME="+work)
	b, err := cmd.CombinedOutput()
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	type res struct {
		Text    string
		IsError bool
		Image   string
	}
	var out map[string]res
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &out); err != nil {
		t.Fatalf("node: %v\n%s", err, b)
	}
	good := out["good"]
	if good.IsError || !strings.Contains(good.Text, "Drew 2 pages") || strings.Count(good.Text, "no problems found") != 2 {
		t.Fatalf("the good graphic: %+v", good)
	}
	if good.Image == "" {
		t.Error("the good graphic has no sheet")
	}
	for f, size := range map[string][2]int{"good-1.png": {1080, 1920}, "good-2.png": {1024, 500}} {
		r, err := os.Open(filepath.Join(work, ".scratch", "graphics", "good", f))
		if err != nil {
			t.Fatal(err)
		}
		c, err := png.DecodeConfig(r)
		r.Close()
		if err != nil || c.Width != size[0] || c.Height != size[1] {
			t.Errorf("%s: %dx%d (%v), want %dx%d", f, c.Width, c.Height, err, size[0], size[1])
		}
	}
	if _, err := os.Stat(filepath.Join(work, ".scratch", "graphics", "good", "graphic.txt")); err != nil {
		t.Error("the source isn't saved: ", err)
	}
	for k, want := range map[string]string{
		"long":     "the title takes more than",
		"missing":  "nope.png: no such file",
		"crowded":  "the blocks",
		"noarrows": "the diagram has no arrows",
		"linked":   "/work/link.png isn't in your workspace",
		"hostile":  "hostile.png (1080×1920, center): \n  - note \"constructor | here\": start it with a place",
		"fenced":   "fenced.png (1080×1080, poster): no problems found\nLook at the sheet",
		"chain":    "chain.png (1080×1080, poster): no problems found\nLook at the sheet",
		"covered":  "overlap: shorten them, or give the diagram fewer arrows or a larger size",
		"tight":    "the arrow label \"synchronisation\" covers \"A\"",
		"again":    "Drew 1 page",
	} {
		if r := out[k]; r.IsError || !strings.Contains(r.Text, want) {
			t.Errorf("%s: want a problem %q, got %+v", k, want, r)
		}
	}
	for k, want := range map[string]string{
		"outside": "isn't in your workspace",
		"name":    "give the graphic a name",
		"empty":   "nothing to draw",
		"sheet":   "\"sheet\" is the sheet of its pages",
	} {
		if r := out[k]; !r.IsError || !strings.Contains(r.Text, want) {
			t.Errorf("%s: want the error %q, got %+v", k, want, r)
		}
	}
	// drawn as two pages, then as one: only the one page and its sheet are left beside the source
	left, _ := filepath.Glob(filepath.Join(work, ".scratch", "graphics", "again", "*.png"))
	for i := range left {
		left[i] = filepath.Base(left[i])
	}
	if strings.Join(left, " ") != "again.png sheet.png" {
		t.Errorf("after a run of one page the folder has %v", left)
	}
}

const graphicScript = `
import { graphic } from "./graphic/tool.ts";
import fs from "node:fs";
const w = process.env.SB_WORK_DIR;
// a phone screen: 1080x2340, a few coloured bands (a PNG, written by hand: no image library)
import zlib from "node:zlib";
function png(file, W, H) {
  const row = (y) => { const r = Buffer.alloc(1 + W * 3); for (let x = 0; x < W; x++) { const b = Math.floor(y / (H / 6)); r[1 + x * 3] = 40 + b * 30; r[2 + x * 3] = 60; r[3 + x * 3] = 200 - b * 20; } return r; };
  const raw = Buffer.concat(Array.from({ length: H }, (_, y) => row(y)));
  const crc = (buf) => { let c, t = []; for (let n = 0; n < 256; n++) { c = n; for (let k = 0; k < 8; k++) c = c & 1 ? 0xedb88320 ^ (c >>> 1) : c >>> 1; t[n] = c >>> 0; } let x = 0xffffffff; for (const b of buf) x = t[(x ^ b) & 255] ^ (x >>> 8); return (x ^ 0xffffffff) >>> 0; };
  const chunk = (type, data) => { const l = Buffer.alloc(4); l.writeUInt32BE(data.length); const td = Buffer.concat([Buffer.from(type), data]); const c = Buffer.alloc(4); c.writeUInt32BE(crc(td)); return Buffer.concat([l, td, c]); };
  const ihdr = Buffer.alloc(13); ihdr.writeUInt32BE(W, 0); ihdr.writeUInt32BE(H, 4); ihdr[8] = 8; ihdr[9] = 2;
  fs.writeFileSync(file, Buffer.concat([Buffer.from([137, 80, 78, 71, 13, 10, 26, 10]), chunk("IHDR", ihdr), chunk("IDAT", zlib.deflateSync(raw)), chunk("IEND", Buffer.alloc(0))]));
}
png(w + "/screen.png", 1080, 2340);
const out = {};
const keep = (r) => ({ text: r.text, isError: r.isError, image: r.image || "" });
out.good = keep(await graphic({ name: "good", content: [
  "size: phone", "theme: midnight", "brand: Acme", "kicker: Plans the work",
  "# It plans the work and **starts the agents**.", "One message; it splits the job.",
  "image: /work/screen.png", "note: top-right | Two PRs opened", "note: bottom-left | Any model",
  "---", "size: feature", "# The same team, **in your pocket**.", "Chats and approvals on your phone.", "badges: Self-hosted · No accounts", "image: /work/screen.png",
].join("\n") }));
out.long = keep(await graphic({ name: "long", content: "# " + "A very long headline that goes on and on about everything the product can do ".repeat(4) + "\nimage: /work/screen.png" }));
out.missing = keep(await graphic({ name: "missing", content: "# Hello\nimage: /work/nope.png" }));
out.crowded = keep(await graphic({ name: "crowded", content: "size: feature\n# Many\n` + "```" + `steps\n" + Array.from({ length: 14 }, (_, i) => "Step number " + i + " | a detail that is long enough to wrap | you").join("\n") + "\n` + "```" + `" }));
out.noarrows = keep(await graphic({ name: "noarrows", content: "size: square\n# Parts\n` + "```" + `diagram\nuser: You\nserver: API\n` + "```" + `" }));
fs.symlinkSync("/etc/hostname", w + "/link.png");
out.linked = keep(await graphic({ name: "linked", content: "# Hello\nimage: /work/link.png" }));
out.hostile = keep(await graphic({ name: "hostile", content: "size: constructor\ntheme: constructor\nfont: constructor\n# Hello\nA line.\nnote: constructor | here\nimage: /work/screen.png\nlayout: center\ndevice: plain" }));
out.fenced = keep(await graphic({ name: "fenced", content: "size: square\n# Parts\n` + "```" + `diagram\nimage: Thumbnails\nlogo: Brand\nThumbnails -> Brand : made from\n` + "```" + `\n` + "```" + `constructor\n<img src=x>\n` + "```" + `" }));
// a chain of five with labels wider than the gaps between its things (the 2026-12-09 graphic): each label clear of the things
out.chain = keep(await graphic({ name: "chain", content: "size: square\n# How an order email gets sent\n` + "```" + `diagram\nserver: Order Service :: publishes order events\ndatabase: Kafka :: event queue\n:bot: Mailer :: renders the template\ncloud: SendGrid :: email delivery\nuser: Customer :: inbox\nOrder Service -> Kafka : publish event\nKafka -> Mailer : consume event\nMailer -> SendGrid : send email\nSendGrid -> Customer : delivered\n` + "```" + `\n` + "```" + `stats\n-97% | failed emails | 3% → 0.1%\n-95% | send time | 40 s → 2 s\n` + "```" + `" }));
// eight long labels between two things: no room for them all
out.covered = keep(await graphic({ name: "covered", content: "size: square\n# Crowded\n` + "```" + `diagram\nserver: Alpha\nserver: Beta\n" + ["first", "second", "third", "fourth", "fifth", "sixth", "seventh", "eighth"].map((n) => "Alpha -> Beta : the " + n + " very long label about what happens here").join("\n") + "\n` + "```" + `" }));
// a word wider than every gap of a chain: told, not put far from its arrow where there would be room
out.tight = keep(await graphic({ name: "tight", content: "size: square\n# Tight\n` + "```" + `diagram\n" + [..."ABCDEFGH"].map((n) => "server: " + n).join("\n") + "\n" + [..."ABCDEFG"].map((n, i) => n + " -> " + "BCDEFGH"[i] + " : synchronisation").join("\n") + "\n` + "```" + `" }));
await graphic({ name: "again", content: "# One\nA line.\n---\n# Two\nA line." });
out.again = keep(await graphic({ name: "again", content: "# One\nA line." }));
out.sheet = keep(await graphic({ name: "sheet", content: "# One" }));
out.outside = keep(await graphic({ name: "outside", file: "/etc/passwd" }));
out.name = keep(await graphic({ name: "../x", content: "# Hi" }));
out.empty = keep(await graphic({ name: "empty", content: "size: phone\ntheme: ocean" }));
console.log(JSON.stringify(out));
`
