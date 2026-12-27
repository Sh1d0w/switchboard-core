package chatdev

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// px makes a w×h frame whose pixel (x, y) holds its own coordinates.
func px(w, h int) frame {
	f := frame{W: w, H: h, Pix: make([]byte, w*h*4)}
	for y := range h {
		for x := range w {
			i := (y*w + x) * 4
			f.Pix[i], f.Pix[i+1], f.Pix[i+2], f.Pix[i+3] = byte(x), byte(y), 7, 255
		}
	}
	return f
}

func at(f frame, x, y int) [2]byte {
	i := (y*f.W + x) * 4
	return [2]byte{f.Pix[i], f.Pix[i+1]}
}

// The four rotations: the guest's ROTATION_90 lies clockwise in the buffer, so its top-right
// corner is the upright picture's top-left; 270 the other way; 180 upside down; 0 as it is.
func TestRotateFrame(t *testing.T) {
	src := px(3, 5) // portrait, as the emulator's buffer
	for _, c := range []struct {
		r          int
		w, h       int
		tl, tr, bl [2]byte // the upright picture's corners: which source pixel each is
	}{
		{0, 3, 5, [2]byte{0, 0}, [2]byte{2, 0}, [2]byte{0, 4}},
		{1, 5, 3, [2]byte{2, 0}, [2]byte{2, 4}, [2]byte{0, 0}},
		{2, 3, 5, [2]byte{2, 4}, [2]byte{0, 4}, [2]byte{2, 0}},
		{3, 5, 3, [2]byte{0, 4}, [2]byte{0, 0}, [2]byte{2, 4}},
	} {
		f := rotateFrame(src, c.r)
		if f.W != c.w || f.H != c.h || len(f.Pix) != c.w*c.h*4 {
			t.Fatalf("r=%d: %dx%d (%d bytes)", c.r, f.W, f.H, len(f.Pix))
		}
		if got := [3][2]byte{at(f, 0, 0), at(f, f.W-1, 0), at(f, 0, f.H-1)}; got != [3][2]byte{c.tl, c.tr, c.bl} {
			t.Errorf("r=%d: corners %v, want %v %v %v", c.r, got, c.tl, c.tr, c.bl)
		}
		if c.r != 0 && f.Rotation != c.r {
			t.Errorf("r=%d: the frame's rotation %d", c.r, f.Rotation)
		}
		// every source pixel once
		seen := map[[2]byte]bool{}
		for y := range f.H {
			for x := range f.W {
				seen[at(f, x, y)] = true
			}
		}
		if len(seen) != 15 {
			t.Errorf("r=%d: %d distinct pixels", c.r, len(seen))
		}
	}
	if f := rotateFrame(src, 9); f.W != 3 || f.H != 5 { // (not a rotation: as it is)
		t.Errorf("r=9: %dx%d", f.W, f.H)
	}
	if f := rotateFrame(frame{W: 3, H: 5, Pix: make([]byte, 10)}, 1); f.W != 3 { // (a short buffer: as it is)
		t.Errorf("short: %dx%d", f.W, f.H)
	}
}

// The chat's adb answers what it likes: only mCurrentRotation=ROTATION_0/90/180/270 counts.
func TestParseRotation(t *testing.T) {
	for in, want := range map[string]int{
		"  mCurrentRotation=ROTATION_0 mLastOrientation=-1":  0,
		"mCurrentRotation=ROTATION_90":                       1,
		"x\n    mCurrentRotation=ROTATION_180\n":             2,
		"mCurrentRotation=ROTATION_270 mUserRotation=ROT_90": 3,
	} {
		if r, ok := ParseRotation(in); !ok || r != want {
			t.Errorf("%q: %d %v, want %d", in, r, ok, want)
		}
	}
	for _, in := range []string{"", "mCurrentRotation=ROTATION_45", "mCurrentRotation=ROTATION_900", "ROTATION_90", "mCurrentRotation=7", strings.Repeat("x", 1<<16)} {
		if r, ok := ParseRotation(in); ok {
			t.Errorf("%.40q: %d accepted", in, r)
		}
	}
}

// Real answers: `dumpsys window displays` on the Google APIs images of API 34, 35 and 36
// (emulator 37.3.10, Settings on top, user_rotation set), whole, and the one line the
// device's grep gives the server (the same on all three).
func TestParseRotationRealDumps(t *testing.T) {
	for file, want := range map[string]int{
		"testdata/dumpsys-window-displays-api34-rotation3.txt": 3,
		"testdata/dumpsys-window-displays-api35-rotation0.txt": 0,
		"testdata/dumpsys-window-displays-api36-rotation1.txt": 1,
	} {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if r, ok := ParseRotation(string(b)); !ok || r != want {
			t.Errorf("%s: %d %v, want %d", file, r, ok, want)
		}
	}
	for line, want := range map[string]int{
		"      mCurrentRotation=ROTATION_0\n":   0,
		"      mCurrentRotation=ROTATION_90\n":  1,
		"      mCurrentRotation=ROTATION_270\n": 3,
	} {
		if r, ok := ParseRotation(line); !ok || r != want {
			t.Errorf("%q: %d %v", line, r, ok)
		}
	}
}

// A rotation change sends the next frame at once, upright, after a meta record with its new
// size and rotation, even when the screen has been still long enough to be polled slowly.
func TestScreenHubRotation(t *testing.T) {
	still := px(40, 80)
	h := newScreenHub(func(ctx context.Context, w, hh int) (frame, error) {
		f := still
		f.Pix = append([]byte(nil), still.Pix...)
		return f, nil
	}, 40, 80)
	h.still = 300 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pr, pw := io.Pipe()
	go func() { _ = h.watch(ctx, pw, nil); pw.Close() }()
	type rec struct {
		typ  byte
		p    []byte
		when time.Time
	}
	recs := make(chan rec, 64)
	go func() {
		for {
			typ, p, err := ReadRecord(pr)
			if err != nil {
				close(recs)
				return
			}
			recs <- rec{typ, p, time.Now()}
		}
	}()
	next := func(typ byte, within time.Duration) rec {
		t.Helper()
		end := time.After(within)
		for {
			select {
			case r, ok := <-recs:
				if !ok {
					t.Fatalf("the stream ended waiting for %c", typ)
				}
				if r.typ == typ {
					return r
				}
			case <-end:
				t.Fatalf("no %c within %v", typ, within)
			}
		}
	}
	next('F', 2*time.Second)
	time.Sleep(h.still + 2*h.fast) // (still: polled once a second now)
	for len(recs) > 0 {
		<-recs
	}
	for _, c := range []struct{ r, w, h int }{{1, 80, 40}, {2, 40, 80}, {3, 80, 40}, {0, 40, 80}} {
		t0 := time.Now()
		h.setRotation(c.r)
		var m ScreenMeta
		if err := json.Unmarshal(next('M', time.Second).p, &m); err != nil || m.Width != c.w || m.Height != c.h || m.Rotation != c.r {
			t.Fatalf("r=%d: meta %+v %v", c.r, m, err)
		}
		f := next('F', time.Second)
		if d := f.when.Sub(t0); d > 600*time.Millisecond {
			t.Errorf("r=%d: the turned frame came after %v (held by the still screen's pace)", c.r, d)
		}
	}
	h.setRotation(5) // (ignored)
	h.setRotation(-1)
	if r := h.rot.Load(); r != 0 {
		t.Errorf("an out-of-range rotation was taken: %d", r)
	}
}

// The manager asks for the rotation only while the screen is watched (two streams: until both
// end), at most every rotationEvery, tells the launcher only answers 0..3, keeps the last good
// one through errors and nonsense, and hands back the adb use its question made.
func TestDeviceRotationPoll(t *testing.T) {
	r := newRig(t)
	r.m.rotEvery = 40 * time.Millisecond
	every := r.m.rotEvery
	var calls atomic.Int32
	answers := []any{1, 7, errors.New("adb: no devices"), -1, 1, 3}
	var mu sync.Mutex
	r.m.cfg.Rotation = func(ctx context.Context, thread string) (int, error) {
		n := int(calls.Add(1)) - 1
		mu.Lock()
		defer mu.Unlock()
		switch a := answers[min(n, len(answers)-1)].(type) {
		case error:
			return 0, a
		default:
			return a.(int), nil
		}
	}
	r.chat("tchat000021")
	open := func() context.CancelFunc {
		ctx, cancel := context.WithCancel(context.Background())
		pr, pw := io.Pipe()
		go func() { _ = r.m.Screen(ctx, "tchat000021", pw, func() {}); pw.Close() }()
		go func() { _, _ = io.Copy(io.Discard, pr) }()
		return cancel
	}
	if calls.Load() != 0 {
		t.Fatal("asked before anyone watched")
	}
	c1 := open()
	c2 := open()
	waitFor(t, func() bool { return calls.Load() >= int32(len(answers)+2) })
	c1()
	n := calls.Load()
	time.Sleep(5 * every)
	if calls.Load() <= n {
		t.Fatal("the poll stopped while a stream was still open")
	}
	c2()
	time.Sleep(3 * every)
	n = calls.Load()
	time.Sleep(5 * every)
	if calls.Load() != n {
		t.Fatalf("still asking after the last viewer went (%d → %d)", n, calls.Load())
	}
	r.f.mu.Lock()
	got := append([]string(nil), r.f.Rotations...)
	r.f.mu.Unlock()
	// every question is told as it starts and as it ends (the nonsense and the error end
	// without an answer: the last good one stays), never two at once
	for i, g := range got {
		if want := i%2 == 0; (g == "ask") != want {
			t.Fatalf("told out of turn at %d: %v", i, got)
		}
		if g != "ask" && !strings.Contains("0 1 2 3 none", g) {
			t.Errorf("told %q", g)
		}
	}
	joined := strings.Join(got, ",")
	if !strings.HasPrefix(joined, "ask,1,") || !strings.Contains(joined, ",3") || !strings.Contains(joined, ",none") || len(got)%2 != 0 {
		t.Errorf("told: %s", joined)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatal("timed out")
}

// The manager's question's adb use isn't the chat's: while it runs the use from before is
// reported, and at its end what it used is taken back; the chat's own use before it stays.
func TestADBUseQuestion(t *testing.T) {
	var u adbUse
	u.touch(1000) // the chat's last use
	u.begin(4000)
	u.touch(4100) // the question's own bytes, through the relay
	if got := u.reported(4150); got != 1000 {
		t.Fatalf("reported during the question: %d", got)
	}
	u.end(4200)
	if got := u.reported(4300); got != 1000 {
		t.Fatalf("after the question: %d", got)
	}
	u.touch(5000) // the chat again
	u.begin(6000) // a question that used nothing
	u.end(6100)
	if got := u.reported(6200); got != 5000 {
		t.Fatalf("the chat's own use was taken back: %d", got)
	}
	u.begin(7000) // a question never ended: over after askFor
	u.touch(7100)
	if got := u.reported(7000 + askFor.Milliseconds() + 1); got != 7100 {
		t.Fatalf("a question never ended hid the use: %d", got)
	}
	u.end(7000 + askFor.Milliseconds() + 2) // (too late: nothing taken back)
	if got := u.reported(20000); got != 7100 {
		t.Fatalf("a late end took the use back: %d", got)
	}
	u.end(30000) // (no question: nothing)
	if got := u.reported(30000); got != 7100 {
		t.Fatalf("%d", got)
	}
	// The chat's own adb at work while someone watches (a test run's output, an install): a
	// question that meets it moves far more than its own few bytes, and the use stays, during
	// the question and after it, question after question.
	for at := int64(40000); at < 100000; at += 2000 {
		u.begin(at)
		u.used(at+100, 600)    // (the question's own)
		u.used(at+900, 64<<10) // (the chat's)
		if got := u.reported(at + 1000); got != at+900 {
			t.Fatalf("the chat's use hidden during a question: %d, want %d", got, at+900)
		}
		u.end(at + 1990)
		if got := u.reported(at + 1995); got != at+900 {
			t.Fatalf("the chat's use taken back with a question: %d, want %d", got, at+900)
		}
	}
	u.begin(200000) // (and a question alone, with the adb server's start: still not use)
	u.used(200100, 3<<10)
	u.end(200200)
	if got := u.reported(200300); got != 98900 {
		t.Fatalf("a question's own bytes counted as use: %d", got)
	}
}
