// Package s3test is a small in-memory S3 (path-style) for tests.
package s3test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// Server is a path-style S3 for tests. It checks what it can without sharing the client's
// signer: every request carries a SigV4 Authorization header for the scope (the access key
// WRONG is refused),
// and x-amz-content-sha256 matches the body it got.
type Server struct {
	mu        sync.Mutex
	Bucket    string
	Objects   map[string][]byte
	Uploads   map[string]map[int][]byte
	Aborted   int
	FailParts int // fail this many part uploads with a 500 (retries must cope)
	// LoseComplete: the next completed upload answers 500 (as if its answer were lost)
	LoseComplete bool
	Completes    int
	Requests     int // every request, test connections included
	Writes       int // objects written (puts and completed uploads), test objects excluded
	t            testing.TB
	URL          string
}

// New starts a fake S3 for the bucket "bkt" (path-style), closed when the test ends.
func New(t testing.TB) *Server {
	f := &Server{Bucket: "bkt", Objects: map[string][]byte{}, Uploads: map[string]map[int][]byte{}, t: t}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	f.URL = srv.URL
	return f
}

// Get returns a stored object.
func (f *Server) Get(key string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.Objects[key]
	return b, ok
}

// Count returns the requests and writes so far.
func (f *Server) Count() (requests, writes int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Requests, f.Writes
}

// Keys lists the stored objects.
func (f *Server) Keys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var k []string
	for x := range f.Objects {
		k = append(k, x)
	}
	slices.Sort(k)
	return k
}

func (f *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=") || strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=WRONG/") || !strings.Contains(auth, "/us-east-1/s3/aws4_request") || !strings.Contains(auth, "x-amz-content-sha256") {
		http.Error(w, "<Error><Code>AccessDenied</Code></Error>", 403)
		return
	}
	sum := sha256.Sum256(body)
	if got := r.Header.Get("X-Amz-Content-Sha256"); got != hex.EncodeToString(sum[:]) {
		f.t.Errorf("%s %s: payload hash %s doesn't match the body", r.Method, r.URL, got)
		http.Error(w, "<Error><Code>XAmzContentSHA256Mismatch</Code></Error>", 400)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Requests++
	path := strings.TrimPrefix(r.URL.Path, "/"+f.Bucket)
	key := strings.TrimPrefix(path, "/")
	q := r.URL.Query()
	switch {
	case r.Method == "GET" && key == "" && q.Get("list-type") == "2":
		var keys []string
		for k := range f.Objects {
			if strings.HasPrefix(k, q.Get("prefix")) {
				keys = append(keys, k)
			}
		}
		slices.Sort(keys)
		start := 0
		if tok := q.Get("continuation-token"); tok != "" {
			start, _ = strconv.Atoi(tok)
		}
		end := min(start+2, len(keys)) // tiny pages, so paging is exercised
		var b strings.Builder
		b.WriteString("<ListBucketResult>")
		for _, k := range keys[start:end] {
			fmt.Fprintf(&b, "<Contents><Key>%s</Key><Size>%d</Size><LastModified>2026-11-28T10:00:00.000Z</LastModified></Contents>", k, len(f.Objects[k]))
		}
		if end < len(keys) {
			fmt.Fprintf(&b, "<IsTruncated>true</IsTruncated><NextContinuationToken>%d</NextContinuationToken>", end)
		}
		b.WriteString("</ListBucketResult>")
		_, _ = io.WriteString(w, b.String())
	case r.Method == "POST" && q.Has("uploads"):
		id := fmt.Sprintf("up%d", len(f.Uploads)+1)
		f.Uploads[id] = map[int][]byte{}
		fmt.Fprintf(w, "<InitiateMultipartUploadResult><UploadId>%s</UploadId></InitiateMultipartUploadResult>", id)
	case r.Method == "PUT" && q.Get("uploadId") != "":
		if f.FailParts > 0 {
			f.FailParts--
			http.Error(w, "<Error><Code>InternalError</Code></Error>", 500)
			return
		}
		n, _ := strconv.Atoi(q.Get("partNumber"))
		f.Uploads[q.Get("uploadId")][n] = body
		w.Header().Set("ETag", fmt.Sprintf(`"e%d"`, n))
	case r.Method == "POST" && q.Get("uploadId") != "":
		var req struct {
			Parts []struct {
				Number int    `xml:"PartNumber"`
				ETag   string `xml:"ETag"`
			} `xml:"Part"`
		}
		_ = xml.Unmarshal(body, &req)
		parts, ok := f.Uploads[q.Get("uploadId")]
		if !ok {
			http.Error(w, "<Error><Code>NoSuchUpload</Code></Error>", 404)
			return
		}
		var all []byte
		for i, p := range req.Parts {
			if p.Number != i+1 || p.ETag != fmt.Sprintf(`"e%d"`, p.Number) {
				http.Error(w, "<Error><Code>InvalidPart</Code></Error>", 400)
				return
			}
			all = append(all, parts[p.Number]...)
		}
		f.Objects[key] = all
		f.Completes++
		f.Writes++
		delete(f.Uploads, q.Get("uploadId"))
		if f.LoseComplete { // done, but the answer is lost (the client tries again)
			f.LoseComplete = false
			http.Error(w, "<Error><Code>InternalError</Code></Error>", 500)
			return
		}
		_, _ = io.WriteString(w, "<CompleteMultipartUploadResult/>")
	case r.Method == "DELETE" && q.Get("uploadId") != "":
		delete(f.Uploads, q.Get("uploadId"))
		f.Aborted++
		w.WriteHeader(204)
	case r.Method == "PUT":
		f.Objects[key] = body
		if !strings.Contains(key, ".switchboard-test-") {
			f.Writes++
		}
	case r.Method == "GET":
		b, ok := f.Objects[key]
		if !ok {
			http.Error(w, "<Error><Code>NoSuchKey</Code></Error>", 404)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		_, _ = w.Write(b)
	case r.Method == "DELETE":
		delete(f.Objects, key)
		w.WriteHeader(204)
	default:
		http.Error(w, "<Error><Code>NotImplemented</Code></Error>", 501)
	}
}
