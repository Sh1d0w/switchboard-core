package sidecar

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type entry struct {
	name, body string
	mode       os.FileMode
}

func writeZip(t *testing.T, entries ...entry) string {
	t.Helper()
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Store}
		h.SetMode(e.mode)
		f, err := w.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "a.zip")
	if err := os.WriteFile(p, b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestUnpackKeepsFilesLinksAndModes(t *testing.T) {
	zp := writeZip(t,
		entry{"bin/", "", os.ModeDir | 0o755},
		entry{"bin/tool", "#!/bin/sh\n", 0o755},
		entry{"lib/data.txt", "data", 0o600},
		entry{"bin/data", "../lib/data.txt", os.ModeSymlink | 0o777},
	)
	dest := filepath.Join(t.TempDir(), "out")
	if err := Unpack(zp, dest); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(dest, "bin/tool")); err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("tool: %v %v", fi, err)
	}
	if fi, err := os.Stat(filepath.Join(dest, "lib/data.txt")); err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatalf("data: %v %v", fi, err)
	}
	if b, err := os.ReadFile(filepath.Join(dest, "bin/data")); err != nil || string(b) != "data" {
		t.Fatalf("through the link: %q %v", b, err)
	}
}

func TestUnpackRefusesEntriesOutsideItsFolder(t *testing.T) {
	cases := map[string][]entry{
		"dot-dot entry": {{"../evil", "x", 0o644}},
		"absolute link": {{"l", "/etc", os.ModeSymlink | 0o777}},
		"link up":       {{"l", "../..", os.ModeSymlink | 0o777}},
		// Each link is lexically inside, but d/out resolves through d/up (the root) to its parent.
		"chained links": {
			{"d/up", "..", os.ModeSymlink | 0o777},
			{"d/out", "up/..", os.ModeSymlink | 0o777},
			{"d/out/evil", "x", 0o644},
		},
	}
	for name, entries := range cases {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			dest := filepath.Join(parent, "box", "out")
			if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := Unpack(writeZip(t, entries...), dest); err == nil {
				t.Fatal("unpacked")
			}
			for _, p := range []string{filepath.Join(parent, "evil"), filepath.Join(parent, "box", "evil")} {
				if _, err := os.Lstat(p); err == nil {
					t.Fatalf("%s was written", p)
				}
			}
			if _, err := os.Stat(dest); err == nil {
				t.Fatal("a refused archive left its folder")
			}
		})
	}
}

func pinned(body string, url string) Download {
	h := sha256.Sum256([]byte(body))
	return Download{URL: url, Size: int64(len(body)), SHA256: hex.EncodeToString(h[:])}
}

func TestFetchRefusesARedirectToAnotherHost(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("the other host was reached")
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/a.zip", http.StatusFound)
	}))
	defer srv.Close()
	allowed := func(u string) bool { return strings.HasPrefix(u, srv.URL+"/") }
	err := Fetch(context.Background(), pinned("x", srv.URL+"/a.zip"), filepath.Join(t.TempDir(), "a.zip"), allowed, nil)
	if err == nil || !strings.Contains(err.Error(), "refusing the redirect") {
		t.Fatalf("err = %v", err)
	}
}

func TestFetchFollowsARedirectItAllows(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/old.zip" {
			http.Redirect(w, r, "/a.zip", http.StatusFound)
			return
		}
		w.Write([]byte("archive"))
	}))
	defer srv.Close()
	allowed := func(u string) bool { return strings.HasPrefix(u, srv.URL+"/") }
	p := filepath.Join(t.TempDir(), "a.zip")
	if err := Fetch(context.Background(), pinned("archive", srv.URL+"/old.zip"), p, allowed, nil); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != "archive" {
		t.Fatalf("got %q", b)
	}
}

func TestFetchOnceFailsAStalledBody(t *testing.T) {
	old := readIdle
	readIdle = 50 * time.Millisecond
	defer func() { readIdle = old }()
	release := make(chan struct{})
	defer close(release)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "10")
		w.Write([]byte("abc"))
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	part := filepath.Join(t.TempDir(), "a.zip.part")
	err := fetchOnce(context.Background(), PinnedClient(func(string) bool { return true }), pinned("abcdefghij", srv.URL+"/a.zip"), part, nil)
	if err == nil || !strings.Contains(err.Error(), "nothing came for") {
		t.Fatalf("err = %v", err)
	}
}
