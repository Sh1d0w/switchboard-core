// Package logring keeps the server's own recent log in memory, for GET /api/v1/log: a ring of
// lines, at most a fixed number of bytes, each cleaned (masked and scrubbed: core sets how)
// before it's kept. The log records text agents wrote (container output, chat titles), so what
// is kept never holds a credential the cleaner knows of.
//
// The logger writes to it while holding its own lock, so a write only queues the message:
// cleaning reads the credentials (the database), and doing that under the logger's lock would
// stall every goroutine that logs, or deadlock one that logs while it holds what the cleaner
// needs. A goroutine of the ring's own cleans the queue as it fills; a reader cleans what's left
// first, so it sees every line logged before it asked. Nothing is ever kept, or read, uncleaned:
// a ring made with NewHeld only queues until it's told how to clean.
package logring

import (
	"bytes"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// DefaultBytes is the server log's size: about the last few thousand lines.
const DefaultBytes = 2 << 20

const (
	// lineMax: the longest line kept, in bytes (a longer one is clipped, after cleaning)
	lineMax = 8 << 10
	// lineCost: what a line costs beside its text (its seq, ts and string header), so many
	// short lines can't take more memory than the ring's size says
	lineCost = 48
)

// Line is one line of the log. Seq goes up by one for each line kept; TS is when its message was
// logged (Unix ms).
type Line struct {
	Seq  uint64 `json:"seq"`
	TS   int64  `json:"ts"`
	Text string `json:"text"`
}

type message struct {
	ts  int64
	msg string
}

// Ring is the log's last lines. Write it from a log.Logger (an io.Writer); read it with Lines.
type Ring struct {
	max   int
	clean atomic.Pointer[func(string) string]
	held  atomic.Bool // no cleaner yet (NewHeld): messages wait in the queue

	in      sync.Mutex // the messages written and not cleaned yet
	queue   []message
	queued  int // their bytes
	dropped int // messages dropped from a full queue since the last clean
	wake    chan struct{}
	done    chan struct{}
	stop    sync.Once

	cleaning sync.Mutex // one clean at a time, so lines keep the order they were logged in

	mu    sync.Mutex // the lines kept
	lines []Line     // oldest first
	size  int        // their cost in bytes
	seq   uint64     // the last line's
}

// New starts a ring of at most max bytes. Until SetClean, lines are kept as they are.
func New(max int) *Ring {
	r := newRing(max)
	go r.run()
	return r
}

// newRing is a ring that cleans only when it's read (New starts the goroutine that cleans as
// messages come).
func newRing(max int) *Ring {
	r := &Ring{max: max, wake: make(chan struct{}, 1), done: make(chan struct{})}
	keep := func(s string) string { return s }
	r.clean.Store(&keep)
	return r
}

// NewHeld starts a ring that keeps no line until SetClean says how lines are cleaned: what is
// logged before then waits (up to a quarter of the ring's size) and is cleaned then. For the
// server's log, which starts before the engine that knows the credentials does.
func NewHeld(max int) *Ring {
	r := newRing(max)
	r.held.Store(true)
	go r.run()
	return r
}

// SetClean sets what every message goes through before it's kept (masking, scrubbing); it
// gets the whole message, so a secret over several lines is seen whole.
func (r *Ring) SetClean(clean func(string) string) {
	r.clean.Store(&clean)
	if r.held.CompareAndSwap(true, false) {
		select {
		case r.wake <- struct{}{}:
		default:
		}
	}
}

// Close stops the ring's goroutine. Lines are still kept, cleaned when they're read.
func (r *Ring) Close() { r.stop.Do(func() { close(r.done) }) }

// Write queues one message from the logger. It never blocks on cleaning: when messages come
// faster than they're cleaned (a quarter of the ring's size waits), the oldest queued ones are
// dropped and a line says how many.
// A message longer than that is cut at a line's end (never inside a line: a cut there could
// leave part of a secret the cleaner then doesn't know), and dropped when it has none.
func (r *Ring) Write(p []byte) (int, error) {
	n, limit := len(p), r.max/4
	rest := ""
	if len(p) > limit {
		p = p[:bytes.LastIndexByte(p[:limit], '\n')+1]
		rest = fmt.Sprintf("(the rest of this log message was dropped: it was %d bytes)\n", n)
	}
	m := message{time.Now().UnixMilli(), string(p) + rest}
	r.in.Lock()
	if len(p) == 0 && rest != "" { // (one line too long to queue)
		r.dropped++
	} else {
		r.queue = append(r.queue, m)
		r.queued += len(m.msg)
	}
	for r.queued > limit && len(r.queue) > 1 {
		r.queued -= len(r.queue[0].msg)
		r.queue[0] = message{} // (its text is let go now)
		r.queue = r.queue[1:]
		r.dropped++
	}
	r.in.Unlock()
	select {
	case r.wake <- struct{}{}:
	default:
	}
	return n, nil
}

func (r *Ring) run() {
	for {
		select {
		case <-r.wake:
			r.drain()
		case <-r.done:
			return
		}
	}
}

// drain cleans the queued messages and keeps their lines.
func (r *Ring) drain() {
	r.cleaning.Lock()
	defer r.cleaning.Unlock()
	if r.held.Load() {
		return
	}
	r.in.Lock()
	queue, dropped := r.queue, r.dropped
	r.queue, r.queued, r.dropped = nil, 0, 0
	r.in.Unlock()
	if len(queue) == 0 && dropped == 0 {
		return
	}
	clean := *r.clean.Load()
	var add []Line
	if dropped > 0 {
		add = append(add, Line{TS: time.Now().UnixMilli(), Text: fmt.Sprintf("(%d log messages dropped: they came faster than they could be masked)", dropped)})
	}
	for _, m := range queue {
		text := cleaned(clean, stripStamp(m.msg))
		for _, l := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
			add = append(add, Line{TS: m.ts, Text: clip(l)})
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, l := range add {
		r.seq++
		l.Seq = r.seq
		r.lines = append(r.lines, l)
		r.size += lineCost + len(l.Text)
	}
	drop := 0
	for r.size > r.max && drop < len(r.lines) {
		r.size -= lineCost + len(r.lines[drop].Text)
		r.lines[drop] = Line{} // (its text is let go now, not when the array is next grown)
		drop++
	}
	r.lines = r.lines[drop:]
}

// cleaned is the message as clean leaves it; one clean fails on (a panic) is withheld, since it
// can't be kept as it is, and the server's log must never bring the server down.
func cleaned(clean func(string) string, msg string) (out string) {
	defer func() {
		if recover() != nil {
			out = "(a log message withheld: it couldn't be masked)"
		}
	}()
	return clean(msg)
}

// stampLen is the standard logger's date and time prefix ("2026/12/15 07:26:45 "): a line's
// TS says when, so it isn't kept twice.
const stampLen = len("2006/01/02 15:04:05 ")

func stripStamp(s string) string {
	if len(s) < stampLen {
		return s
	}
	for i, want := range "dddd/dd/dd dd:dd:dd " {
		c := s[i]
		if want == 'd' && (c < '0' || c > '9') || want != 'd' && c != byte(want) {
			return s
		}
	}
	return s[stampLen:]
}

// clip cuts a line longer than lineMax at a character's start.
func clip(s string) string {
	if len(s) <= lineMax {
		return s
	}
	cut := lineMax
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// Query picks lines: the newest N (DefaultLines when 0, at most MaxLines) whose text holds Grep
// (any case; "" every line), older than the line Before (0: from the newest).
type Query struct {
	N      int
	Grep   string
	Before uint64
}

// DefaultLines and MaxLines: how many lines a Query returns when it doesn't say, and at most.
const (
	DefaultLines = 300
	MaxLines     = 2000
)

// Lines answers a query, oldest first; more says older lines match too (ask again with Before
// set to the first line's Seq).
func (r *Ring) Lines(q Query) (lines []Line, more bool) {
	r.drain()
	n := q.N
	if n <= 0 {
		n = DefaultLines
	}
	n = min(n, MaxLines)
	grep := strings.ToLower(q.Grep)
	r.mu.Lock()
	defer r.mu.Unlock()
	end := len(r.lines) // (seqs go up: the lines before Before end where Before's would be)
	if q.Before > 0 {
		end = sort.Search(len(r.lines), func(i int) bool { return r.lines[i].Seq >= q.Before })
	}
	for i := end - 1; i >= 0; i-- {
		l := r.lines[i]
		if grep != "" && !strings.Contains(strings.ToLower(l.Text), grep) {
			continue
		}
		if len(lines) == n {
			more = true
			break
		}
		lines = append(lines, l)
	}
	for i, j := 0, len(lines)-1; i < j; i, j = i+1, j-1 {
		lines[i], lines[j] = lines[j], lines[i]
	}
	return lines, more
}
