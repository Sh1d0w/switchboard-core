package chatvm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A flight is one fetch of an object into the cache, shared by every chat that asks the same
// registry for it meanwhile and may read what it brings (single-flight, by registry and
// digest: a registry answers only for those who ask it). An anonymous flight's object is
// public, and any chat joins it; one fetched with logins (the registry doesn't give it
// without one) is private, and only chats of projects with a login for that registry join it
// (servable, before they read a byte). It runs on its own (the chat that started it may go: the fetch goes
// on, through the way out of a chat that still waits for it, under that chat's own policy),
// holds one of the machine's maxFlights places, and picks up from where it stopped when the
// registry's answer breaks off (Range). Its readers read its part file as it grows; the last
// byte waits for the whole to be checked against the digest, so no client gets a complete
// answer that isn't what it asked for.
//
// Only a GET by digest whose answer says its length, within a quarter of the cap, the room
// left for parts (half the cap) and the disk's free space, flies; anything else is each
// chat's own (pass).

const (
	flightStall  = 2 * time.Minute // no bytes this long: the answer is given up, and asked again from where it stopped
	flightTries  = 5               // answers in a row that bring nothing, the first one included, before it's given up
	flightMaxAge = 24 * time.Hour  // a fetch this old is given up, however it comes on (a registry that gives a byte now and then)
	readChunk    = 64 << 10
	minFreeAfter = 1 << 30 // free bytes the fetches in flight leave on the cache's disk
)

type flight struct {
	key, digest string
	thread      string  // the chat that began it: its place among the machine's fetches is that chat's
	gen         int64   // RemoveCache's, when it began
	meta        objMeta // what it brings is: public (fetched without a login), or that registry's private content
	headed      bool    // a public one the registry said it gives without a login (public): it may be fetched with a reader's login
	ctx         context.Context
	cancel      context.CancelFunc
	started     chan struct{} // closed once status is known

	mu      sync.Mutex
	status  int    // 200: read it; 0: not kept, each reader asks the registry itself; else the registry's error
	length  int64  // its length
	path    string // the part file; the object once kept
	n       int64  // bytes written
	done    bool
	ok      bool          // (done) all of it is there, and what its digest says
	wake    chan struct{} // closed at each change, then made again
	queued  bool          // it waits for its place still
	readers []*mreq       // the requests that wait for it or read it
	src     *mreq         // the request its answers are asked as (source)
	joined  int           // requests it served (or serves)
}

func (fl *flight) start(status int) {
	fl.mu.Lock()
	defer fl.mu.Unlock()
	select {
	case <-fl.started:
	default:
		fl.status = status
		close(fl.started)
	}
}

func (fl *flight) wakeLocked() {
	close(fl.wake)
	fl.wake = make(chan struct{})
}

func (fl *flight) wrote(n int64) {
	fl.mu.Lock()
	fl.n += n
	fl.wakeLocked()
	fl.mu.Unlock()
}

func (fl *flight) finish(ok bool) {
	fl.start(http.StatusBadGateway)
	fl.mu.Lock()
	fl.done, fl.ok = true, ok
	fl.wakeLocked()
	fl.mu.Unlock()
}

// join: rq waits for the flight, or reads it.
func (fl *flight) join(rq *mreq) {
	fl.mu.Lock()
	fl.readers = append(fl.readers, rq)
	fl.joined++
	fl.mu.Unlock()
}

// leave: rq is served, or its client went. A fetch that still waits for its place, and that
// no one waits for any more, is given up (a chat can't queue fetches and go).
func (fl *flight) leave(rq *mreq) {
	fl.mu.Lock()
	if i := slices.Index(fl.readers, rq); i >= 0 {
		fl.readers = slices.Delete(fl.readers, i, i+1)
	}
	idle := len(fl.readers) == 0 && fl.queued
	fl.mu.Unlock()
	if idle {
		fl.cancel()
	}
}

// source is the request the fetch's next answer is asked as: the one it asked last, while
// that one still waits; one of its readers' once that one left; and after an answer that
// failed, a reader's of another chat when there is one (each asks through its own chat's way
// out, under its own policy: a fetch outlives the chat that began it). With no reader left,
// the last one's again.
func (fl *flight) source(failed bool) *mreq {
	fl.mu.Lock()
	defer fl.mu.Unlock()
	i := slices.Index(fl.readers, fl.src)
	switch {
	case len(fl.readers) == 0:
	case i < 0:
		fl.src = fl.readers[0]
	case failed:
		for k := 1; k < len(fl.readers); k++ {
			if r := fl.readers[(i+k)%len(fl.readers)]; r.d != fl.src.d {
				fl.src = r
				break
			}
		}
	}
	return fl.src
}

// alone: no reader could be asked through instead of src (none of another chat).
func (fl *flight) alone(src *mreq) bool {
	fl.mu.Lock()
	defer fl.mu.Unlock()
	for _, r := range fl.readers {
		if r.d != src.d {
			return false
		}
	}
	return true
}

// reserve takes n bytes of room for parts (n < 0 gives them back): all of them within half
// the cap (the registries and the guests decide how much comes, and how many at once), and
// leaving minFreeAfter on the cache's disk.
func (mr *mirror) reserve(n int64) bool {
	free := int64(-1)
	if n > 0 {
		free = mr.free()
	}
	mr.mu.Lock()
	defer mr.mu.Unlock()
	if n > 0 && (mr.parts+n > mr.max/2 || (free >= 0 && free-mr.parts-n < minFreeAfter)) { // (what the parts have written already counts twice: on the safe side)
		return false
	}
	mr.parts += n
	return true
}

// takeSlot waits for one of the machine's maxFlights places for a fetch that thread's chat
// began; a chat's own fetches hold at most maxChatFlights of them, so one chat's slow
// registry never keeps every other chat waiting. false: ctx ended first.
func (mr *mirror) takeSlot(ctx context.Context, thread string) bool {
	for {
		mr.mu.Lock()
		if mr.flying < maxFlights && mr.flyingBy[thread] < maxChatFlights {
			mr.flying++
			mr.flyingBy[thread]++
			mr.mu.Unlock()
			return true
		}
		free := mr.slotFree
		mr.mu.Unlock()
		select {
		case <-free:
		case <-ctx.Done():
			return false
		}
	}
}

func (mr *mirror) giveSlot(thread string) {
	mr.mu.Lock()
	mr.flying--
	if mr.flyingBy[thread]--; mr.flyingBy[thread] <= 0 {
		delete(mr.flyingBy, thread)
	}
	close(mr.slotFree)
	mr.slotFree = make(chan struct{})
	mr.mu.Unlock()
}

// fly serves a GET by digest through its flight, starting one when there's none (a Range
// only joins one). false: not served (the request is the chat's own: pass).
func (mr *mirror) fly(w http.ResponseWriter, r *http.Request, rq *mreq) bool {
	rg, ranged := parseRange(r.Header.Get("Range"))
	if r.Header.Get("Range") != "" && !ranged {
		return false // (several ranges: the registry's to answer)
	}
	fl := mr.flightFor(r.Context(), rq, ranged, clientHeaders(r, "Accept"))
	if fl == nil {
		return false
	}
	defer fl.leave(rq)
	select {
	case <-fl.started:
	case <-r.Context().Done():
		return true
	}
	fl.mu.Lock()
	status := fl.status
	fl.mu.Unlock()
	switch status {
	case http.StatusOK:
		if rq.kind == "manifests" {
			return mr.whole(w, r, rq, fl)
		}
		return mr.read(w, r, fl, rg, ranged)
	case 0:
		return false
	default:
		if rq.login != nil && fl.meta.Public && !fl.headed {
			// another chat's fetch without a login, which the registry refused (or hid): this
			// chat's project has a login for it, so the request is asked with that (pass);
			// its next one finds no such fetch, and begins its own
			return false
		}
		if denied(status) {
			mr.hint(rq, rq.login != nil)
		}
		http.Error(w, "registry: "+strconv.Itoa(status)+" "+http.StatusText(status), http.StatusNotFound)
		return true
	}
}

// flightFor joins rq to a flight of its object that it may read (servable), or begins one
// (never for a Range: nil). Without a login, a public one, fetched anonymously. With one,
// the registry is asked once, by an anonymous HEAD, whether it gives the object without a
// login: then a public one too (whoever asks may join it), else a private one (that
// registry's private content). A private one is fetched with the login of the reader it's
// asked through, and so is a public one the registry was asked about (headed: a registry
// counts the pull against the login's account's limits, not the machine's address's; where
// the login is refused, without it). A public one nobody asked the registry about (begun by
// a chat without a login) is only ever fetched without a login, whoever joins it: what a
// login brings is never kept as public unasked.
func (mr *mirror) flightFor(ctx context.Context, rq *mreq, ranged bool, hdr http.Header) *flight {
	pubKey, privKey := rq.ns+"@"+rq.ref, rq.ns+"@"+rq.ref+"+login"
	md, classified := objMeta{Public: true}, rq.login == nil
	for {
		mr.mu.Lock()
		for _, key := range []string{pubKey, privKey} {
			if fl := mr.flights[key]; fl != nil && servable(fl.meta, rq) {
				fl.join(rq)
				mr.mu.Unlock()
				return fl
			}
		}
		if ranged || mr.ctx.Err() != nil || ctx.Err() != nil {
			mr.mu.Unlock()
			return nil
		}
		key := pubKey
		if !md.Public {
			key = privKey
		}
		if classified && mr.flights[key] == nil {
			fctx, cancel := context.WithTimeout(mr.ctx, flightMaxAge)
			fl := &flight{key: key, digest: rq.ref, thread: rq.thread, gen: mr.gen, meta: md, headed: md.Public && rq.login != nil, ctx: fctx, cancel: cancel,
				started: make(chan struct{}), wake: make(chan struct{}), queued: true, src: rq}
			mr.flights[key] = fl
			fl.join(rq) // (before its fetch runs: it never finds itself without a reader it had)
			mr.mu.Unlock()
			mr.bgo(func() { mr.run(fl, hdr) })
			return fl
		}
		mr.mu.Unlock()
		if !mr.public(ctx, rq, hdr) {
			md = objMeta{Hosts: []string{rq.ns}}
		}
		classified = true // (then joined, or begun: another flight of it may have begun meanwhile)
	}
}

// public: the registry gives rq's object without a login (an anonymous HEAD answers 200), so
// what a fetch of it brings is public. Anything else (a refusal, an error,
// a 429 or a 5xx) leaves it to the login: private.
func (mr *mirror) public(ctx context.Context, rq *mreq, hdr http.Header) bool {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	c := mr.client(rq.d)
	defer c.CloseIdleConnections()
	resp, err := mr.upstream(ctx, c, http.MethodHead, rq.anonymous(), hdr)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// run is a flight's fetch.
func (mr *mirror) run(fl *flight, hdr http.Header) {
	defer fl.cancel()
	var ok bool
	err := errors.New("given up")
	if mr.takeSlot(fl.ctx, fl.thread) {
		fl.mu.Lock()
		fl.queued = false
		fl.mu.Unlock()
		ok, err = mr.fetchInto(fl, hdr)
		mr.giveSlot(fl.thread)
	} else {
		fl.start(0) // (no one waits for it, or the cache stops: a request that still comes is its chat's own)
	}
	mr.mu.Lock()
	if mr.flights[fl.key] == fl {
		delete(mr.flights, fl.key)
	}
	mr.mu.Unlock()
	fl.finish(ok)
	if err == nil {
		mr.kept()
	}
}

// diskError is an error of this machine's disk (a part that can't be written): asking the
// registry again doesn't help.
type diskError struct{ error }

var errNotKept = errors.New("not kept")

// fetchInto fetches a flight's object into a part file and the store. ok: all of it came,
// and it is what its digest says (its readers may finish); err: it isn't kept.
func (mr *mirror) fetchInto(fl *flight, hdr http.Header) (ok bool, err error) {
	var (
		part   *os.File
		src    *mreq
		c      *http.Client
		failed bool
		whole  bool
		anon   bool // (a public object the login was refused for: asked without it)
	)
	defer func() {
		if c != nil {
			c.CloseIdleConnections()
		}
	}()
	err = errors.New("no answer")
	h := sha256.New()
	for try := 0; try < flightTries && !whole; try++ {
		if try > 0 && part != nil && !sleepCtx(fl.ctx, mr.retryWait(try)) { // (a link that comes and goes: the first one again at once, then waits)
			break
		}
		if fl.ctx.Err() != nil {
			break
		}
		if next := fl.source(failed); next != src {
			if c != nil {
				c.CloseIdleConnections()
			}
			src, c = next, mr.client(next.d)
		}
		failed = true // (until this answer brings all of it)
		had := fl.n
		asked, gerr := mr.askAs(fl, src, anon)
		var resp *http.Response
		var done func()
		if gerr == nil {
			resp, done, gerr = mr.get(fl.ctx, c, asked, hdr, fl.n)
		}
		if gerr != nil {
			err = gerr
			if part == nil && fl.alone(src) { // (no answer at all, and no other chat to ask through; with one, it is asked at once)
				break
			}
			continue
		}
		var skip int64
		switch {
		case part == nil && resp.StatusCode == http.StatusOK:
			n := resp.ContentLength
			if n <= 0 || n > mr.maxOne() || !mr.reserve(n) {
				done()
				fl.start(0)
				return false, errNotKept
			}
			defer mr.reserve(-n)
			var perr error
			if part, perr = mr.newPart(); perr != nil {
				done()
				fl.start(0)
				return false, perr
			}
			defer removeQuiet(part.Name()) // (once kept, it isn't there any more)
			defer part.Close()
			fl.mu.Lock()
			fl.length, fl.path = n, part.Name()
			fl.mu.Unlock()
			fl.start(http.StatusOK)
		case part == nil && fl.meta.Public && asked.login != nil && denied(resp.StatusCode):
			// a public object the login can't read (its account has no access to that
			// repository): asked again without it, as the anonymous HEAD was answered
			done()
			anon, try = true, try-1
			continue
		case part == nil: // (an error, a 429 or a 5xx among them: never kept, and the registry's word: not asked again)
			done()
			fl.start(resp.StatusCode)
			return false, fmt.Errorf("registry: %s", resp.Status)
		case resp.StatusCode == http.StatusPartialContent && resumes(resp.Header.Get("Content-Range"), fl.n, fl.length):
		case resp.StatusCode == http.StatusOK && resp.ContentLength == fl.length: // (the registry gave all of it again: what's there is skipped)
			skip = fl.n
		default:
			done()
			err = fmt.Errorf("registry, asked again: %s", resp.Status)
			continue
		}
		werr := mr.write(fl, part, h, resp.Body, skip)
		done()
		var de diskError
		switch {
		case errors.As(werr, &de):
			return false, werr
		case werr == nil && fl.n == fl.length:
			whole = true
		case werr == nil:
			err = io.ErrUnexpectedEOF
		default:
			err = werr
		}
		if !whole && fl.n > had { // (it came on: the next answer is a first try again)
			try = 0
		}
	}
	if part == nil { // (no answer began it)
		if fl.ctx.Err() != nil {
			fl.start(0)
		}
		fl.start(http.StatusBadGateway)
		return false, err
	}
	if !whole {
		return false, err
	}
	if "sha256:"+hex.EncodeToString(h.Sum(nil)) != fl.digest {
		return false, errors.New("not what its digest says")
	}
	if err := mr.syncFile(part); err != nil {
		return true, err
	}
	if err := part.Close(); err != nil {
		return true, err
	}
	return true, mr.commit(part.Name(), fl.digest, fl.meta, fl.length, fl.gen, fl)
}

var errLoginGone = errors.New("registry: the project's login for it is gone")

// askAs is the request a flight's next answer is asked as, through its reader src: with the
// login src's project holds for the registry now (never one it held when it joined: a login
// changed or removed meanwhile isn't used again), where the flight may be asked with one. A
// public flight nobody asked the registry about, or one the login was refused for (anon), is
// asked without. A private one whose reader's project has lost its login can't be asked
// through that reader.
func (mr *mirror) askAs(fl *flight, src *mreq, anon bool) (*mreq, error) {
	if fl.meta.Public && (!fl.headed || anon || src.login == nil) {
		return src.anonymous(), nil
	}
	lg := mr.loginFor(src.project, src.ns)
	switch {
	case lg == src.login:
		return src, nil
	case lg == nil && fl.meta.Public:
		return src.anonymous(), nil
	case lg == nil:
		return nil, errLoginGone
	}
	a := *src
	a.login = lg
	return &a, nil
}

// resumes: a 206's Content-Range goes on from byte off of an object of length bytes.
func resumes(contentRange string, off, length int64) bool {
	rest, ok := strings.CutPrefix(contentRange, "bytes "+strconv.FormatInt(off, 10)+"-")
	if !ok {
		return false
	}
	_, total, ok := strings.Cut(rest, "/")
	return ok && (total == "*" || total == strconv.FormatInt(length, 10))
}

// sleepCtx waits d (false: ctx ended first).
func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// retryWait is the wait before a fetch's try-th answer in a row that brought nothing.
func (mr *mirror) retryWait(try int) time.Duration {
	waits := []time.Duration{0, 0, time.Second, 3 * time.Second, 10 * time.Second}
	return min(waits[min(try, len(waits)-1)], mr.maxWait)
}

func (mr *mirror) maxOne() int64 {
	mr.mu.Lock()
	defer mr.mu.Unlock()
	return mr.max / 4
}

// get asks the registry for rq's object from byte off on, within the fetch's own life (ctx):
// flightStall without a byte ends it. done ends the answer.
func (mr *mirror) get(ctx context.Context, c *http.Client, rq *mreq, hdr http.Header, off int64) (*http.Response, func(), error) {
	ctx, cancel := context.WithCancel(ctx)
	t := time.AfterFunc(flightStall, cancel)
	h := hdr.Clone()
	if off > 0 {
		h.Set("Range", "bytes="+strconv.FormatInt(off, 10)+"-")
	}
	resp, err := mr.upstream(ctx, c, http.MethodGet, rq, h)
	if err != nil {
		t.Stop()
		cancel()
		return nil, nil, err
	}
	resp.Body = stallReader{resp.Body, t}
	return resp, func() { t.Stop(); resp.Body.Close(); cancel() }, nil
}

// stallReader moves its timer on at each read.
type stallReader struct {
	io.ReadCloser
	t *time.Timer
}

func (s stallReader) Read(b []byte) (int, error) {
	n, err := s.ReadCloser.Read(b)
	if n > 0 {
		s.t.Reset(flightStall)
	}
	return n, err
}

// write appends an answer's body to the part (after skipping what's there already).
func (mr *mirror) write(fl *flight, part *os.File, h hash.Hash, body io.Reader, skip int64) error {
	if skip > 0 {
		if _, err := io.CopyN(io.Discard, body, skip); err != nil {
			return err
		}
	}
	buf := make([]byte, readChunk)
	for {
		k, err := body.Read(buf)
		if k > 0 {
			if fl.n+int64(k) > fl.length {
				return errors.New("longer than it said")
			}
			if _, werr := part.Write(buf[:k]); werr != nil {
				return diskError{werr}
			}
			h.Write(buf[:k])
			fl.wrote(int64(k))
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// whole serves a flight's object to a client that asked for a manifest, once all of it is
// there and checked (a manifest is small), as what it says itself it is (answer). false: not
// served.
func (mr *mirror) whole(w http.ResponseWriter, r *http.Request, rq *mreq, fl *flight) bool {
	for {
		fl.mu.Lock()
		done, ok, wake, length, path := fl.done, fl.ok, fl.wake, fl.length, fl.path
		fl.mu.Unlock()
		if length > maxManifest {
			return false
		}
		if done && !ok {
			http.Error(w, "registry: its answer broke off", http.StatusNotFound)
			return true
		}
		if done {
			f, err := os.Open(path)
			if err != nil {
				return false
			}
			defer f.Close()
			return mr.answer(w, r, rq, f, length)
		}
		select {
		case <-wake:
		case <-r.Context().Done():
			return true
		}
	}
}

// read serves a flight's object to one client as it arrives: all of it, or one range.
func (mr *mirror) read(w http.ResponseWriter, r *http.Request, fl *flight, rg byteRange, ranged bool) bool {
	fl.mu.Lock()
	f, err := os.Open(fl.path)
	length := fl.length
	fl.mu.Unlock()
	if err != nil {
		return false
	}
	defer f.Close()
	from, to := int64(0), length-1
	if ranged {
		var ok bool
		if from, to, ok = rg.within(length); !ok {
			w.Header().Set("Content-Range", "bytes */"+strconv.FormatInt(length, 10))
			http.Error(w, "range not satisfiable", http.StatusRequestedRangeNotSatisfiable)
			return true
		}
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Docker-Content-Digest", fl.digest)
	w.Header().Set("Etag", `"`+fl.digest+`"`)
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Length", strconv.FormatInt(to-from+1, 10))
	if ranged {
		w.Header().Set("Content-Range", "bytes "+strconv.FormatInt(from, 10)+"-"+strconv.FormatInt(to, 10)+"/"+strconv.FormatInt(length, 10))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	buf := make([]byte, readChunk)
	flusher, _ := w.(http.Flusher)
	for off := from; off <= to; {
		fl.mu.Lock()
		avail, done, ok, wake := fl.n, fl.done, fl.ok, fl.wake
		fl.mu.Unlock()
		if done && !ok {
			panic(http.ErrAbortHandler) // (broken off, or not what it says: the client sees it broken and asks again)
		}
		if !ok {
			avail = min(avail, length-1) // (the last byte: once it's checked)
		}
		if avail <= off {
			select {
			case <-wake:
				continue
			case <-r.Context().Done():
				return true
			}
		}
		k, err := f.ReadAt(buf[:min(int64(len(buf)), avail-off, to-off+1)], off)
		if k > 0 {
			if _, werr := w.Write(buf[:k]); werr != nil {
				return true
			}
			off += int64(k)
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err != nil && !errors.Is(err, io.EOF) {
			panic(http.ErrAbortHandler)
		}
	}
	return true
}

// byteRange is a request's one range of bytes: "bytes=a-b", "bytes=a-" (end -1) or
// "bytes=-n" (start -1, end n: the last n).
type byteRange struct{ start, end int64 }

// parseRange reads a Range header of one range (ok false: none, or one this doesn't serve).
func parseRange(h string) (byteRange, bool) {
	spec, ok := strings.CutPrefix(h, "bytes=")
	if !ok || strings.Contains(spec, ",") {
		return byteRange{}, false
	}
	a, b, ok := strings.Cut(strings.TrimSpace(spec), "-")
	if !ok {
		return byteRange{}, false
	}
	num := func(s string) (int64, bool) {
		n, err := strconv.ParseInt(s, 10, 64)
		return n, err == nil && n >= 0
	}
	switch {
	case a == "" && b != "":
		n, ok := num(b)
		return byteRange{-1, n}, ok && n > 0
	case a != "" && b == "":
		n, ok := num(a)
		return byteRange{n, -1}, ok
	case a != "":
		x, ok1 := num(a)
		y, ok2 := num(b)
		return byteRange{x, y}, ok1 && ok2 && x <= y
	}
	return byteRange{}, false
}

// within is the range's first and last byte in an object of length bytes (ok false: none).
func (b byteRange) within(length int64) (int64, int64, bool) {
	switch {
	case b.start < 0:
		return max(0, length-b.end), length - 1, length > 0
	case b.start >= length:
		return 0, 0, false
	case b.end < 0 || b.end >= length:
		return b.start, length - 1, true
	}
	return b.start, b.end, true
}
