package core

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Registry is the control plane's image store: the OCI distribution API for the images it
// builds, so the machines in the pool pull them (by digest) instead of building their own.
// Only the control plane pushes (from its own Docker, through a loopback listener with a
// password of its own); machines read through /machine/v1/registry with their token, each
// only the base image and the images of projects it runs chats of (machineapi.go).
//
// On disk (<data>/registry):
//
//	blobs/sha256/<hex>              layers, configs and manifests, by digest
//	uploads/<id>                    blob uploads under way
//	repos/<name>/links/<hex>        a blob that belongs to the repository (only those are served)
//	repos/<name>/manifests/<hex>    a manifest of the repository; the file holds its media type
//	repos/<name>/tags/<tag>         a tag; the file holds the manifest's digest
//
// Repositories are sb/base and sb/p-<project>. Nothing is ever deleted through the API: the
// control plane's hourly sweep keeps each repository's current image (and the one before it
// for an hour) and removes the rest (GC).
type Registry struct {
	dir string
	mu  sync.Mutex // manifests, tags, links, and GC
}

func NewRegistry(dir string) *Registry { return &Registry{dir: dir} }

var (
	regNameRe   = regexp.MustCompile(`^sb/(base|p-[A-Za-z0-9_]{3,40})$`)
	regTagRe    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)
	regDigestRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	regUploadRe = regexp.MustCompile(`^[0-9a-f]{32}$`)
	regPathRe   = regexp.MustCompile(`^/v2/(sb/[^/]+)/(manifests|blobs/uploads|blobs)/(.*)$`)
)

// ValidRegistryRepo, ValidDigest: names a machine accepts in a start (machine/images.go).
func ValidRegistryRepo(s string) bool { return regNameRe.MatchString(s) }
func ValidDigest(s string) bool       { return regDigestRe.MatchString(s) }

// regMaxManifest bounds a manifest (they're a few KB).
const regMaxManifest = 4 << 20

// regGrace: a blob or link younger than this isn't collected (a push uploads its blobs before
// the manifest that names them), nor an image that was current until this long ago.
const regGrace = time.Hour

func (r *Registry) blobPath(digest string) string {
	return filepath.Join(r.dir, "blobs", "sha256", strings.TrimPrefix(digest, "sha256:"))
}
func (r *Registry) repoDir(name string) string { return filepath.Join(r.dir, "repos", name) }
func (r *Registry) linkPath(name, digest string) string {
	return filepath.Join(r.repoDir(name), "links", strings.TrimPrefix(digest, "sha256:"))
}
func (r *Registry) manifestPath(name, digest string) string {
	return filepath.Join(r.repoDir(name), "manifests", strings.TrimPrefix(digest, "sha256:"))
}

// HasManifest tells whether the repository has the manifest.
func (r *Registry) HasManifest(name, digest string) bool {
	return regNameRe.MatchString(name) && regDigestRe.MatchString(digest) && exists(r.manifestPath(name, digest)) && exists(r.blobPath(digest))
}

// TagDigest is the manifest a tag names ("" when none).
func (r *Registry) TagDigest(name, tag string) string {
	if !regNameRe.MatchString(name) || !regTagRe.MatchString(tag) {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(r.repoDir(name), "tags", tag))
	if d := strings.TrimSpace(string(b)); err == nil && regDigestRe.MatchString(d) {
		return d
	}
	return ""
}

// writeAtomic writes atomically (a reader never sees half a file).
func writeAtomic(p string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp := p + ".tmp" + randomHex(4)
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

type regError struct {
	status int
	code   string
	msg    string
}

func regFail(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"errors": []map[string]string{{"code": code, "message": msg}}})
}

// Handler serves /v2/. write: pushes are taken (the control plane's loopback listener only).
// may: whether the caller may read a repository (nil: any). password: required as HTTP Basic
// auth when set (the push listener's).
func (r *Registry) Handler(write bool, may func(name string) bool, password string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
		if password != "" {
			_, pw, ok := req.BasicAuth()
			if !ok || subtle.ConstantTimeCompare([]byte(pw), []byte(password)) != 1 {
				w.Header().Set("WWW-Authenticate", `Basic realm="switchboard"`)
				regFail(w, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required")
				return
			}
		}
		if req.URL.Path == "/v2/" || req.URL.Path == "/v2" {
			if req.Method != http.MethodGet && req.Method != http.MethodHead {
				regFail(w, http.StatusMethodNotAllowed, "UNSUPPORTED", "")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("{}"))
			return
		}
		m := regPathRe.FindStringSubmatch(req.URL.Path)
		if m == nil || !regNameRe.MatchString(m[1]) {
			regFail(w, http.StatusNotFound, "NAME_UNKNOWN", "no such repository")
			return
		}
		name, kind, rest := m[1], m[2], m[3]
		if may != nil && !may(name) {
			regFail(w, http.StatusForbidden, "DENIED", "this machine may not read "+name)
			return
		}
		reading := req.Method == http.MethodGet || req.Method == http.MethodHead
		if !reading && !write {
			regFail(w, http.StatusMethodNotAllowed, "UNSUPPORTED", "read-only")
			return
		}
		var err *regError
		switch {
		case kind == "manifests" && reading:
			err = r.getManifest(w, req, name, rest)
		case kind == "manifests" && req.Method == http.MethodPut:
			err = r.putManifest(w, req, name, rest)
		case kind == "blobs" && reading:
			if write && req.Method == http.MethodHead { // a push checking for a layer it will name: kept from the GC
				r.touchLink(name, rest)
			}
			err = r.getBlob(w, req, name, rest)
		case kind == "blobs/uploads" && req.Method == http.MethodPost && rest == "":
			err = r.startUpload(w, req, name)
		case kind == "blobs/uploads" && (req.Method == http.MethodPatch || req.Method == http.MethodPut):
			err = r.continueUpload(w, req, name, rest)
		default:
			err = &regError{http.StatusMethodNotAllowed, "UNSUPPORTED", "not supported"}
		}
		if err != nil {
			regFail(w, err.status, err.code, err.msg)
		}
	})
}

func (r *Registry) getManifest(w http.ResponseWriter, req *http.Request, name, ref string) *regError {
	digest := ref
	if !regDigestRe.MatchString(ref) {
		if digest = r.TagDigest(name, ref); digest == "" {
			return &regError{http.StatusNotFound, "MANIFEST_UNKNOWN", "no such tag"}
		}
	}
	mt, err := os.ReadFile(r.manifestPath(name, digest))
	if err != nil {
		return &regError{http.StatusNotFound, "MANIFEST_UNKNOWN", "no such manifest"}
	}
	f, err := os.Open(r.blobPath(digest))
	if err != nil {
		return &regError{http.StatusNotFound, "MANIFEST_UNKNOWN", "no such manifest"}
	}
	defer f.Close()
	w.Header().Set("Content-Type", strings.TrimSpace(string(mt)))
	w.Header().Set("Docker-Content-Digest", digest)
	w.Header().Set("Etag", `"`+digest+`"`)
	http.ServeContent(w, req, "", time.Time{}, f)
	return nil
}

func (r *Registry) getBlob(w http.ResponseWriter, req *http.Request, name, digest string) *regError {
	if !regDigestRe.MatchString(digest) || !exists(r.linkPath(name, digest)) {
		return &regError{http.StatusNotFound, "BLOB_UNKNOWN", "no such blob"}
	}
	f, err := os.Open(r.blobPath(digest))
	if err != nil {
		return &regError{http.StatusNotFound, "BLOB_UNKNOWN", "no such blob"}
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Docker-Content-Digest", digest)
	w.Header().Set("Etag", `"`+digest+`"`)
	http.ServeContent(w, req, "", time.Time{}, f)
	return nil
}

// link makes a stored blob part of a repository (a new link, or a refreshed one: its time
// keeps it from the GC while the push that made it finishes).
func (r *Registry) link(name, digest string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return writeAtomic(r.linkPath(name, digest), nil)
}

// touchLink renews a link's time (the GC spares links younger than regGrace).
func (r *Registry) touchLink(name, digest string) {
	if !regDigestRe.MatchString(digest) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	_ = os.Chtimes(r.linkPath(name, digest), now, now)
}

func (r *Registry) startUpload(w http.ResponseWriter, req *http.Request, name string) *regError {
	q := req.URL.Query()
	// a blob another repository has (Docker offers the base image's layers this way)
	if from, d := q.Get("from"), q.Get("mount"); d != "" && regNameRe.MatchString(from) && regDigestRe.MatchString(d) &&
		exists(r.linkPath(from, d)) && exists(r.blobPath(d)) {
		if err := r.link(name, d); err != nil {
			return &regError{http.StatusInternalServerError, "UNKNOWN", err.Error()}
		}
		w.Header().Set("Location", "/v2/"+name+"/blobs/"+d)
		w.Header().Set("Docker-Content-Digest", d)
		w.WriteHeader(http.StatusCreated)
		return nil
	}
	id := randomHex(16)
	p := filepath.Join(r.dir, "uploads", id)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return &regError{http.StatusInternalServerError, "UNKNOWN", err.Error()}
	}
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		return &regError{http.StatusInternalServerError, "UNKNOWN", err.Error()}
	}
	if d := q.Get("digest"); d != "" { // a monolithic upload: the body is the blob
		return r.finishUpload(w, req, name, id, d)
	}
	w.Header().Set("Location", "/v2/"+name+"/blobs/uploads/"+id)
	w.Header().Set("Docker-Upload-UUID", id)
	w.Header().Set("Range", "0-0")
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusAccepted)
	return nil
}

func (r *Registry) continueUpload(w http.ResponseWriter, req *http.Request, name, id string) *regError {
	if !regUploadRe.MatchString(id) || !exists(filepath.Join(r.dir, "uploads", id)) {
		return &regError{http.StatusNotFound, "BLOB_UPLOAD_UNKNOWN", "no such upload"}
	}
	if req.Method == http.MethodPut {
		return r.finishUpload(w, req, name, id, req.URL.Query().Get("digest"))
	}
	n, err := r.appendUpload(id, req.Body)
	if err != nil {
		return &regError{http.StatusInternalServerError, "UNKNOWN", err.Error()}
	}
	w.Header().Set("Location", "/v2/"+name+"/blobs/uploads/"+id)
	w.Header().Set("Docker-Upload-UUID", id)
	w.Header().Set("Range", fmt.Sprintf("0-%d", max(n-1, 0)))
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusAccepted)
	return nil
}

// appendUpload adds a chunk to an upload and returns its size so far.
func (r *Registry) appendUpload(id string, body io.Reader) (int64, error) {
	f, err := os.OpenFile(filepath.Join(r.dir, "uploads", id), os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	if _, err := io.Copy(f, body); err != nil {
		return 0, err
	}
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

// finishUpload checks the upload against its digest and stores it as a blob of the repository.
func (r *Registry) finishUpload(w http.ResponseWriter, req *http.Request, name, id, digest string) *regError {
	p := filepath.Join(r.dir, "uploads", id)
	defer os.Remove(p)
	if !regDigestRe.MatchString(digest) {
		return &regError{http.StatusBadRequest, "DIGEST_INVALID", "a sha256 digest is required"}
	}
	if _, err := r.appendUpload(id, req.Body); err != nil {
		return &regError{http.StatusInternalServerError, "UNKNOWN", err.Error()}
	}
	f, err := os.Open(p)
	if err != nil {
		return &regError{http.StatusInternalServerError, "UNKNOWN", err.Error()}
	}
	h := sha256.New()
	_, err = io.Copy(h, f)
	f.Close()
	if err != nil {
		return &regError{http.StatusInternalServerError, "UNKNOWN", err.Error()}
	}
	if got := "sha256:" + hex.EncodeToString(h.Sum(nil)); got != digest {
		return &regError{http.StatusBadRequest, "DIGEST_INVALID", "the upload's digest is " + got}
	}
	if err := r.storeBlob(name, digest, func(dst string) error { return os.Rename(p, dst) }); err != nil {
		return &regError{http.StatusInternalServerError, "UNKNOWN", err.Error()}
	}
	w.Header().Set("Location", "/v2/"+name+"/blobs/"+digest)
	w.Header().Set("Docker-Content-Digest", digest)
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusCreated)
	return nil
}

// storeBlob puts a checked blob in place (unless it's there) and links it to the repository,
// under the lock (the GC never sees a blob without its link).
func (r *Registry) storeBlob(name, digest string, put func(dst string) error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	dst := r.blobPath(digest)
	if !exists(dst) {
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return err
		}
		if err := put(dst); err != nil {
			return err
		}
	}
	return writeAtomic(r.linkPath(name, digest), nil)
}

// manifestRefs is what a manifest (or an index) names: its config and layers, or its
// manifests.
type manifestRefs struct {
	MediaType string `json:"mediaType"`
	Config    *struct {
		Digest string `json:"digest"`
	} `json:"config"`
	Layers []struct {
		Digest string `json:"digest"`
	} `json:"layers"`
	Manifests []struct {
		Digest string `json:"digest"`
	} `json:"manifests"`
}

func (m manifestRefs) blobs() []string {
	var out []string
	if m.Config != nil {
		out = append(out, m.Config.Digest)
	}
	for _, l := range m.Layers {
		out = append(out, l.Digest)
	}
	return out
}

func (m manifestRefs) children() []string {
	var out []string
	for _, c := range m.Manifests {
		out = append(out, c.Digest)
	}
	return out
}

var manifestTypes = map[string]bool{
	"application/vnd.docker.distribution.manifest.v2+json":      true,
	"application/vnd.docker.distribution.manifest.list.v2+json": true,
	"application/vnd.oci.image.manifest.v1+json":                true,
	"application/vnd.oci.image.index.v1+json":                   true,
}

func (r *Registry) putManifest(w http.ResponseWriter, req *http.Request, name, ref string) *regError {
	isDigest := regDigestRe.MatchString(ref)
	if !isDigest && !regTagRe.MatchString(ref) {
		return &regError{http.StatusBadRequest, "TAG_INVALID", "bad tag"}
	}
	body, err := io.ReadAll(io.LimitReader(req.Body, regMaxManifest+1))
	if err != nil || len(body) > regMaxManifest {
		return &regError{http.StatusBadRequest, "MANIFEST_INVALID", "unreadable or too large"}
	}
	var m manifestRefs
	if err := json.Unmarshal(body, &m); err != nil {
		return &regError{http.StatusBadRequest, "MANIFEST_INVALID", "not JSON"}
	}
	mt := strings.TrimSpace(strings.Split(req.Header.Get("Content-Type"), ";")[0])
	if mt == "" {
		mt = m.MediaType
	}
	if !manifestTypes[mt] {
		return &regError{http.StatusBadRequest, "MANIFEST_INVALID", "unsupported media type " + mt}
	}
	sum := sha256.Sum256(body)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	if isDigest && ref != digest {
		return &regError{http.StatusBadRequest, "DIGEST_INVALID", "the manifest's digest is " + digest}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, d := range m.blobs() {
		if !regDigestRe.MatchString(d) || !exists(r.linkPath(name, d)) || !exists(r.blobPath(d)) {
			return &regError{http.StatusBadRequest, "MANIFEST_BLOB_UNKNOWN", "blob " + d + " isn't in " + name}
		}
	}
	for _, d := range m.children() {
		if !regDigestRe.MatchString(d) || !exists(r.manifestPath(name, d)) {
			return &regError{http.StatusBadRequest, "MANIFEST_UNKNOWN", "manifest " + d + " isn't in " + name}
		}
	}
	if !exists(r.blobPath(digest)) {
		if err := writeAtomic(r.blobPath(digest), body); err != nil {
			return &regError{http.StatusInternalServerError, "UNKNOWN", err.Error()}
		}
	}
	if err := writeAtomic(r.manifestPath(name, digest), []byte(mt)); err != nil {
		return &regError{http.StatusInternalServerError, "UNKNOWN", err.Error()}
	}
	if !isDigest {
		if err := writeAtomic(filepath.Join(r.repoDir(name), "tags", ref), []byte(digest)); err != nil {
			return &regError{http.StatusInternalServerError, "UNKNOWN", err.Error()}
		}
	}
	w.Header().Set("Location", "/v2/"+name+"/manifests/"+digest)
	w.Header().Set("Docker-Content-Digest", digest)
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusCreated)
	return nil
}

// readManifest is a stored manifest's references.
func (r *Registry) readManifest(digest string) (manifestRefs, error) {
	var m manifestRefs
	b, err := os.ReadFile(r.blobPath(digest))
	if err != nil {
		return m, err
	}
	return m, json.Unmarshal(b, &m)
}

// GC keeps, per repository, the manifests in keep (and what they name) and removes the rest:
// other manifests and their tags, a repository nothing keeps, links and blobs nothing names
// (older than regGrace: a push under way uploads its blobs first), and uploads left for a
// day. It reports what it freed.
func (r *Registry) GC(keep map[string][]string) (freed int64, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	old := func(p string) bool {
		st, err := os.Stat(p)
		return err == nil && now.Sub(st.ModTime()) > regGrace
	}
	repos, err := r.repos()
	if err != nil {
		return 0, err
	}
	used := map[string]bool{} // blobs (manifests included) any repository keeps
	for _, name := range repos {
		kept := map[string]bool{}
		var mark func(d string)
		mark = func(d string) {
			if kept[d] || !exists(r.manifestPath(name, d)) {
				return
			}
			kept[d] = true
			if m, err := r.readManifest(d); err == nil {
				for _, c := range m.children() {
					mark(c)
				}
			}
		}
		for _, d := range keep[name] {
			mark(d)
		}
		linked := map[string]bool{}
		entries, _ := os.ReadDir(filepath.Join(r.repoDir(name), "manifests"))
		for _, e := range entries {
			d := "sha256:" + e.Name()
			if !regDigestRe.MatchString(d) {
				continue
			}
			if !kept[d] && old(r.manifestPath(name, d)) {
				_ = os.Remove(r.manifestPath(name, d))
				continue
			}
			kept[d] = true // (a push under way, recorded once it ends)
			used[d] = true
			if m, err := r.readManifest(d); err == nil {
				for _, b := range m.blobs() {
					linked[b] = true
				}
			}
		}
		tags, _ := os.ReadDir(filepath.Join(r.repoDir(name), "tags"))
		for _, t := range tags {
			if d := r.TagDigest(name, t.Name()); !kept[d] {
				_ = os.Remove(filepath.Join(r.repoDir(name), "tags", t.Name()))
			}
		}
		links, _ := os.ReadDir(filepath.Join(r.repoDir(name), "links"))
		for _, l := range links {
			d := "sha256:" + l.Name()
			switch {
			case linked[d]:
				used[d] = true
			case old(r.linkPath(name, d)):
				_ = os.Remove(r.linkPath(name, d))
			default:
				used[d] = true // (a push under way)
			}
		}
		if len(kept) == 0 && !hasEntries(filepath.Join(r.repoDir(name), "links")) {
			_ = os.RemoveAll(r.repoDir(name))
		}
	}
	blobs, _ := os.ReadDir(filepath.Join(r.dir, "blobs", "sha256"))
	for _, b := range blobs {
		d := "sha256:" + b.Name()
		if used[d] || !old(r.blobPath(d)) {
			continue
		}
		if st, err := os.Stat(r.blobPath(d)); err == nil {
			if os.Remove(r.blobPath(d)) == nil {
				freed += st.Size()
			}
		}
	}
	ups, _ := os.ReadDir(filepath.Join(r.dir, "uploads"))
	for _, u := range ups {
		p := filepath.Join(r.dir, "uploads", u.Name())
		if st, err := os.Stat(p); err == nil && now.Sub(st.ModTime()) > 24*time.Hour {
			_ = os.Remove(p)
		}
	}
	return freed, nil
}

// repos lists the repositories on disk (sb/<name>).
func (r *Registry) repos() ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(r.dir, "repos", "sb"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if n := "sb/" + e.Name(); e.IsDir() && regNameRe.MatchString(n) {
			out = append(out, n)
		}
	}
	return out, nil
}

func hasEntries(dir string) bool {
	entries, _ := os.ReadDir(dir)
	return len(entries) > 0
}

// Size is what the registry holds on disk (its blobs).
func (r *Registry) Size() int64 {
	var n int64
	blobs, _ := os.ReadDir(filepath.Join(r.dir, "blobs", "sha256"))
	for _, b := range blobs {
		if st, err := b.Info(); err == nil {
			n += st.Size()
		}
	}
	return n
}
