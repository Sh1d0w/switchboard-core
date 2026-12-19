package sidecar

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// recWriter collects the records a viewer is written.
type recWriter struct {
	mu   sync.Mutex
	buf  bytes.Buffer
	recs chan struct{}
}

func (w *recWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *recWriter) records(t *testing.T) (types string, payloads [][]byte) {
	t.Helper()
	w.mu.Lock()
	r := bytes.NewReader(append([]byte(nil), w.buf.Bytes()...))
	w.mu.Unlock()
	for {
		typ, p, err := ReadRecord(r)
		if err == io.EOF {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		types += string(typ)
		payloads = append(payloads, p)
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("no %s", what)
}

// The action log: kept whether anyone watches, the last LogKeep for a viewer that joins
// (after its M, before the picture), then each line as it comes, in order; a new picture
// drops the old page's frame.
func TestHubLog(t *testing.T) {
	h := NewHub(func(ctx context.Context, gen int) { <-ctx.Done() }, func(n int) []byte { return []byte(fmt.Sprintf(`{"viewers":%d}`, n)) })
	for i := range LogKeep + 5 {
		h.Log([]byte(fmt.Sprintf(`{"t":%d}`, i)))
	}
	h.Offer(FrameRecord(time.Now(), []byte{0xFF, 0xD8, 0xFF, 1}))
	ctx, cancel := context.WithCancel(context.Background())
	w := &recWriter{}
	done := make(chan struct{})
	go func() { _ = h.Watch(ctx, w, nil); close(done) }()
	waitFor(t, "the backlog", func() bool { s, _ := w.records(t); return len(s) >= 1+LogKeep })
	h.Log([]byte(`{"t":1000}`))
	waitFor(t, "the new line", func() bool { s, _ := w.records(t); return strings.Count(s, "A") == LogKeep+1 })
	types, ps := w.records(t)
	if types[0] != 'M' {
		t.Fatalf("not M first: %q", types[:5])
	}
	var ts []int
	for i, c := range types {
		if c == 'A' {
			var a struct{ T int }
			_ = json.Unmarshal(ps[i], &a)
			ts = append(ts, a.T)
		}
	}
	for i := range ts {
		want := 5 + i
		if i == len(ts)-1 {
			want = 1000
		}
		if ts[i] != want {
			t.Fatalf("line %d is %d, not %d", i, ts[i], want)
		}
	}
	if h.Viewers() != 1 {
		t.Errorf("%d viewers", h.Viewers())
	}
	// (a frame for the old page that no viewer took yet goes with NewPicture)
	h.mu.Lock()
	h.last = nil
	h.mu.Unlock()
	h.NewPicture()
	h.mu.Lock()
	if h.last != nil {
		t.Error("the old picture stays for a newcomer")
	}
	h.mu.Unlock()
	h.End(ScreenEnd{Reason: "the browser stopped"})
	<-done
	cancel()
	if types, _ := w.records(t); types[len(types)-1] != 'E' {
		t.Errorf("no end: %q", types[len(types)-3:])
	}
	// a viewer of an ended hub gets the end at once, and no more lines are kept
	h.Log([]byte(`{"t":2000}`))
	if len(h.log) != LogKeep {
		t.Errorf("%d lines kept", len(h.log))
	}
}

func TestPlainText(t *testing.T) {
	for in, want := range map[string]string{
		"Sign <b>in</b>":                 "Sign <b>in</b>",
		"a\nb\r\n\tc":                    "a b c",
		"  lead  trail  ":                "lead trail",
		"ab‮cd⁦e​f":                      "abcdef",
		"line sep":                       "line sep",
		"bad\xffutf8\x00\x1b[31m":        "badutf8[31m",
		strings.Repeat("é", 250):         strings.Repeat("é", 199) + "…",
		"<img src=https://x.test/a.png>": "<img src=https://x.test/a.png>",
	} {
		if got := PlainText(in, BrowserTextMax); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	if got := PlainText("abcdef", 3); got != "ab…" {
		t.Errorf("%q", got)
	}
}

// The plane re-encodes a browser's records: known fields only, clipped, plain; a frame only
// as a JPEG; A records at most 20 a second on average past the join's backlog, the rest
// said as one "more" line; a record of another type cuts the stream.
func TestBrowserFilter(t *testing.T) {
	f := NewBrowserFilter("v1")
	now := time.Unix(1000, 0)
	f.now = func() time.Time { return now }
	f.last = now
	one := func(typ byte, p string) (string, string) {
		t.Helper()
		out, cut := f.Filter(typ, []byte(p))
		if cut {
			t.Fatalf("%c cut the stream", typ)
		}
		var types, last string
		for _, r := range out {
			types += string(r[0])
			last = string(r[5:])
		}
		return types, last
	}
	_, m := one('M', `{"width":1280,"height":800,"css_width":1280,"css_height":800,"url":"https://x.test/a?b=…","title":"<b>T</b>‮\n","tabs":2,"chrome":"159","max_fps":10,"viewers":1,"n":3,"viewer":"forged","evil":"x"}`)
	var meta BrowserMeta
	_ = json.Unmarshal([]byte(m), &meta)
	if meta.Viewer != "v1" || strings.Contains(m, "evil") || meta.Title != "<b>T</b>" || meta.N != 3 {
		t.Errorf("first M: %s", m)
	}
	if _, m := one('M', `{"width":1,"viewer":"forged"}`); strings.Contains(m, `"viewer":`) {
		t.Errorf("a later M names a viewer: %s", m)
	}
	if ty, _ := one('M', `not json`); ty != "" {
		t.Error("a bad M passed")
	}
	if ty, _ := one('F', "12345678\xFF\xD8\xFFjpeg"); ty != "F" {
		t.Error("a JPEG frame was dropped")
	}
	if ty, _ := one('F', "12345678<svg/>"); ty != "" {
		t.Error("a frame that isn't a JPEG passed")
	}
	_, a := one('A', `{"t":5,"kind":"click","text":"`+strings.Repeat("x", 500)+`","x":-4,"y":99999999,"by":"admin","extra":1}`)
	var got BrowserAction
	if err := json.Unmarshal([]byte(a), &got); err != nil || len([]rune(got.Text)) != BrowserTextMax || *got.X != 0 || *got.Y != browserCoord || got.By != "" || strings.Contains(a, "extra") {
		t.Errorf("A: %s", a)
	}
	// a kind a newer machine writes passes, its text plain (the apps show it); one that isn't
	// a short lower-case word doesn't
	if ty, a := one('A', `{"t":5,"kind":"zoom","text":"zoomed\u202e in\nnow"}`); ty != "A" || !strings.Contains(a, `"text":"zoomed in now"`) {
		t.Errorf("an unknown kind: %q %s", ty, a)
	}
	for _, k := range []string{"System", "a b", "", "averyveryverylongkind", "click\n"} {
		if ty, _ := one('A', `{"t":5,"kind":"`+k+`","text":"x"}`); ty != "" {
			t.Errorf("kind %q passed", k)
		}
	}
	// a machine's address keeps to the launcher's rules
	if _, a := one('A', `{"t":5,"kind":"navigate","text":"went to x","url":"https://u:pw@x.test/reset?token=s3cret&b#frag"}`); !strings.Contains(a, `"url":"https://x.test/reset?token=…\u0026…"`) {
		t.Errorf("A's url: %s", a)
	}
	if _, m := one('M', `{"url":"javascript:alert(1)","chrome":"159.0 do this"}`); !strings.Contains(m, `"url":"javascript:…"`) || !strings.Contains(m, `"chrome":""`) {
		t.Errorf("M's url and version: %s", m)
	}
	if _, a := one('A', `{"t":5,"kind":"type","x":4}`); strings.Contains(a, `"x"`) {
		t.Errorf("half a point: %s", a)
	}
	// the join's backlog passes whole; past the burst, 20 a second, the rest one line
	f2 := NewBrowserFilter("v2")
	f2.now = func() time.Time { return now }
	f2.last = now
	sent := 0
	for range BrowserLogBurst + 50 {
		out, _ := f2.Filter('A', []byte(`{"t":1,"kind":"script","text":"ran a script"}`))
		sent += len(out)
	}
	if sent != BrowserLogBurst {
		t.Errorf("%d sent at once", sent)
	}
	now = now.Add(time.Second)
	out, _ := f2.Filter('K', nil)
	if len(out) != 2 || !strings.Contains(string(out[0]), "…and 50 more") || out[1][0] != 'K' {
		t.Errorf("after a second: %q", out)
	}
	out, _ = f2.Filter('E', []byte(`{"reason":"the browser stopped\u0007","by":"user","x":1}`))
	if len(out) != 1 || string(out[0][5:]) != `{"reason":"the browser stopped","by":"user"}` {
		t.Errorf("E: %q", out)
	}
	if out, _ := f2.Filter('E', []byte(`{"reason":"x","by":"admin"}`)); string(out[0][5:]) != `{"reason":"x"}` {
		t.Errorf("an E's unknown by: %q", out)
	}
	if out, _ := f2.Filter('E', []byte(`{`)); string(out[0][5:]) != string(StreamCutEnd) {
		t.Errorf("a bad E: %q", out)
	}
	if _, cut := f2.Filter('Z', nil); !cut {
		t.Error("an unknown record didn't cut the stream")
	}
	// (who is in control is the plane's to say: a machine's C record goes no further)
	if out, cut := f2.Filter('C', []byte(`{"held":true,"you":true,"idle_s":300}`)); len(out) != 0 || cut {
		t.Errorf("a machine's C: %q", out)
	}
}

// An end record stays a viewer's last: a frame offered after it (a capture's last, or after
// the hub's end) never takes its place, and Drained waits for the viewers to go.
func TestEndStaysLast(t *testing.T) {
	h := NewHub(func(ctx context.Context, gen int) { <-ctx.Done() }, func(int) []byte { return []byte(`{}`) })
	v := &viewer{slot: make(chan []byte, 1)}
	h.mu.Lock()
	h.viewers[v] = struct{}{}
	h.mu.Unlock()
	h.Fail(0, ScreenEnd{Reason: "x"})
	h.Offer(FrameRecord(time.Now(), []byte{0xFF, 0xD8, 0xFF, 1}))
	if rec := <-v.slot; rec[0] != RecEnd {
		t.Errorf("after Fail: %q", rec[0])
	}
	h.End(ScreenEnd{Reason: "the browser stopped"})
	h.Offer(FrameRecord(time.Now(), []byte{0xFF, 0xD8, 0xFF, 1}))
	h.Log([]byte(`{}`))
	if rec := <-v.slot; rec[0] != RecEnd {
		t.Errorf("after End: %q", rec[0])
	}
	t0 := time.Now()
	h.Drained(50 * time.Millisecond)
	if time.Since(t0) < 50*time.Millisecond {
		t.Error("drained with a viewer")
	}
	h.mu.Lock()
	delete(h.viewers, v)
	h.mu.Unlock()
	// (a wait would take the whole minute; returning at once takes no time even on a loaded machine)
	t0 = time.Now()
	h.Drained(time.Minute)
	if time.Since(t0) > 30*time.Second {
		t.Error("waited without viewers")
	}
}

// A newcomer's log goes before its first frame, every time: a line's point is in the frame
// that follows it.
func TestLogBeforeTheFrame(t *testing.T) {
	for range 30 {
		h := NewHub(func(ctx context.Context, gen int) { <-ctx.Done() }, func(n int) []byte { return []byte(`{}`) })
		for i := range 3 {
			h.Log([]byte(fmt.Sprintf(`{"t":%d}`, i)))
		}
		// (a capture runs once someone watches: the frame is offered to a first viewer, and
		// the one looked at joins after it)
		ctx, cancel := context.WithCancel(context.Background())
		first := &recWriter{}
		go func() { _ = h.Watch(ctx, first, nil) }()
		waitFor(t, "the first viewer", func() bool { return h.Viewers() == 1 })
		h.Offer(FrameRecord(time.Now(), []byte{0xFF, 0xD8, 0xFF, 1}))
		w := &recWriter{}
		go func() { _ = h.Watch(ctx, w, nil) }()
		waitFor(t, "the newcomer's records", func() bool { s, _ := w.records(t); return len(s) >= 5 })
		cancel()
		if types, _ := w.records(t); !strings.HasPrefix(strings.ReplaceAll(types, "M", ""), "AAAF") {
			t.Fatalf("the records' order: %q", types)
		}
	}
}

// ViewerURL: what a machine says of an address keeps to the launcher's rules, and the
// launcher's own forms (chatweb's TestShownURL checks all of them) pass as they are.
func TestViewerURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://x.test/reset?token=s3cret":          "https://x.test/reset?token=…",
		"https://x.test/reset?token=…":               "https://x.test/reset?token=…",
		"https://u:pw@x.test/a?b=1&c=2&d#frag":       "https://x.test/a?b=…&c=…&…",
		"https://x.test/a#access_token=s3cret":       "https://x.test/a",
		"https://x.test/…":                           "https://x.test/…",
		"HTTPS://x.test/":                            "https://x.test/",
		"https://x.test\\@evil.test/":                "https://x.test\\@evil.test/",
		"data:text/html,<script>s3cret</script>":     "data:…",
		"blob:https://x.test/0b1e-s3cret":            "blob:…",
		"javascript://x.test/%0aalert(1)":            "javascript:…",
		"view-source:https://u:pw@x.test/a?t=s3cret": "view-source:…",
		"mailto:someone@x.test?subject=s3cret":       "mailto:…",
		"about:blank?\u202es3cret":                   "about:blank",
		"about:blank#s3cret":                         "about:blank",
		"file:///sb/browser/a.html?x=1":              "file:///sb/browser/a.html?x=…",
		"https://x.test/a?\u202eevil=s3cret":         "https://x.test/a?evil=…",
		"https://x.test/a\nb?t=s3cret":               "https://x.test/a b?t=…",
		"not a url":                                  "",
		"1https://x.test/":                           "",
		"":                                           "",
		"https://u:pw@x.test/a?" + strings.Repeat("k=v&", BrowserAddrMax): "https://x.test/…",
		"https://x.test/" + strings.Repeat("a", 400):                      "https://x.test/" + strings.Repeat("a", 284) + "…",
	} {
		got := ViewerURL(in)
		if got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
		if again := ViewerURL(got); again != got {
			t.Errorf("%q isn't kept as it is: %q", got, again)
		}
	}
}
