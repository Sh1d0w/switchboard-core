package logring

import (
	"fmt"
	"log"
	"strings"
	"sync"
	"testing"
	"time"
)

func texts(ls []Line) []string {
	out := make([]string, len(ls))
	for i, l := range ls {
		out[i] = l.Text
	}
	return out
}

// A logger's messages come back as lines, oldest first: its date and time stamp off (each line
// has its ts), a message of several lines as that many lines, each with its own seq.
func TestRingKeepsTheLoggersLines(t *testing.T) {
	r := New(DefaultBytes)
	defer r.Close()
	lg := log.New(r, "", log.LstdFlags)
	before := time.Now().UnixMilli()
	lg.Print("listening on http://127.0.0.1:7777")
	lg.Printf("base image:\nstep 1\nstep 2")
	lg.Print("2026/12/15 not a stamp")
	ls, more := r.Lines(Query{})
	want := []string{"listening on http://127.0.0.1:7777", "base image:", "step 1", "step 2", "2026/12/15 not a stamp"}
	if strings.Join(texts(ls), "|") != strings.Join(want, "|") || more {
		t.Fatalf("lines %q (more %v), want %q", texts(ls), more, want)
	}
	for i, l := range ls {
		if l.Seq != uint64(i+1) || l.TS < before || l.TS > time.Now().UnixMilli() {
			t.Errorf("line %d: seq %d, ts %d", i, l.Seq, l.TS)
		}
	}
}

// The cleaner sees each message whole, before it's split into lines and clipped: a secret over
// two lines or across the clip is cleaned all the same.
func TestRingCleansWholeMessagesBeforeClipping(t *testing.T) {
	r := New(DefaultBytes)
	defer r.Close()
	r.SetClean(strings.NewReplacer("SECRET\nVALUE", "•••", "SECRETVALUE", "•••").Replace)
	fmt.Fprint(r, "key: SECRET\nVALUE end\n")
	fmt.Fprint(r, strings.Repeat("x", lineMax-20)+"SECRETVALUE"+strings.Repeat("y", 100)+"\n")
	fmt.Fprint(r, strings.Repeat("é", lineMax)+"\n")
	ls, _ := r.Lines(Query{})
	if len(ls) != 3 || ls[0].Text != "key: ••• end" {
		t.Fatalf("lines %q", texts(ls))
	}
	if !strings.HasPrefix(ls[1].Text, strings.Repeat("x", lineMax-20)+"•••") || strings.Contains(ls[1].Text, "SECRET") {
		t.Errorf("the clipped line: …%q", ls[1].Text[lineMax-10:])
	}
	if len(ls[2].Text) > lineMax+len("…") || !strings.HasSuffix(ls[2].Text, "é…") {
		t.Errorf("a long line is clipped at a character: %d bytes, ends %q", len(ls[2].Text), ls[2].Text[len(ls[2].Text)-6:])
	}
}

// The ring holds at most its size: the oldest lines go, seqs go on.
func TestRingStaysWithinItsSize(t *testing.T) {
	const size = 64 << 10
	r := New(size)
	defer r.Close()
	for i := 0; i < 5000; i++ {
		fmt.Fprintf(r, "line %05d %s\n", i, strings.Repeat("-", 40))
	}
	ls, _ := r.Lines(Query{N: MaxLines})
	cost := 0
	for _, l := range ls {
		cost += lineCost + len(l.Text)
	}
	r.mu.Lock()
	total, kept := r.size, len(r.lines)
	r.mu.Unlock()
	if total > size || kept == 0 || kept >= 5000 || cost > size {
		t.Fatalf("kept %d lines, %d bytes (at most %d)", kept, total, size)
	}
	// (lines may have been dropped as they came, faster than the ring cleans: a line says so)
	if last := ls[len(ls)-1]; !strings.HasPrefix(last.Text, "line 04999") {
		t.Errorf("the newest line: %+v", last)
	}
	for i := 1; i < len(ls); i++ {
		if ls[i].Seq != ls[i-1].Seq+1 {
			t.Fatalf("seq %d after %d", ls[i].Seq, ls[i-1].Seq)
		}
	}
}

// N, Grep (any case) and Before page through the lines, newest page first; more says there are
// older ones.
func TestRingQuery(t *testing.T) {
	r := New(DefaultBytes)
	defer r.Close()
	for i := 1; i <= 10; i++ {
		kind := "info"
		if i%3 == 0 {
			kind = "ERROR"
		}
		fmt.Fprintf(r, "%s %d\n", kind, i)
	}
	check := func(q Query, want string, wantMore bool) {
		t.Helper()
		ls, more := r.Lines(q)
		if got := strings.Join(texts(ls), ","); got != want || more != wantMore {
			t.Errorf("%+v: %q more %v, want %q more %v", q, got, more, want, wantMore)
		}
	}
	check(Query{N: 3}, "info 8,ERROR 9,info 10", true)
	check(Query{N: 3, Before: 8}, "info 5,ERROR 6,info 7", true)
	check(Query{N: 3, Before: 4}, "info 1,info 2,ERROR 3", false)
	check(Query{Grep: "error"}, "ERROR 3,ERROR 6,ERROR 9", false)
	check(Query{Grep: "Error", N: 2}, "ERROR 6,ERROR 9", true)
	check(Query{Grep: "error", Before: 9}, "ERROR 3,ERROR 6", false)
	check(Query{Grep: "nothing"}, "", false)
	check(Query{Before: 1}, "", false)
	if ls, _ := r.Lines(Query{N: 1 << 20}); len(ls) != 10 {
		t.Errorf("a huge N: %d lines", len(ls))
	}
}

// Messages that come faster than they're cleaned are dropped, oldest first, and a line says so;
// none is kept uncleaned.
func TestRingDropsWhatItCantClean(t *testing.T) {
	r := newRing(1 << 10) // (nothing cleans in the background: only a read does)
	r.SetClean(strings.ToUpper)
	for i := 0; i < 100; i++ {
		fmt.Fprintf(r, "message %03d %s\n", i, strings.Repeat(".", 40))
	}
	ls, _ := r.Lines(Query{})
	if len(ls) < 2 || !strings.HasPrefix(ls[0].Text, "(") || !strings.Contains(ls[0].Text, "log messages dropped") {
		t.Fatalf("lines %q", texts(ls))
	}
	for _, l := range ls[1:] {
		if l.Text != strings.ToUpper(l.Text) {
			t.Errorf("kept uncleaned: %q", l.Text)
		}
	}
	if !strings.HasPrefix(ls[len(ls)-1].Text, "MESSAGE 099") {
		t.Errorf("the newest: %q", ls[len(ls)-1].Text)
	}
}

// Loggers and readers at once: every line logged is read back once, in each writer's order.
func TestRingConcurrent(t *testing.T) {
	r := New(DefaultBytes)
	defer r.Close()
	lg := log.New(r, "", 0)
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				lg.Printf("w%d %04d", w, i)
			}
		}()
	}
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
				r.Lines(Query{Grep: "w1"})
			}
		}
	}()
	wg.Wait()
	close(stop)
	ls, _ := r.Lines(Query{N: MaxLines})
	if len(ls) != MaxLines {
		t.Fatalf("%d lines", len(ls))
	}
	last := map[string]int{}
	for i, l := range ls {
		if i > 0 && l.Seq != ls[i-1].Seq+1 {
			t.Fatalf("seq %d after %d", l.Seq, ls[i-1].Seq)
		}
		var w string
		var n int
		if _, err := fmt.Sscanf(l.Text, "%s %d", &w, &n); err != nil {
			t.Fatalf("line %q", l.Text)
		}
		if p, ok := last[w]; ok && n != p+1 {
			t.Fatalf("%s: %d after %d", w, n, p)
		}
		last[w] = n
	}
}

// A held ring keeps nothing, and shows nothing, until it has its cleaner: what was logged
// before then is cleaned like what comes after.
func TestRingHeldUntilItHasACleaner(t *testing.T) {
	r := NewHeld(DefaultBytes)
	defer r.Close()
	fmt.Fprint(r, "starting with secret\n")
	fmt.Fprint(r, "still starting\n")
	if ls, more := r.Lines(Query{}); len(ls) != 0 || more {
		t.Fatalf("read before the cleaner was set: %q", texts(ls))
	}
	r.mu.Lock()
	kept := len(r.lines)
	r.mu.Unlock()
	if kept != 0 {
		t.Fatalf("%d lines kept uncleaned", kept)
	}
	r.SetClean(strings.NewReplacer("secret", "•••").Replace)
	fmt.Fprint(r, "up, secret and all\n")
	ls, _ := r.Lines(Query{})
	if got := strings.Join(texts(ls), "|"); got != "starting with •••|still starting|up, ••• and all" {
		t.Errorf("lines %q", got)
	}
}

// A message over a quarter of the ring is cut at a line's end and says so; one long line with
// no end to cut at is dropped. Neither holds the ring's memory.
func TestRingCutsAMessageTooLong(t *testing.T) {
	r := newRing(64 << 10) // (a message may be 16 KB)
	r.SetClean(strings.ToUpper)
	var msg strings.Builder
	for i := 0; i < 200; i++ {
		fmt.Fprintf(&msg, "part %03d %s\n", i, strings.Repeat("-", 191)) // (200 characters and the line's end)
	}
	if n, err := fmt.Fprint(r, msg.String()); err != nil || n != msg.Len() {
		t.Fatalf("wrote %d of %d: %v", n, msg.Len(), err)
	}
	ls, _ := r.Lines(Query{N: MaxLines})
	if len(ls) != 82 || !strings.HasPrefix(ls[0].Text, "PART 000 ") || !strings.Contains(ls[81].Text, "THE REST OF THIS LOG MESSAGE WAS DROPPED") {
		t.Fatalf("%d lines, first %.20q, last %q", len(ls), ls[0].Text, ls[len(ls)-1].Text)
	}
	if last := ls[80].Text; len(last) != 200 || !strings.HasPrefix(last, "PART 080 ") {
		t.Errorf("cut inside a line: %d characters, %.20q", len(last), last)
	}
	fmt.Fprint(r, strings.Repeat("x", 20000)+"\n")
	fmt.Fprint(r, "after\n")
	ls, _ = r.Lines(Query{N: 2})
	if len(ls) != 2 || !strings.Contains(ls[0].Text, "(1 log messages dropped") || ls[1].Text != "AFTER" {
		t.Errorf("after a line too long: %q", texts(ls))
	}
}

// A cleaner that fails on a message costs that message, not the server.
func TestRingCleanerPanics(t *testing.T) {
	r := newRing(DefaultBytes)
	r.SetClean(func(s string) string {
		if strings.Contains(s, "bad") {
			panic("cleaner")
		}
		return s
	})
	fmt.Fprint(r, "good\nbad secret\n")
	fmt.Fprint(r, "fine\n")
	ls, _ := r.Lines(Query{})
	if len(ls) != 2 || !strings.Contains(ls[0].Text, "withheld") || ls[1].Text != "fine" {
		t.Errorf("lines %q", texts(ls))
	}
}
