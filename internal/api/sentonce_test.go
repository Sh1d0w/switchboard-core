package api

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A message sent again with its client_id (a Retry after the answer was lost) is posted once.
func TestMessageClientIDPostsOnce(t *testing.T) {
	a, th := attachmentAPI(t)
	h := New(a.e, a.base, nil)
	users := func() int {
		evs, _ := a.st.Events("", th.ID, 0, 100)
		n := 0
		for _, e := range evs {
			if e.Type == "user_message" {
				n++
			}
		}
		return n
	}
	path := "/api/v1/threads/" + th.ID + "/messages"
	if code, out := do(t, h, "POST", path, "", `{"text":"one","client_id":"c-1"}`); code != 200 || out["duplicate"] != nil {
		t.Fatalf("first: %d %v", code, out)
	}
	if code, out := do(t, h, "POST", path, "", `{"text":"one","client_id":"c-1"}`); code != 200 || out["duplicate"] != true {
		t.Fatalf("again: %d %v", code, out)
	}
	if n := users(); n != 1 {
		t.Errorf("sent twice with one client_id: %d messages", n)
	}
	// another id, or none, is another message
	do(t, h, "POST", path, "", `{"text":"two","client_id":"c-2"}`)
	do(t, h, "POST", path, "", `{"text":"three"}`)
	do(t, h, "POST", path, "", `{"text":"three"}`)
	if n := users(); n != 4 {
		t.Errorf("want 4 messages, got %d", n)
	}
	// a send that failed is forgotten: its retry is posted
	if code, _ := do(t, h, "POST", path, "", `{"text":"  ","client_id":"c-3"}`); code == 200 {
		t.Fatal("an empty message was taken")
	}
	if code, out := do(t, h, "POST", path, "", `{"text":"fixed","client_id":"c-3"}`); code != 200 || out["duplicate"] != nil || users() != 5 {
		t.Errorf("the retry of a failed send: %d %v (%d messages)", code, out, users())
	}
	// the same id with another text: 409, nothing posted
	if code, out := do(t, h, "POST", path, "", `{"text":"other","client_id":"c-1"}`); code != 409 || users() != 5 {
		t.Errorf("another text with a used client_id: %d %v (%d messages)", code, out, users())
	}
	if code, _ := do(t, h, "POST", path, "", `{"text":"x","client_id":"`+strings.Repeat("x", 65)+`"}`); code != 400 {
		t.Errorf("a 65-character client_id: %d", code)
	}
}

func TestSentOnce(t *testing.T) {
	bg := context.Background()
	var s sentOnce
	var posts atomic.Int32
	slow := func() error { posts.Add(1); time.Sleep(50 * time.Millisecond); return nil }
	// the same id at once: one post, the other waits for it and is the duplicate
	var wg sync.WaitGroup
	var dups atomic.Int32
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if dup, err := s.do(bg, "t1", "a", "x", slow); err != nil {
				t.Error(err)
			} else if dup {
				dups.Add(1)
			}
		}()
	}
	wg.Wait()
	if posts.Load() != 1 || dups.Load() != 4 {
		t.Errorf("posts %d, duplicates %d", posts.Load(), dups.Load())
	}
	// the same id in another chat is its own
	if dup, _ := s.do(bg, "t2", "a", "x", slow); dup || posts.Load() != 2 {
		t.Error("another chat's id was taken for this one's")
	}
	// a failure under way: the one waiting posts it itself
	boom := errors.New("down")
	started := make(chan struct{})
	go s.do(bg, "t3", "b", "x", func() error { close(started); time.Sleep(50 * time.Millisecond); return boom })
	<-started
	if dup, err := s.do(bg, "t3", "b", "x", slow); dup || err != nil || posts.Load() != 3 {
		t.Errorf("after a failed send: dup %v err %v posts %d", dup, err, posts.Load())
	}
	// past the window it's a new message
	s.mu.Lock()
	s.sent["t1\x00a"].at = time.Now().Add(-sentOnceFor)
	s.mu.Unlock()
	if dup, _ := s.do(bg, "t1", "a", "x", slow); dup {
		t.Error("an id older than the window was a duplicate")
	}
	// the same id with another text is another message: refused, not a duplicate
	if _, err := s.do(bg, "t2", "a", "y", slow); !errors.Is(err, errClientIDReused) {
		t.Errorf("another text with the same id: %v", err)
	}
	// a post that panics doesn't leave those waiting stuck, and is forgotten
	panicked, posting := make(chan struct{}), make(chan struct{})
	go func() {
		defer func() { recover(); close(panicked) }()
		s.do(bg, "t4", "c", "x", func() error { close(posting); time.Sleep(50 * time.Millisecond); panic("boom") })
	}()
	<-posting // (the send is under way: the next one with its id waits for it)
	if dup, err := s.do(bg, "t4", "c", "x", slow); dup || err != nil {
		t.Errorf("after a panicking send: dup %v err %v", dup, err)
	}
	<-panicked
	// one waiting gives up with its request
	posting = make(chan struct{})
	go s.do(bg, "t5", "d", "x", func() error { close(posting); time.Sleep(time.Second); return nil })
	<-posting
	ctx, cancel := context.WithTimeout(bg, 20*time.Millisecond)
	defer cancel()
	if _, err := s.do(ctx, "t5", "d", "x", slow); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a waiter whose request ended: %v", err)
	}
	// a hard bound: past sentOnceKeep the oldest go, but not a send still under way
	release := make(chan struct{})
	posting = make(chan struct{})
	go s.do(bg, "t7", "busy", "x", func() error { close(posting); <-release; return nil })
	<-posting
	defer close(release)
	quick := func() error { return nil }
	for i := 0; i < sentOnceKeep+500; i++ {
		s.do(bg, "t6", fmt.Sprint(i), "x", quick)
	}
	s.mu.Lock()
	n, o := len(s.sent), len(s.order)
	_, first := s.sent["t6\x000"]
	_, last := s.sent["t6\x00"+fmt.Sprint(sentOnceKeep+499)]
	_, busy := s.sent["t7\x00busy"]
	s.mu.Unlock()
	if n > sentOnceKeep+1 || o > sentOnceKeep+1 || first || !last || !busy {
		t.Errorf("kept %d (%d in order), the oldest %v, the newest %v, the one under way %v", n, o, first, last, busy)
	}
}
