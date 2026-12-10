package runner

import (
	"encoding/json"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// switchboard_video (video/): the pure parts under Node's test runner (ops' checks and their
// words, time mapping through cuts and speed, ASS escaping, hand-drawn marks, part hashing).
func TestVideoUnits(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	cmd := exec.Command(node, "--test", "unit.test.ts")
	cmd.Dir = filepath.Join("video", "testdata")
	cmd.Env = append(os.Environ(), "NODE_NO_WARNINGS=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node --test: %v\n%s", err, out)
	}
}

// switchboard_video through its actions on generated media, against a fake control socket that
// answers as the server does: new, edit (cut, a circle, a lower third, a zoom, a title card, a
// logo, a caption, a mute), render (checks all pass; the circle's colour is there inside its
// time and not outside it; a caption's "{\an8}" is words, not a tag), deliver, the user's
// notes on version 1, an edit by note ids, version 2 with an answer per note, undo; a black
// second blocks deliver. In the chat image (ffmpeg, the fonts); elsewhere it skips.
func TestVideo(t *testing.T) {
	if _, err := os.Stat("/.dockerenv"); err != nil && os.Getenv("SB_TEST_RECORD") == "" {
		t.Skip("runs in a container (the chat image) or with SB_TEST_RECORD=1")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed (it is in the chat image)", tool)
		}
	}
	dir := t.TempDir()
	work, sock, home := filepath.Join(dir, "work"), filepath.Join(dir, "sock"), filepath.Join(dir, "home")
	for _, d := range []string{work, sock, filepath.Join(home, ".config", "opencode")} {
		os.MkdirAll(d, 0o755)
	}
	// a model that sees pictures (the "looked" gate applies)
	os.WriteFile(filepath.Join(home, ".config", "opencode", "opencode.json"), []byte(`{"model":"sb/m","provider":{"sb":{"models":{"m":{"modalities":{"input":["text","image"]}}}}}}`), 0o644)
	cmd := exec.Command(node, filepath.Join("video", "testdata", "smoke.ts"))
	cmd.Env = append(os.Environ(), "SB_WORK_DIR="+work, "SB_SOCK_DIR="+sock, "HOME="+home, "SB_VIDEO_WAIT=280")
	b, err := cmd.CombinedOutput()
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	type res struct {
		Text    string
		IsError bool
		Image   bool
	}
	var out map[string]json.RawMessage
	if err2 := json.Unmarshal([]byte(lines[len(lines)-1]), &out); err2 != nil {
		t.Fatalf("node: %v %v\n%s", err, err2, b)
	}
	get := func(k string) res {
		var r res
		json.Unmarshal(out[k], &r)
		return r
	}
	want := func(k string, isErr bool, sub ...string) {
		r := get(k)
		if r.IsError != isErr {
			t.Errorf("%s: error %v, want %v: %s", k, r.IsError, isErr, r.Text)
		}
		for _, s := range sub {
			if !strings.Contains(r.Text, s) {
				t.Errorf("%s: no %q in %s", k, s, r.Text)
			}
		}
	}
	want("new", false, "A: /work/a.mp4, 0:12.0, 1280×720, 30 fps", "B: /work/b.mov, 0:06.0")
	if !get("new").Image {
		t.Error("new: no contact sheet")
	}
	want("dup", true, "already a project")
	want("badop", true, "past the end (18). Did you mean 18?")
	want("typo", true, "form isn't a field of callout")
	want("atomic", true, "Nothing was changed")
	want("edit", false, "Duration 0:18.0 → 0:18.0")
	want("deliverEarly", true, "no render")
	want("render", false, "ok Format", "ok Length: 540 frames", "ok Review copy", "ok Loudness", "ok Black", "ok Frozen", "ok Ops")
	want("look", false, "circle c1")
	want("deliverNoSummary", true, "give summary")
	want("deliver", false, "Delivered as version 1")
	// (a format 1 file, as sent before marks: its circle is read as the area it covered)
	want("notes", false, "N1 · v1 0:03.2", "N2 · v1 0:06.5–0:07.5", `Use N1…N2 as a time or a place in edit ops (at: "N1"; box: "N1" (the area); a range note as from: "N2" (its whole range))`,
		"the user marked an area 10–30% from the left, 10–30% from the top", "Marks show where; the note's words say what to do.")
	want("edit2", false, "c2 circle", "Duration 0:18.0 → 0:17.0")
	want("render3", false, "ok Length: 510 frames")
	want("deliverNoChanges", true, "N1, N2 have none")
	want("deliver2", false, "version 2")
	want("undo", false, "Undone")
	want("blkRender", false, "FAIL Black")
	want("blkDeliver", true, "a check failed: Black")
	var px struct{ Inside, Before, After, CapBottom, CapTop int }
	json.Unmarshal(out["pixels"], &px)
	if px.Inside < 300 || px.Before != 0 || px.After != 0 {
		t.Errorf("the circle's colour: %+v (inside its time, before and after it)", px)
	}
	if px.CapBottom < 50 || px.CapTop != 0 {
		t.Errorf("the caption {\\an8}…: %+v (it must stay low: its braces are words)", px)
	}
	var d2 []struct {
		Version int
		Changes []struct {
			N            int
			Status, Text string
			At           *float64
		}
		FromNotes *struct{ Version, Count int } `json:"from_notes"`
	}
	var working int
	json.Unmarshal(out["working"], &working)
	if working < 1 {
		t.Errorf("no background job said the chat is working (POST /working): idle stop would take the container mid-job")
	}
	json.Unmarshal(out["delivered2"], &d2)
	if len(d2) != 2 || len(d2[1].Changes) != 2 || d2[1].FromNotes == nil || d2[1].FromNotes.Version != 1 || d2[1].FromNotes.Count != 2 {
		t.Errorf("version 2: %s", out["delivered2"])
	} else if c := d2[1].Changes; c[0].At == nil || c[1].At == nil || math.Abs(*c[0].At-3.2) > 0.05 || math.Abs(*c[1].At-6.5) > 0.05 {
		// lines sent without a time get their note's place: N1 where it plays, N2 (cut) where the cut is
		t.Errorf("version 2's changes have no time of their notes (3.2, 6.5): %s", out["delivered2"])
	}
}
