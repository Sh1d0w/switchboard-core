package core

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/osutil"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Big files on the server are streamed, never held whole in memory: an upload's chunks go to
// its part file (chunkupload.go), a file a runner sends out of its container goes through
// PUT /blob on its control socket, and either is hashed as it's read, then renamed into
// blobs/<sha>. A streamed file nothing refers to yet is held for its chat (store: blob_holds)
// until the tool call that names it (attach, video_deliver) writes its reference.

// heldBlobGrace is how long a file a runner streamed out waits for the call that names it.
// A delivery sends a video's file, review copy and poster one after the other, then names
// them all: the first must outlast the others' upload (gigabytes, perhaps through a
// machine's relay).
const heldBlobGrace = time.Hour

// heldBlobsCap: a chat holds at most this many times the largest file in streamed files no
// call has named yet (a delivery is a file and its review copy at most, with room to send
// one again); past it the oldest go, so an agent can't fill the disk with files it never names.
const heldBlobsCap = 3

// blobMime is a file's type: sniffed from its first bytes, with the extension where the
// sniffing can't tell (media, text formats, Office files). Never the client's word.
func blobMime(name string, head []byte) string {
	mime := http.DetectContentType(head)
	ext := strings.ToLower(path.Ext(name))
	switch ext {
	case ".svg":
		return "image/svg+xml"
	case ".mp4", ".m4v":
		return "video/mp4"
	case ".webm":
		return "video/webm"
	case ".md":
		return "text/markdown; charset=utf-8"
	case ".srt", ".vtt": // (served as text: a page can't load them as a track from here)
		return "text/plain; charset=utf-8"
	}
	if t, ok := mediaMimes[ext]; ok && (mime == "application/octet-stream" || strings.HasPrefix(mime, "audio/") || strings.HasPrefix(mime, "video/")) {
		return t // (sniffing names some of them, as another type of the same family, or not at all)
	}
	if t, ok := officeMimes[ext]; ok && (mime == "application/zip" || mime == "application/octet-stream") {
		return t // (a .docx sniffs as a zip: what it is tells the agent which tool opens it)
	}
	return mime
}

// mediaMimes: the audio and video types sniffing misses or names loosely.
var mediaMimes = map[string]string{
	".mov": "video/quicktime",
	".mkv": "video/x-matroska",
	".mp3": "audio/mpeg",
	".wav": "audio/wav",
	".m4a": "audio/mp4",
}

// spool is a file streamed into tmp/uploads, hashed as it was written.
type spool struct {
	path string
	sha  string
	size int64
	head []byte // its first 512 bytes, for its type
}

// headWriter keeps the first 512 bytes written through it.
type headWriter struct{ head []byte }

func (h *headWriter) Write(b []byte) (int, error) {
	if n := 512 - len(h.head); n > 0 {
		h.head = append(h.head, b[:min(n, len(b))]...)
	}
	return len(b), nil
}

// hashFile reads a file once for its sha-256 and first bytes.
func hashFile(f io.Reader) (sha string, size int64, head []byte, err error) {
	h, hw := sha256.New(), &headWriter{}
	size, err = io.CopyBuffer(io.MultiWriter(h, hw), f, make([]byte, 1<<20))
	return hex.EncodeToString(h.Sum(nil)), size, hw.head, err
}

// spoolTo writes exactly n bytes of r to a new file in dir (named prefix + random + .part),
// hashing them as they go, and syncs it. Fewer bytes than n is an error; nothing is left
// behind on one.
func spoolTo(dir, prefix string, r io.Reader, n int64) (*spool, error) {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	p := filepath.Join(dir, prefix+hex.EncodeToString(b)+".part")
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	var h hash.Hash = sha256.New()
	hw := &headWriter{}
	got, err := io.CopyBuffer(io.MultiWriter(f, h, hw), io.LimitReader(r, n), make([]byte, 1<<20))
	if err == nil && got < n {
		err = fmt.Errorf("the file ended after %d of %d bytes", got, n)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(p)
		return nil, err
	}
	return &spool{path: p, sha: hex.EncodeToString(h.Sum(nil)), size: got, head: hw.head}, nil
}

// keepSpool puts a synced file in place as blobs/<sha> (unless those bytes are stored
// already), writes its rows with write, and removes the file from the spool, together under
// blobMu: a delete of the same bytes elsewhere (removeBlobs) settles before or after, never
// between. The blob is a second name of the file until its rows are written (where the volume
// has no hard links, the file is moved, and moved back): if write fails, or the server stops
// there, the spooled file is still where it was, for the caller to try again or remove, and
// a blob put in place now that nothing else has goes again.
func (e *Engine) keepSpool(src, sha string, write func() error) error {
	e.blobMu.Lock()
	defer e.blobMu.Unlock()
	dst, placed, moved := e.BlobPath(sha), false, false
	si, err := os.Stat(src)
	if err != nil {
		return err
	}
	// (a file there of another size isn't what its name says, a write cut short: replaced)
	if di, err := os.Stat(dst); err != nil || di.Size() != si.Size() {
		if err == nil {
			os.Remove(dst)
		}
		if linkFile(src, dst) != nil {
			if err := os.Rename(src, dst); err != nil {
				return err
			}
			moved = true
		}
		osutil.SyncDir(filepath.Dir(dst))
		placed = true
	}
	if err := write(); err != nil {
		if _, berr := e.st.Blob(sha); placed && errors.Is(berr, store.ErrNotFound) {
			if moved {
				_ = os.Rename(dst, src)
			} else {
				os.Remove(dst)
			}
		}
		return err
	}
	if !moved {
		os.Remove(src)
	}
	return nil
}

// linkFile gives a file a second name (tests: a volume without hard links).
var linkFile = os.Link

// uploadsDir holds the part files of uploads under way.
func (e *Engine) uploadsDir() string { return filepath.Join(e.cfg.DataDir, "tmp", "uploads") }

// clearSpool empties the server's spool directory (what a crash left), except the chunked
// uploads, which a restart resumes (sweepParts checks their files against their rows).
func clearSpool(dir string) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, d := range ents {
		if d.Name() != "uploads" || !d.IsDir() {
			_ = os.RemoveAll(filepath.Join(dir, d.Name()))
		}
	}
}

// IdleBody is a request's body read with a deadline that moves with every read: a connection
// gone quiet (a phone that left the network mid-chunk) ends with an error after uploadIdle
// instead of holding its upload, or its spooled file, for as long as the kernel keeps the
// connection. done clears the deadline for the connection's next request.
func IdleBody(w http.ResponseWriter, body io.Reader) (r io.Reader, done func()) {
	rc := http.NewResponseController(w)
	return idleReader{rc, body}, func() { _ = rc.SetReadDeadline(time.Time{}) }
}

type idleReader struct {
	rc *http.ResponseController
	r  io.Reader
}

func (i idleReader) Read(p []byte) (int, error) {
	_ = i.rc.SetReadDeadline(time.Now().Add(uploadIdle)) // (not supported: a test's recorder)
	return i.r.Read(p)
}

// UploadError is a refusal with its HTTP status (and, for an offset the client must resume
// from, the server's offset).
type UploadError struct {
	Status int
	Msg    string
	Offset *int64
}

func (e *UploadError) Error() string { return e.Msg }

func uploadErr(status int, format string, args ...any) error {
	return &UploadError{Status: status, Msg: fmt.Sprintf(format, args...)}
}

// errStalled: a request's body sent nothing for uploadIdle and was cut off (IdleBody). A 5xx:
// the apps ask where the upload is and go on. One wording, wherever the stall is noticed (the
// client contract quotes it).
func errStalled() *UploadError {
	return &UploadError{Status: http.StatusServiceUnavailable, Msg: fmt.Sprintf("the upload stalled: no bytes for %d seconds", int(uploadIdle.Seconds()))}
}

// errNoDisk: a file wouldn't leave the server its floor of free space.
var errNoDisk = &UploadError{Status: http.StatusInsufficientStorage, Msg: "not enough disk space on the server"}

// diskAvailable is the bytes free on the data directory's volume for this user.
func (e *Engine) diskAvailable() (uint64, error) {
	if e.freeSpace != nil {
		return e.freeSpace(e.cfg.DataDir)
	}
	st, err := statfs(e.cfg.DataDir)
	return st.avail, err
}

// roomFor: the volume keeps its floor (diskFloor, as for chats) after need more bytes.
func (e *Engine) roomFor(need int64) error {
	avail, err := e.diskAvailable()
	if err != nil {
		log.Printf("uploads: reading the free space: %v", err)
		return nil // (unknown: the write itself fails if it must)
	}
	if need < 0 || uint64(need)+diskFloor > avail {
		return errNoDisk
	}
	return nil
}

// roomState: the bytes the files being streamed in now have yet to write (PUT /blob).
type roomState struct {
	mu       sync.Mutex
	inflight int64
}

// claimRoom checks that the volume keeps its floor after need more bytes on top of what is
// promised already (the unfinished chunked uploads' remaining bytes and workspace copies, the
// streams under way), and runs claim, which records the promise, before any other check
// looks: files begun at the same moment can't each count the same free space.
func (e *Engine) claimRoom(need int64, claim func() error) error {
	e.room.mu.Lock()
	defer e.room.mu.Unlock()
	promised, err := e.st.UnfinishedUploadBytes()
	if err != nil {
		return err
	}
	promised += e.room.inflight
	if need < 0 || promised < 0 || need+promised < 0 {
		return errNoDisk
	}
	if err := e.roomFor(need + promised); err != nil {
		return err
	}
	return claim()
}

// streamRoom claims room for a stream of n bytes and returns the reader that gives the room
// back as the bytes land (the volume's free space says them from then), and done, which gives
// back the rest.
func (e *Engine) streamRoom(r io.Reader, n int64) (io.Reader, func(), error) {
	if err := e.claimRoom(n, func() error { e.room.inflight += n; return nil }); err != nil {
		return nil, nil, err
	}
	left := n
	give := func(k int64) {
		k = min(k, left)
		left -= k
		e.room.mu.Lock()
		e.room.inflight -= k
		e.room.mu.Unlock()
	}
	return readerFunc(func(p []byte) (int, error) {
		k, err := r.Read(p)
		give(int64(k))
		return k, err
	}), func() { give(left) }, nil
}

type readerFunc func(p []byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// PutRunnerBlob stores a file a chat's runner streams out of its container (ctl PUT /blob):
// exactly n bytes of r, at most the upload limit, held for the chat until the call that
// names it. The blob's type is sniffed, its name cleaned.
func (e *Engine) PutRunnerBlob(threadID, name string, r io.Reader, n int64) (*store.Blob, error) {
	t, err := e.st.Thread(threadID)
	if err != nil {
		return nil, err
	}
	lim := e.UploadLimits()
	switch {
	case n < 0:
		return nil, uploadErr(http.StatusLengthRequired, "Content-Length is required")
	case n == 0:
		return nil, uploadErr(http.StatusBadRequest, "the file is empty")
	case n > lim.MaxFile:
		return nil, uploadErr(http.StatusRequestEntityTooLarge, "file too large (max %s)", sizeLimit(lim.MaxFile))
	}
	r, done, err := e.streamRoom(r, n)
	if err != nil {
		return nil, err
	}
	name = CleanAttachmentName(name)
	sp, err := spoolTo(e.uploadsDir(), "out-", r, n)
	done()
	if err != nil {
		return nil, err
	}
	b := &store.Blob{SHA: sp.sha, Mime: blobMime(name, sp.head), Size: sp.size, Name: name, ProjectID: t.ProjectID}
	var orphans []string // (what the chat held before and never named, past its cap: heldBlobsCap)
	if err := e.keepSpool(sp.path, sp.sha, func() (err error) {
		orphans, err = e.st.HoldBlob(b, t.ID, e.now().Add(heldBlobGrace).UnixMilli(), heldBlobsCap*lim.MaxFile)
		return err
	}); err != nil {
		os.Remove(sp.path)
		return nil, err
	}
	e.removeBlobs(orphans)
	if have, err := e.st.Blob(b.SHA); err == nil { // (the same bytes stored before: their row's)
		b.Mime, b.Name = have.Mime, name
	}
	return b, nil
}

// serveVideoBlob streams a blob to a chat's runner (ctl GET /blob/{sha}) when a version of one
// of its project's videos names it: the tool starts again from a delivered version whose
// project isn't in this chat's workspace.
func (e *Engine) serveVideoBlob(w http.ResponseWriter, r *http.Request, t *store.Thread, sha string) {
	if !e.st.VideoBlobInProject(t.ProjectID, sha) {
		http.Error(w, "no such video file", http.StatusNotFound)
		return
	}
	f, err := os.Open(e.BlobPath(sha))
	if err != nil {
		http.Error(w, "no such video file", http.StatusNotFound)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(w, r, "", time.Time{}, f)
}

// putBlobRoute is ctl PUT /blob?name=: the body is the file, Content-Length long.
func (e *Engine) putBlobRoute(w http.ResponseWriter, r *http.Request, threadID string) {
	body, done := IdleBody(w, r.Body)
	defer done()
	b, err := e.PutRunnerBlob(threadID, r.URL.Query().Get("name"), body, r.ContentLength)
	if err != nil {
		writeUploadErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"sha": b.SHA, "mime": b.Mime, "size": b.Size, "name": b.Name})
}

// writeUploadErr answers a refusal with its status as {"error": …} (and the offset to resume
// from, when there is one); anything else as a 500.
func writeUploadErr(w http.ResponseWriter, err error) {
	if status, body, ok := UploadRefusal(err); ok {
		writeJSON(w, status, body)
		return
	}
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
}

// UploadRefusal is the answer to an upload's refusal (an UploadError, or ErrNotFound: no such
// upload or chat): its status and body. ok false: another error.
func UploadRefusal(err error) (status int, body map[string]any, ok bool) {
	var ue *UploadError
	switch {
	case errors.As(err, &ue):
		body = map[string]any{"error": ue.Msg}
		if ue.Offset != nil {
			body["offset"] = *ue.Offset
		}
		return ue.Status, body, true
	case errors.Is(err, store.ErrNotFound):
		return http.StatusNotFound, map[string]any{"error": "no such upload or chat"}, true
	case errors.Is(err, store.ErrConflict): // (a conversation that can only be read)
		return http.StatusConflict, map[string]any{"error": err.Error()}, true
	case errors.Is(err, syscall.ENOSPC): // (the volume filled while the file was written)
		return errNoDisk.Status, map[string]any{"error": errNoDisk.Msg}, true
	case errors.Is(err, os.ErrDeadlineExceeded): // (IdleBody; a 5xx: the apps resume after one)
		return errStalled().Status, map[string]any{"error": errStalled().Msg}, true
	}
	return 0, nil, false
}

// sweepHeldBlobs drops the holds of streamed files no call named in time, and their files.
func (e *Engine) sweepHeldBlobs() {
	orphans, err := e.st.SweepHolds(e.now().UnixMilli())
	if err != nil {
		log.Printf("sweeping held files: %v", err)
	}
	e.removeBlobs(orphans)
}

// sizeLimit says a limit as the apps and agents read it: "4 GB", "20 MB".
func sizeLimit(n int64) string {
	if n >= 1<<30 && n%(1<<30) == 0 {
		return fmt.Sprintf("%d GB", n>>30)
	}
	if n >= 1<<30 {
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	}
	return fmt.Sprintf("%d MB", n>>20)
}
