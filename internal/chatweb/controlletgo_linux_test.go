package chatweb

import (
	"bytes"
	"context"
	"image/jpeg"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// Nothing stays held down for the user: a touch still down when control ends is cancelled,
// and when the picture's size changes (the "up" for the old picture is dropped) the keys,
// the button and the touch are let go at once.
func TestControlLetsGoOfTouchAndOnResize(t *testing.T) {
	v, f := controlView(t)
	if !v.take("L") {
		t.Fatal("take")
	}
	n := sized(v, 16, 16, 16, 16)
	from := mark(f)
	if !v.input(msg(n, `[{"type":"touch","phase":"start","points":[{"id":0,"x":1,"y":2}]}]`)) {
		t.Fatal("the touch")
	}
	waitFor(t, "the touch", func() bool { return len(sent(f, from, "Input.dispatchTouchEvent")) == 1 })
	v.release("L")
	waitFor(t, "the touch's cancel", func() bool { return len(sent(f, from, "Input.dispatchTouchEvent")) == 2 })
	if p := sent(f, from, "Input.dispatchTouchEvent")[1]["params"].(map[string]any); p["type"] != "touchCancel" {
		t.Errorf("let go with %v", p)
	}
	// a touch that ended isn't cancelled again
	if !v.take("L") {
		t.Fatal("take again")
	}
	from = mark(f)
	v.input(msg(n, `[{"type":"touch","phase":"start","points":[{"id":0,"x":1,"y":2}]},{"type":"touch","phase":"end"}]`))
	waitFor(t, "the tap", func() bool { return len(sent(f, from, "Input.dispatchTouchEvent")) == 2 })
	v.release("L")
	time.Sleep(50 * time.Millisecond)
	if got := sent(f, from, "Input.dispatchTouchEvent"); len(got) != 2 {
		t.Errorf("a touch that ended was cancelled: %v", got)
	}

	// the picture's size changes under a key, a button and a touch held down
	if !v.take("L") {
		t.Fatal("take a third time")
	}
	from = mark(f)
	v.input(msg(n, `[{"type":"key","down":true,"code":"ShiftLeft","mods":8},{"type":"down","x":1,"y":1,"button":"left"},{"type":"touch","phase":"start","points":[{"id":0,"x":1,"y":2}]}]`))
	waitFor(t, "the three", func() bool {
		return len(sent(f, from, "Input.dispatchKeyEvent", "Input.dispatchMouseEvent", "Input.dispatchTouchEvent")) == 3
	})
	from = mark(f)
	r := &castRun{v: v, ctx: context.Background(), bucket: sidecar.NewBucket(v.now()), fps: castBurst}
	jpg := testJPEG(t, 90)
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(jpg))
	if err != nil || cfg.Width == 16 {
		t.Fatalf("the test's picture: %v %d", err, cfg.Width)
	}
	r.offerJPEG(jpg, 0, 0)
	waitFor(t, "the let-go at the new size", func() bool {
		return len(sent(f, from, "Input.dispatchKeyEvent", "Input.dispatchMouseEvent", "Input.dispatchTouchEvent")) == 3
	})
	types := map[any]bool{}
	for _, m := range sent(f, from, "Input.dispatchKeyEvent", "Input.dispatchMouseEvent", "Input.dispatchTouchEvent") {
		types[m["params"].(map[string]any)["type"]] = true
	}
	if !types["keyUp"] || !types["mouseReleased"] || !types["touchCancel"] {
		t.Errorf("let go with %v", types)
	}
	v.mu.Lock()
	left := len(v.ctl.keys) + v.ctl.buttons + len(v.ctl.touchSid)
	held := v.ctl.held
	v.mu.Unlock()
	if left != 0 || !held {
		t.Errorf("after the new size: %d still held down, in control %v", left, held)
	}
}

// A text event's 16 KB is done beside the browser too, as the plane writes it on: every
// character escaped (six bytes each) is still one record the launcher reads.
func TestControlTakesAFullPaste(t *testing.T) {
	v, f := controlView(t)
	if !v.take("L") {
		t.Fatal("take")
	}
	n := sized(v, 16, 16, 16, 16)
	evs, _, err := sidecar.ParseInput([]byte(`[{"type":"text","paste":true,"text":"` + strings.Repeat(`\u0001`, sidecar.InputTextMax) + `"}]`))
	if err != nil {
		t.Fatal(err)
	}
	rec := sidecar.EncodeInput(sidecar.InputMsg{M: n, Events: evs})
	if len(rec) < 6*sidecar.InputTextMax || len(rec) > sidecar.InputRecordMax {
		t.Fatalf("the record: %d bytes", len(rec))
	}
	from := mark(f)
	if !v.input(rec) {
		t.Fatal("a 16 KB paste wasn't done")
	}
	waitFor(t, "the paste", func() bool { return len(sent(f, from, "Input.insertText")) == 1 })
	if got := sent(f, from, "Input.insertText")[0]["params"].(map[string]any)["text"].(string); len(got) != sidecar.InputTextMax {
		t.Errorf("pasted %d bytes", len(got))
	}
	if v.input(append(rec, make([]byte, sidecar.InputRecordMax)...)) {
		t.Error("a record past the bound was done")
	}
}
