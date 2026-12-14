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
	"strconv"
	"strings"
	"sync"
	"time"
)

// A flight is one fetch of an object into the cache, shared by every chat that asks for it
// meanwhile (single-flight, by digest): it runs on its own (the chat that started it may go:
// the fetch goes on), holds one of the machine's maxFlights slots, and picks up from where
// it stopped when the registry's answer breaks off (Range). Its readers read its part file
// as it grows; the last byte waits for the whole to be checked against the digest, so no
// client gets a complete answer that isn't what it asked for.
//
// Only a GET by digest whose answer says its length, within a quarter of the cap and the
// room left for parts (half the cap), flies; anything else is each chat's own (pass).

const (
	flightStall = 2 * time.Minute // no bytes this long: the answer is given up, and asked again from where it stopped
	flightTries = 5               // answers in a row that bring nothing, the first one included, before it's given up
	readChunk   = 64 << 10
)

type flight struct {
	digest  string
	started chan struct{} // closed once status is known

	mu     sync.Mutex
	status int    // 200: read it; 0: not kept, each reader asks the registry itself; else the registry's error
	length int64  // its length
	ct     string // its content type
	path   string // the part file; the object once kept
	n      int64  // bytes written
	done   bool
	ok     bool          // (done) all of it is there, and what its digest says
	wake   chan struct{} // closed at each change, then made again
	joins  int           // requests it served (or serves)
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

// reserve takes n bytes of room for parts (n < 0 gives them back): all of them within half
// the cap (the registries and the guests decide how much comes, and how many at once).
func (mr *mirror) reserve(n int64) bool {
	mr.mu.Lock()
	defer mr.mu.Unlock()
	if n > 0 && mr.parts+n > mr.max/2 {
		return false
	}
	mr.parts += n
	return true
}

// fly serves a GET by digest through its flight, starting one when there's none (a Range
// only joins one). false: not served (the request is the chat's own: pass).
func (mr *mirror) fly(w http.ResponseWriter, r *http.Request, rq *mreq) bool {
	rg, ranged := parseRange(r.Header.Get("Range"))
	if r.Header.Get("Range") != "" && !ranged {
		return false // (several ranges: the registry's to answer)
	}
	mr.mu.Lock()
	fl := mr.flights[rq.ref]
	if fl == nil {
		if ranged {
			mr.mu.Unlock()
			return false
		}
		fl = &flight{digest: rq.ref, started: make(chan struct{}), wake: make(chan struct{})}
		mr.flights[rq.ref] = fl
		gen := mr.gen
		mr.mu.Unlock()
		own, hdr := *rq, clientHeaders(r, "Accept")
		mr.bgo(func() { mr.run(fl, &own, hdr, gen) })
	} else {
		mr.mu.Unlock()
	}
	if !servable(objMeta{Public: true}, rq) { // (what a flight fetches is public: fetched without a login)
		return false
	}
	fl.mu.Lock()
	fl.joins++
	fl.mu.Unlock()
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
		return mr.read(w, r, fl, rg, ranged)
	case 0:
		return false
	default:
		http.Error(w, "registry: "+strconv.Itoa(status)+" "+http.StatusText(status), http.StatusNotFound)
		return true
	}
}

// run is a flight's fetch.
func (mr *mirror) run(fl *flight, rq *mreq, hdr http.Header, gen int64) {
	mr.slots <- struct{}{}
	c := mr.client(rq.d)
	ok, err := mr.fetchInto(fl, rq, c, hdr, gen)
	c.CloseIdleConnections()
	<-mr.slots
	mr.mu.Lock()
	if mr.flights[fl.digest] == fl {
		delete(mr.flights, fl.digest)
	}
	mr.mu.Unlock()
	fl.finish(ok)
	if err == nil {
		mr.kept()
	}
}

// fetchInto fetches a flight's object into a part file and the store. ok: all of it came,
// and it is what its digest says (its readers may finish); err: it isn't kept.
func (mr *mirror) fetchInto(fl *flight, rq *mreq, c *http.Client, hdr http.Header, gen int64) (ok bool, err error) {
	var part *os.File
	h := sha256.New()
	for try := 0; try < flightTries; try++ {
		if try > 0 { // (a link that comes and goes: the first one again at once, then waits)
			time.Sleep(mr.retryWait(try))
		}
		had := fl.n
		resp, done, gerr := mr.get(c, rq, hdr, fl.n)
		if gerr != nil {
			if part == nil {
				fl.start(http.StatusBadGateway)
				return false, gerr
			}
			err = gerr
			continue
		}
		var skip int64
		switch {
		case part == nil && resp.StatusCode == http.StatusOK:
			n := resp.ContentLength
			if n < 0 || n > mr.maxOne() || !mr.reserve(n) {
				done()
				fl.start(0)
				return false, errors.New("not kept")
			}
			defer mr.reserve(-n)
			if part, err = mr.newPart(); err != nil {
				done()
				fl.start(0)
				return false, err
			}
			defer removeQuiet(part.Name()) // (once kept, it isn't there any more)
			defer part.Close()
			ct := resp.Header.Get("Content-Type")
			if len(ct) > 200 || ct == "application/octet-stream" {
				ct = ""
			}
			fl.mu.Lock()
			fl.length, fl.ct, fl.path = n, ct, part.Name()
			fl.mu.Unlock()
			fl.start(http.StatusOK)
		case part == nil: // (an error, a 429 or a 5xx among them: never kept)
			done()
			fl.start(resp.StatusCode)
			return false, fmt.Errorf("registry: %s", resp.Status)
		case resp.StatusCode == http.StatusPartialContent && strings.HasPrefix(resp.Header.Get("Content-Range"), "bytes "+strconv.FormatInt(fl.n, 10)+"-"):
		case resp.StatusCode == http.StatusOK && resp.ContentLength == fl.length: // (the registry gave all of it again: what's there is skipped)
			skip = fl.n
		default:
			done()
			return false, fmt.Errorf("registry, asked again: %s", resp.Status)
		}
		err = mr.write(fl, part, h, resp.Body, skip)
		done()
		if err == nil && fl.n == fl.length {
			break
		}
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		if fl.n > had { // (it came on: the next answer is a first try again)
			try = 0
		}
	}
	if err != nil {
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
	return true, mr.commit(part.Name(), fl.digest, objMeta{Type: fl.ct, Public: true}, fl.length, gen, fl)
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

// get asks the registry for rq's object from byte off on, on its own: flightStall without a
// byte ends it. done ends the answer.
func (mr *mirror) get(c *http.Client, rq *mreq, hdr http.Header, off int64) (*http.Response, func(), error) {
	ctx, cancel := context.WithCancel(context.Background())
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
				return werr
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

// read serves a flight's object to one client as it arrives: all of it, or one range.
func (mr *mirror) read(w http.ResponseWriter, r *http.Request, fl *flight, rg byteRange, ranged bool) bool {
	fl.mu.Lock()
	f, err := os.Open(fl.path)
	length, ct := fl.length, fl.ct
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
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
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
