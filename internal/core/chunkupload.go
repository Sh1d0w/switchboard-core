package core

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Large files the user sends (footage, recordings) arrive in chunks, each its own request, so
// a dropped connection or a restarted server costs one chunk, not the file: the app creates the
// upload, PATCHes 8 MB at a time at the offset the server has, and completes it, which stores
// the blob and its upload to the chat exactly as the single request does (UploadAttachment).
// The part file lives in <data>/tmp/uploads/<id>.part (kept across restarts), its progress in
// the store (pending_uploads); one untouched for a day goes. Files up to 20 MB may still come
// in one request. switchboard-core: docs/site/reference/client-contract.md.

const (
	defaultMaxFile    = 4 << 30  // uploads.max_file: one file
	defaultMaxMessage = 8 << 30  // uploads.max_message: one message's files together
	minUploadLimit    = 20 << 20 // (no lower than the single request takes)
	maxUploadLimit    = 1 << 50  // (no setting's sums overflow)
	UploadChunk       = 8 << 20  // what the apps send a request
	MaxChunkRequest   = 32 << 20 // the most one PATCH may carry
	maxOpenUploads    = 10       // unfinished uploads in one chat
	pendingUploadAge  = 24 * time.Hour
	strayOutPart      = time.Hour // a runner's stream nothing wrote to for this long was cut off

	settingMaxFile    = "uploads.max_file"
	settingMaxMessage = "uploads.max_message"
)

// uploadIdle: a request's body that sends nothing for this long is cut off (IdleBody).
var uploadIdle = 2 * time.Minute

// UploadLimits are what the server takes, as GET /uploads/limits says them.
type UploadLimits struct {
	MaxFile    int64 `json:"max_file"`
	MaxMessage int64 `json:"max_message"`
	MaxFiles   int   `json:"max_files"`
	Chunk      int64 `json:"chunk"`
}

// UploadLimits reads the server's settings (their defaults when unset or unreadable).
func (e *Engine) UploadLimits() UploadLimits {
	read := func(key string, def int64) int64 {
		if n, err := strconv.ParseInt(e.st.Setting(key), 10, 64); err == nil && n >= minUploadLimit {
			return n
		}
		return def
	}
	return UploadLimits{MaxFile: read(settingMaxFile, defaultMaxFile), MaxMessage: read(settingMaxMessage, defaultMaxMessage),
		MaxFiles: MaxAttachments, Chunk: UploadChunk}
}

// SetUploadLimits changes the per-file and per-message limits (0 leaves one as it is). Each is
// at least 20 MB, and a message takes at least one file of the largest size.
func (e *Engine) SetUploadLimits(maxFile, maxMessage int64) (UploadLimits, error) {
	cur := e.UploadLimits()
	if maxFile == 0 {
		maxFile = cur.MaxFile
	}
	if maxMessage == 0 {
		maxMessage = cur.MaxMessage
	}
	if maxFile > maxUploadLimit || maxMessage > maxUploadLimit {
		return cur, fmt.Errorf("a limit is at most %s", sizeLimit(maxUploadLimit))
	}
	if maxFile < minUploadLimit || maxMessage < minUploadLimit {
		return cur, fmt.Errorf("a limit is at least %s", sizeLimit(minUploadLimit))
	}
	if maxMessage < maxFile {
		return cur, fmt.Errorf("max_message (%s) is less than max_file (%s): a message must take one file of the largest size", sizeLimit(maxMessage), sizeLimit(maxFile))
	}
	if err := e.st.SetSetting(settingMaxFile, strconv.FormatInt(maxFile, 10)); err != nil {
		return cur, err
	}
	if err := e.st.SetSetting(settingMaxMessage, strconv.FormatInt(maxMessage, 10)); err != nil {
		return cur, err
	}
	return e.UploadLimits(), nil
}

// uploadState: the uploads a request is writing or completing now (one at a time each).
type uploadState struct {
	mu   sync.Mutex
	busy map[string]bool
}

// take marks an upload busy; false: another request has it.
func (u *uploadState) take(id string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.busy[id] {
		return false
	}
	if u.busy == nil {
		u.busy = map[string]bool{}
	}
	u.busy[id] = true
	return true
}

func (u *uploadState) put(id string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	delete(u.busy, id)
}

func (e *Engine) partPath(id string) string { return filepath.Join(e.uploadsDir(), id+".part") }

func offsetErr(status int, msg string, offset int64) error {
	return &UploadError{Status: status, Msg: msg, Offset: &offset}
}

// StartUpload begins a chunked upload of a file of size bytes to a chat.
func (e *Engine) StartUpload(threadID, name string, size int64) (*store.PendingUpload, error) {
	if _, err := e.st.Thread(threadID); err != nil {
		return nil, err
	}
	return e.startUpload(threadID, name, size)
}

// startUpload begins a chunked upload to holder (storeUpload's).
func (e *Engine) startUpload(holder, name string, size int64) (*store.PendingUpload, error) {
	if strings.TrimSpace(name) == "" {
		return nil, uploadErr(http.StatusBadRequest, "name is required")
	}
	if size < 1 {
		return nil, uploadErr(http.StatusBadRequest, "size must be at least 1 byte")
	}
	if lim := e.UploadLimits(); size > lim.MaxFile {
		return nil, uploadErr(http.StatusRequestEntityTooLarge, "file too large (max %s)", sizeLimit(lim.MaxFile))
	}
	// the blob, the copy in the chat's workspace, and the floor the volume keeps: checked and
	// recorded as one step, so uploads begun together can't each count the same free space
	u := &store.PendingUpload{ID: store.NewUploadID(), ThreadID: holder, Name: CleanAttachmentName(name), Size: size}
	if err := e.claimRoom(2*size, func() error { return e.st.CreatePendingUpload(u, maxOpenUploads) }); errors.Is(err, store.ErrTooManyUploads) {
		return nil, uploadErr(http.StatusTooManyRequests, "too many uploads in progress")
	} else if err != nil {
		return nil, err
	}
	// (the row first: a sweep that lists the directory before the rows never takes this file)
	f, err := os.OpenFile(e.partPath(u.ID), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		_ = e.st.DropPendingUpload(u.ID)
		return nil, err
	}
	f.Close()
	return u, nil
}

// pendingUpload reads an upload and what its part file holds: the offset to resume from is the
// least of what the store recorded and what is on disk. One whose part file is gone is
// forgotten (ErrNotFound), by the request that has the upload (held: the caller took it): a
// part file leaves for its blob before the row says so (CompleteUpload), and a reader that
// forgot the upload then would undo it. A reader without it answers what the store recorded.
func (e *Engine) pendingUpload(id string, held bool) (*store.PendingUpload, error) {
	if !store.ValidUploadID(id) {
		return nil, store.ErrNotFound
	}
	u, err := e.st.PendingUploadByID(id)
	if err != nil || u.SHA != "" {
		return u, err
	}
	fi, err := os.Stat(e.partPath(id))
	if errors.Is(err, os.ErrNotExist) {
		if !held {
			if !e.uploads.take(id) {
				return u, nil
			}
			defer e.uploads.put(id)
			return e.pendingUpload(id, true) // (as it stands now that no request has it)
		}
		_ = e.st.DropPendingUpload(id)
		return nil, store.ErrNotFound
	} else if err != nil {
		return nil, err
	}
	u.Offset = min(u.Offset, fi.Size())
	return u, nil
}

// UploadStatus is where an upload stands, to resume it.
func (e *Engine) UploadStatus(id string) (*store.PendingUpload, error) {
	return e.pendingUpload(id, false)
}

// WriteUpload writes a chunk (body, n bytes, -1 unknown) at offset and returns the new offset.
// A request cut off midway records what it wrote: the app asks for the offset and goes on.
func (e *Engine) WriteUpload(id string, offset int64, body io.Reader, n int64) (int64, error) {
	if !e.uploads.take(id) {
		u, err := e.pendingUpload(id, false)
		if err != nil {
			return 0, err
		}
		return 0, offsetErr(http.StatusConflict, "another request is writing this upload", u.Offset)
	}
	defer e.uploads.put(id)
	u, err := e.pendingUpload(id, true)
	if err != nil {
		return 0, err
	}
	if u.SHA != "" || offset != u.Offset {
		return 0, offsetErr(http.StatusConflict, "offset mismatch", u.Offset)
	}
	left := u.Size - offset
	if n > left {
		return 0, uploadErr(http.StatusRequestEntityTooLarge, "the chunk would pass the file's size (%d bytes)", u.Size)
	}
	// (the floor again: the volume may have filled since the upload began)
	if err := e.roomFor(min(left, MaxChunkRequest)); err != nil {
		return 0, err
	}
	f, err := os.OpenFile(e.partPath(id), os.O_WRONLY, 0)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	wrote, err := io.CopyBuffer(io.NewOffsetWriter(f, offset), io.LimitReader(body, left), make([]byte, 1<<20))
	over := false
	if err == nil && wrote == left { // (all the file has room for: anything more is too much)
		var one [1]byte
		k, _ := io.ReadFull(body, one[:])
		over = k > 0
	}
	if serr := f.Sync(); serr != nil && err == nil {
		err = serr
	}
	if wrote > 0 {
		there, serr := e.st.SetUploadOffset(id, offset+wrote)
		if serr == nil && !there { // cancelled (or swept) while this chunk was written
			return 0, store.ErrNotFound
		}
		if serr != nil && err == nil {
			err = serr
		}
	}
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &tooBig):
		return offset + wrote, uploadErr(http.StatusRequestEntityTooLarge, "a chunk is at most %d MB", MaxChunkRequest>>20)
	case errors.Is(err, os.ErrDeadlineExceeded): // (IdleBody; a 5xx: the app asks for the offset and goes on)
		return offset + wrote, errStalled()
	case err != nil:
		return offset + wrote, err
	case over:
		return offset + wrote, uploadErr(http.StatusRequestEntityTooLarge, "the chunk passes the file's size (%d bytes)", u.Size)
	}
	return offset + wrote, nil
}

// CompleteUpload stores a fully written upload as a blob uploaded to its chat (hashed and
// typed here, as the single request's file is) and answers the ref to send with a message.
// Completing it again answers the same.
func (e *Engine) CompleteUpload(id string) (*store.Attachment, error) {
	if !e.uploads.take(id) {
		return nil, uploadErr(http.StatusConflict, "another request is writing this upload")
	}
	defer e.uploads.put(id)
	u, err := e.pendingUpload(id, true)
	if err != nil {
		return nil, err
	}
	if u.SHA != "" {
		return e.uploadedRef(u.ThreadID, u.SHA, u.Name)
	}
	if u.Offset != u.Size {
		return nil, offsetErr(http.StatusConflict, "upload incomplete", u.Offset)
	}
	project, err := e.st.UploadProject(u.ThreadID)
	if err != nil {
		return nil, err
	}
	part := e.partPath(id)
	f, err := os.Open(part)
	if err != nil {
		return nil, err
	}
	sha, size, head, err := hashFile(io.LimitReader(f, u.Size))
	f.Close()
	if err == nil && size != u.Size {
		err = fmt.Errorf("the upload's file holds %d of %d bytes", size, u.Size)
	}
	if err != nil {
		return nil, err
	}
	if err := os.Truncate(part, u.Size); err != nil { // (never more than its size, but a blob is exactly it)
		return nil, err
	}
	b := &store.Blob{SHA: sha, Mime: blobMime(u.Name, head), Size: u.Size, Name: u.Name, ProjectID: project}
	if err := e.keepSpool(part, sha, func() error { return e.st.FinishUpload(id, b) }); err != nil {
		return nil, err
	}
	return e.uploadedRef(u.ThreadID, sha, u.Name)
}

// uploadedRef is the ref an upload's answer gives (as UploadAttachment's).
func (e *Engine) uploadedRef(holder, sha, name string) (*store.Attachment, error) {
	b, err := e.st.Blob(sha)
	if err != nil {
		return nil, err
	}
	w, h := e.imageSize(sha)
	a := &store.Attachment{SHA: sha, Name: name, Mime: b.Mime, Size: b.Size, W: w, H: h, Preview: e.previewOf(sha, name, true)}
	if strings.HasPrefix(holder, "op_") {
		a.Note = e.opFileNote(*a)
	}
	return a, nil
}

// CancelUpload forgets an upload and its part file (nothing, for one that isn't there).
func (e *Engine) CancelUpload(id string) error {
	if !store.ValidUploadID(id) {
		return nil
	}
	if err := e.st.DropPendingUpload(id); err != nil {
		return err
	}
	if err := os.Remove(e.partPath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// sweepParts removes the part files nothing wants: an upload's whose row went (swept, its chat
// deleted, cancelled), and a stream cut off (a runner's file, a single request's: at start-up
// all of them, as no stream survives a restart).
func (e *Engine) sweepParts(startup bool) {
	ents, err := os.ReadDir(e.uploadsDir()) // (before the rows: see StartUpload)
	if err != nil {
		return
	}
	wanted, err := e.st.UnfinishedUploadIDs()
	if err != nil {
		log.Printf("uploads: reading the unfinished ones: %v", err)
		return
	}
	for _, d := range ents {
		name := d.Name()
		p := filepath.Join(e.uploadsDir(), name)
		switch id, isPart := strings.CutSuffix(name, ".part"); {
		case isPart && store.ValidUploadID(id):
			if !wanted[id] {
				_ = os.Remove(p)
			}
		case strings.HasPrefix(name, "out-") || strings.HasPrefix(name, "in-"): // (spoolTo's, being written)
			if fi, err := d.Info(); startup || (err == nil && time.Since(fi.ModTime()) > strayOutPart) {
				_ = os.Remove(p)
			}
		default:
			_ = os.RemoveAll(p)
		}
	}
}

// strayBlobAge: a file in blobs/ with no row for this long is nobody's (a server stopped
// between putting it in place and writing its rows, and the upload wasn't tried again).
const strayBlobAge = time.Hour

// sweepStrayBlobs removes the files in blobs/ the store has no row for. One being stored now
// has its row within its writer's hold of blobMu (keepSpool), or is younger than the grace.
func (e *Engine) sweepStrayBlobs() {
	dir := filepath.Dir(e.BlobPath("x"))
	ents, err := os.ReadDir(dir) // (before the rows: a blob stored meanwhile isn't in this list)
	if err != nil {
		return
	}
	have, err := e.st.BlobIDs()
	if err != nil {
		log.Printf("blobs: reading their rows: %v", err)
		return
	}
	for _, d := range ents {
		sha := d.Name()
		if !store.ValidBlobSHA(sha) || have[sha] {
			continue
		}
		if fi, err := d.Info(); err != nil || !fi.Mode().IsRegular() || time.Since(fi.ModTime()) < strayBlobAge {
			continue
		}
		e.blobMu.Lock()
		if _, err := e.st.Blob(sha); errors.Is(err, store.ErrNotFound) {
			_ = os.Remove(filepath.Join(dir, sha))
		}
		e.blobMu.Unlock()
	}
}

// sweepPendingUploads forgets uploads untouched for a day, and their part files.
func (e *Engine) sweepPendingUploads() {
	if _, err := e.st.SweepPendingUploads(pendingUploadAge); err != nil {
		log.Printf("sweeping unfinished uploads: %v", err)
	}
	e.sweepParts(false)
}
