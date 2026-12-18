package chatvm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// The registry cache's store: one per machine, by digest. objects/<aa>/<hex> is the content
// (aa its first two characters), <hex>.meta beside it what it is (objMeta). A fetch writes
// into parts/ and, once its content is checked against its digest and synced, writes the
// meta, then moves the content in: an object never lacks its meta (a meta without its object
// is swept). An object's time is when it was last used (touched at most hourly).
//
// Sweeps (at start, hourly, and when a fetch makes it pass its cap or the disk runs low):
// parts no fetch is writing, metas without their object and objects without their meta go;
// objects unused for cacheAge go; then the least recently used, until it is within 90% of
// its cap, or half its size when the disk has less than lowDisk free. A low disk halves it
// at most once an hour: until then the halved size is its cap (or a pull running while the
// disk is low would empty the store, each object it keeps halving it again).

const (
	cacheAge     = 30 * 24 * time.Hour // an object unused this long goes
	lowDisk      = 5 << 30             // free bytes on the cache's disk below which it shrinks to half
	sweepEvery   = time.Hour
	touchEvery   = time.Hour // an object's time is moved on at most this often
	staleAfter   = time.Hour // a leftover part (or meta being written) this old is no one's
	maxVerified  = 1 << 18   // objects remembered as checked since start
	cacheMaxFile = "cache-max"
)

// objMeta is what an object is: whether it was ever fetched without a login (Public), and
// the registries it was fetched from with a project's login (Hosts, as normNS names them:
// servable). Not its content type: that is what the content says itself (answer).
type objMeta struct {
	Public bool     `json:"public"`
	Hosts  []string `json:"hosts,omitempty"`
}

var hexRe = regexp.MustCompile(`^[a-f0-9]{64}$`)

func (mr *mirror) objects() string  { return filepath.Join(mr.dir, "objects") }
func (mr *mirror) partsDir() string { return filepath.Join(mr.dir, "parts") }

// objPath is where digest's object is (digest is digestRe's).
func (mr *mirror) objPath(digest string) string {
	h := strings.TrimPrefix(digest, "sha256:")
	return filepath.Join(mr.objects(), h[:2], h)
}

func readMeta(obj string) (objMeta, bool) {
	var md objMeta
	f, err := os.OpenFile(obj+".meta", os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return md, false
	}
	defer f.Close()
	if json.NewDecoder(io.LimitReader(f, 64<<10)).Decode(&md) != nil {
		return md, false
	}
	return md, true
}

// mergeMeta: an object fetched again keeps what it was, plus what it is now.
func mergeMeta(old, md objMeta) objMeta {
	md.Public = md.Public || old.Public
	for _, h := range old.Hosts {
		if !slices.Contains(md.Hosts, h) {
			md.Hosts = append(md.Hosts, h)
		}
	}
	return md
}

func (mr *mirror) newPart() (*os.File, error) {
	if err := os.MkdirAll(mr.partsDir(), 0o700); err != nil {
		return nil, err
	}
	return os.CreateTemp(mr.partsDir(), "part-*")
}

func removeQuiet(p string) { _ = os.Remove(p) }

// writeMeta writes obj's meta beside where obj is (or will be): synced, then moved in, so a
// power cut never leaves an object with half a meta.
func writeMeta(obj string, md objMeta) error {
	b, err := json.Marshal(md)
	if err != nil {
		return err
	}
	tmp := obj + ".meta.new"
	removeQuiet(tmp) // (a new file, never through what was there)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, obj+".meta")
	}
	if err != nil {
		removeQuiet(tmp)
	}
	return err
}

var errEmptied = errors.New("the cache was emptied meanwhile")

// commit puts a checked, synced part in the store as digest's object (n bytes), with its
// meta, unless the cache was emptied since the fetch began (gen). fl, when set, is the
// fetch whose readers follow the part: they find the object at its new place.
func (mr *mirror) commit(part, digest string, md objMeta, n, gen int64, fl *flight) error {
	dst := mr.objPath(digest)
	if err := mr.commitLocked(part, dst, digest, md, n, gen, fl); err != nil {
		return err
	}
	if d, err := os.Open(filepath.Dir(dst)); err == nil { // (the move itself survives a power cut)
		_ = mr.syncFile(d)
		d.Close()
	}
	return nil
}

func (mr *mirror) commitLocked(part, dst, digest string, md objMeta, n, gen int64, fl *flight) error {
	mr.mu.Lock()
	defer mr.mu.Unlock()
	if mr.gen != gen {
		return errEmptied
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	if old, ok := readMeta(dst); ok {
		md = mergeMeta(old, md)
	}
	if err := writeMeta(dst, md); err != nil {
		return err
	}
	var prev int64
	if st, err := os.Lstat(dst); err == nil {
		prev = st.Size()
	}
	if fl != nil {
		fl.mu.Lock()
	}
	err := os.Rename(part, dst)
	if err == nil && fl != nil {
		fl.path = dst
	}
	if fl != nil {
		fl.mu.Unlock()
	}
	if err != nil {
		return err
	}
	if mr.size >= 0 {
		mr.size += n - prev
	}
	if mr.fresh != nil {
		mr.fresh[dst] = true
	}
	mr.markVerified(digest)
	return nil
}

func (mr *mirror) markVerified(digest string) { // (mr.mu held)
	if len(mr.verified) >= maxVerified {
		clear(mr.verified) // (checked again at their next serve)
	}
	mr.verified[digest] = true
}

// kept: an object came in. A store past its cap, or a disk running low, is swept now (on
// the caller's goroutine: a fetch's own, or one of bgo's).
func (mr *mirror) kept() {
	free := mr.free()
	low := free >= 0 && free < lowDisk
	mr.mu.Lock()
	over := mr.size < 0 || mr.size > mr.max
	if low && mr.lowCap > 0 && mr.now().Sub(mr.lowAt) < sweepEvery { // (halved already: its halved size is the cap)
		low, over = false, over || mr.size > mr.lowCap
	}
	mr.mu.Unlock()
	if over || low {
		mr.sweep()
	}
}

// serveKept serves rq's object from the store when it's there and the chat may have it.
// Its first serve since this start checks it against its digest (a power cut may have left
// it damaged); a damaged one goes, and the request is a miss. there: it is kept, but can't
// be served as rq asks (as a manifest, which it doesn't say it is): fetching it again
// wouldn't change that, so the request is the chat's own.
func (mr *mirror) serveKept(w http.ResponseWriter, r *http.Request, rq *mreq) (served, there bool) {
	p := mr.objPath(rq.ref)
	md, ok := readMeta(p)
	if !ok || !servable(md, rq) {
		return false, false
	}
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return false, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return false, false
	}
	switch mr.checked(r.Context(), rq.ref, f) {
	case checkDamaged:
		mr.drop(rq.ref, st)
		return false, false
	case checkUnknown:
		return false, false
	}
	if !mr.answer(w, r, rq, f, st.Size()) {
		return false, true
	}
	if now := mr.now(); now.Sub(st.ModTime()) > touchEvery { // (the least recently used go first)
		_ = os.Chtimes(p, now, now)
	}
	return true, false
}

// answer serves the object open in f (size bytes) as rq's. A blob goes as bytes. A manifest
// goes as what it says itself it is (manifestType), never as what the registry it came from
// called it. false: not served (asked for as a manifest, and it doesn't say it is one).
func (mr *mirror) answer(w http.ResponseWriter, r *http.Request, rq *mreq, f *os.File, size int64) bool {
	var content io.ReadSeeker = f
	ct := "application/octet-stream"
	if rq.kind == "manifests" {
		if size > maxManifest {
			return false
		}
		b, err := io.ReadAll(io.LimitReader(f, maxManifest+1))
		if err != nil {
			return false
		}
		if ct = manifestType(b); ct == "" {
			return false
		}
		content = bytes.NewReader(b)
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Docker-Content-Digest", rq.ref)
	w.Header().Set("Etag", `"`+rq.ref+`"`)
	http.ServeContent(w, r, "", time.Time{}, content) // (no Last-Modified: the file's time is its last use)
	return true
}

const (
	checkGood    = iota // it is what its digest says
	checkDamaged        // it isn't: it goes
	checkUnknown        // not known here (its client left, or another request found it damaged): a miss
)

// checked: the object open in f is what its digest says. It is read once per start, by one
// request: those that ask for it meanwhile wait for that one's word.
func (mr *mirror) checked(ctx context.Context, digest string, f *os.File) int {
	mr.mu.Lock()
	if mr.verified[digest] {
		mr.mu.Unlock()
		return checkGood
	}
	if wait := mr.verifying[digest]; wait != nil {
		mr.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return checkUnknown
		}
		mr.mu.Lock()
		ok := mr.verified[digest]
		mr.mu.Unlock()
		if ok {
			return checkGood
		}
		return checkUnknown
	}
	wait := make(chan struct{})
	mr.verifying[digest] = wait
	mr.mu.Unlock()
	h := sha256.New()
	_, err := io.Copy(h, f)
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	good := err == nil && "sha256:"+hex.EncodeToString(h.Sum(nil)) == digest
	mr.mu.Lock()
	if good {
		mr.markVerified(digest)
	}
	delete(mr.verifying, digest)
	mr.mu.Unlock()
	close(wait)
	if !good {
		log.Printf("docker for agents: registry cache: %s was damaged: fetched again", digest)
		return checkDamaged
	}
	return checkGood
}

// drop removes digest's object and its meta, when the object is still the file was (one
// found damaged: a fetch may have put a good one in its place since).
func (mr *mirror) drop(digest string, was os.FileInfo) {
	p := mr.objPath(digest)
	mr.mu.Lock()
	defer mr.mu.Unlock()
	if st, err := os.Lstat(p); err != nil || !os.SameFile(st, was) {
		return
	}
	mr.removeLocked(p)
	delete(mr.verified, digest)
	if mr.fresh != nil {
		mr.fresh[p] = true
	}
}

func (mr *mirror) removeLocked(p string) int64 {
	st, err := os.Lstat(p)
	if err != nil {
		removeQuiet(p + ".meta")
		return 0
	}
	if err := os.Remove(p); err != nil {
		return 0
	}
	removeQuiet(p + ".meta")
	if mr.size >= 0 && st.Mode().IsRegular() {
		mr.size -= st.Size()
	}
	if st.Mode().IsRegular() {
		return st.Size()
	}
	return 0
}

// ---------- size and sweeps ----------

type cacheFile struct {
	path string
	size int64
	at   time.Time
}

// Size is what the cache holds, in bytes (its objects).
func (mr *mirror) Size() int64 {
	mr.mu.Lock()
	s := mr.size
	mr.mu.Unlock()
	if s >= 0 {
		return s
	}
	var total int64
	_ = filepath.WalkDir(mr.objects(), func(p string, e fs.DirEntry, err error) error {
		if err == nil && e.Type().IsRegular() && hexRe.MatchString(e.Name()) {
			if fi, err := e.Info(); err == nil {
				total += fi.Size()
			}
		}
		return nil
	})
	mr.mu.Lock()
	if mr.size < 0 {
		mr.size = total
	}
	s = mr.size
	mr.mu.Unlock()
	return s
}

// start readies the store at the manager's start, before it serves: what an earlier run
// left (parts, an emptying it didn't finish) goes, and the old layout's objects move in.
func (mr *mirror) start() {
	mr.sweepMu.Lock() // (the machine's setting may have a sweep run already: SetCacheMax)
	defer mr.sweepMu.Unlock()
	_ = os.RemoveAll(mr.partsDir())
	if ents, err := os.ReadDir(mr.dir); err == nil {
		for _, e := range ents {
			if strings.HasPrefix(e.Name(), "objects.gone-") {
				_ = os.RemoveAll(filepath.Join(mr.dir, e.Name()))
			}
		}
	}
	mr.migrate()
}

// migrate moves the old layout's objects (public/<registry>/<hex>: all fetched without a
// login; the .type beside each isn't taken) into the store. Like every object after a start,
// each is checked at its first serve. Stopped halfway, it goes on at the next start: an
// object is moved after its meta is written, and a meta left without its object is swept.
func (mr *mirror) migrate() {
	old := filepath.Join(mr.dir, "public")
	if _, err := os.Lstat(old); err != nil {
		return
	}
	moved := 0
	_ = filepath.WalkDir(old, func(p string, e fs.DirEntry, err error) error {
		if err != nil || !e.Type().IsRegular() || !hexRe.MatchString(e.Name()) {
			return nil
		}
		dst := mr.objPath("sha256:" + e.Name())
		if _, err := os.Lstat(dst); err == nil {
			return nil // (one registry's copy is enough)
		}
		if os.MkdirAll(filepath.Dir(dst), 0o700) != nil || writeMeta(dst, objMeta{Public: true}) != nil {
			return nil
		}
		if os.Rename(p, dst) != nil {
			removeQuiet(dst + ".meta")
			return nil
		}
		moved++
		return nil
	})
	_ = os.RemoveAll(old)
	mr.mu.Lock()
	mr.size = -1
	mr.mu.Unlock()
	if moved > 0 {
		log.Printf("docker for agents: registry cache: %d objects moved to the shared store", moved)
	}
}

// loop sweeps the store now and hourly until ctx ends (start has run, and cleared the
// parts: the cache serves now, and a part may be a fetch's just begun).
func (mr *mirror) loop(ctx context.Context) {
	defer mr.stop() // (its fetches end with the manager)
	mr.sweep()
	t := time.NewTicker(sweepEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			mr.sweep()
		}
	}
}

// sweep tidies the store (the rules: the top of this file). One runs at a time; one asked
// for meanwhile runs once more after it (what it walked may have changed).
func (mr *mirror) sweep() {
	mr.mu.Lock()
	if mr.sweeping {
		mr.again = true
		mr.mu.Unlock()
		return
	}
	mr.sweeping = true
	mr.mu.Unlock()
	for {
		mr.sweepOnce()
		mr.mu.Lock()
		if !mr.again {
			mr.sweeping = false
			mr.mu.Unlock()
			return
		}
		mr.again = false
		mr.mu.Unlock()
	}
}

func (mr *mirror) sweepOnce() {
	mr.sweepMu.Lock()
	defer mr.sweepMu.Unlock()
	now := mr.now()
	mr.mu.Lock()
	writing := map[string]bool{}
	for _, fl := range mr.flights {
		fl.mu.Lock()
		writing[fl.path] = true
		fl.mu.Unlock()
	}
	limit, gen := mr.max, mr.gen
	mr.fresh = map[string]bool{}
	mr.mu.Unlock()
	stale := func(p string) bool {
		st, err := os.Lstat(p)
		return err == nil && now.Sub(st.ModTime()) > staleAfter
	}
	if ents, err := os.ReadDir(mr.partsDir()); err == nil {
		for _, e := range ents {
			if p := filepath.Join(mr.partsDir(), e.Name()); !writing[p] && stale(p) {
				_ = os.RemoveAll(p)
			}
		}
	}
	var objs []cacheFile
	var total int64
	_ = filepath.WalkDir(mr.objects(), func(p string, e fs.DirEntry, err error) error {
		if err != nil || p == mr.objects() {
			return nil
		}
		name := e.Name()
		if e.IsDir() {
			if len(name) != 2 || !hexRe.MatchString(name+strings.Repeat("0", 62)) {
				_ = os.RemoveAll(p) // (nothing of the store's)
				return fs.SkipDir
			}
			return nil
		}
		obj, isMeta := strings.CutSuffix(name, ".meta")
		switch {
		case isMeta && hexRe.MatchString(obj):
			mr.mu.Lock() // (a commit writes the meta, then moves the object in: under the lock)
			if _, err := os.Lstat(filepath.Join(filepath.Dir(p), obj)); errors.Is(err, os.ErrNotExist) {
				removeQuiet(p)
			}
			mr.mu.Unlock()
		case hexRe.MatchString(name) && e.Type().IsRegular() && filepath.Base(filepath.Dir(p)) == name[:2]:
			fi, err := e.Info()
			if err != nil {
				return nil
			}
			mr.mu.Lock()
			_, metaErr := os.Lstat(p + ".meta")
			if errors.Is(metaErr, os.ErrNotExist) { // (what it is isn't known: not served)
				removeQuiet(p)
				mr.mu.Unlock()
				return nil
			}
			mr.mu.Unlock()
			objs = append(objs, cacheFile{p, fi.Size(), fi.ModTime()})
			total += fi.Size()
		default: // (a meta being written, or nothing of the store's)
			if stale(p) {
				removeQuiet(p)
			}
		}
		return nil
	})
	sort.Slice(objs, func(i, j int) bool { return objs[i].at.Before(objs[j].at) })
	target := int64(-1) // (the size to shrink to: -1, none)
	if total > limit {
		target = limit * 9 / 10
	}
	if free := mr.free(); free >= 0 && free < lowDisk {
		mr.mu.Lock()
		if mr.lowCap <= 0 || now.Sub(mr.lowAt) >= sweepEvery { // (halved at most hourly)
			mr.lowCap, mr.lowAt = max(total/2, 1), now
		}
		half := mr.lowCap
		mr.mu.Unlock()
		if total > half && (target < 0 || half < target) {
			target = half
		}
	} else {
		mr.mu.Lock()
		mr.lowCap = 0 // (the disk has room again)
		mr.mu.Unlock()
	}
	var removed int64
	for i, o := range objs {
		if now.Sub(o.at) <= cacheAge && (target < 0 || total-removed <= target) {
			continue
		}
		mr.mu.Lock()
		if st, err := os.Lstat(o.path); err == nil && st.ModTime().Equal(o.at) { // (not used since the walk)
			if n := mr.removeLocked(o.path); n > 0 {
				removed += n
				objs[i].size = 0
			}
			delete(mr.verified, "sha256:"+filepath.Base(o.path))
		}
		mr.mu.Unlock()
	}
	mr.mu.Lock()
	if mr.gen == gen { // (emptied meanwhile: what it walked is gone, and the size is Empty's)
		size := total - removed
		if len(mr.fresh) > 0 { // (what came or went during the walk: as it is now, not as the walk saw it, or didn't)
			seen := map[string]int64{}
			for _, o := range objs {
				seen[o.path] = o.size
			}
			for p := range mr.fresh {
				size -= seen[p]
				if st, err := os.Lstat(p); err == nil && st.Mode().IsRegular() {
					size += st.Size()
				}
			}
		}
		mr.size = size
	}
	mr.fresh = nil
	mr.mu.Unlock()
}

// RemoveCache empties the registry cache (images the VMs already have stay on their disks).
// A fetch in flight still serves its readers, and isn't kept.
func (m *Manager) RemoveCache() error {
	mr := m.mirror
	mr.mu.Lock()
	mr.gen++
	mr.tokens, mr.ltokens, mr.verified = map[string]tokenEntry{}, map[string]tokenEntry{}, map[string]bool{}
	gone := filepath.Join(mr.dir, "objects.gone-"+strconv.FormatInt(time.Now().UnixNano(), 36))
	err := os.Rename(mr.objects(), gone)
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if err == nil {
		mr.size = 0
	}
	mr.mu.Unlock()
	if err != nil {
		return err
	}
	_ = os.RemoveAll(filepath.Join(mr.dir, "public")) // (the old layout's, not moved yet)
	return os.RemoveAll(gone)
}

// ---------- its cap: the machine's setting ----------

// readCacheMax is the cap the machine's owner set (kept in dir: a machine agent knows it
// before the control plane says it again), or the default.
func readCacheMax(dir string) int64 {
	if b, err := os.ReadFile(filepath.Join(dir, cacheMaxFile)); err == nil {
		if n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); err == nil && n > 0 {
			return n
		}
	}
	return defaultCacheMax
}

// CacheMax is how much the registry cache keeps, in bytes.
func (m *Manager) CacheMax() int64 {
	m.mirror.mu.Lock()
	defer m.mirror.mu.Unlock()
	return m.mirror.max
}

// SetCacheMax sets how much the registry cache keeps (0: the default, 20 GiB) and sweeps it
// down to that.
func (m *Manager) SetCacheMax(n int64) error {
	if n < 0 {
		return fmt.Errorf("the image cache's size can't be negative")
	}
	p := filepath.Join(m.cfg.Dir, cacheMaxFile)
	var err error
	if n == 0 {
		if err = os.Remove(p); errors.Is(err, os.ErrNotExist) {
			err = nil
		}
		n = defaultCacheMax
	} else {
		err = writeAtomic(p, []byte(strconv.FormatInt(n, 10)+"\n"), 0o600)
	}
	if err != nil {
		return err
	}
	m.mirror.mu.Lock()
	changed := m.mirror.max != n
	m.mirror.max = n
	m.mirror.mu.Unlock()
	if changed {
		m.mirror.bgo(m.mirror.sweep)
	}
	return nil
}

// freeBytes is the free space of the disk dir is on (-1: unknown).
func freeBytes(dir string) int64 {
	var st syscall.Statfs_t
	for d := dir; ; d = filepath.Dir(d) { // (the cache's folder may not be there yet)
		if err := syscall.Statfs(d, &st); err == nil {
			return int64(st.Bavail) * int64(st.Bsize)
		}
		if d == filepath.Dir(d) {
			return -1
		}
	}
}
