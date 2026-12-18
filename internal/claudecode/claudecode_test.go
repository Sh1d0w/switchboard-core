package claudecode

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// tgz is an npm platform package holding files (name: content).
func tgz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	tw := tar.NewWriter(zw)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func sum(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// served is an installer whose pin is served by a local server (counting downloads).
func served(t *testing.T, version string, body []byte, pinned Archive) (*Installer, *int) {
	t.Helper()
	var mu sync.Mutex
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	pinned.URL = srv.URL + "/claude-code-linux-x64-" + version + ".tgz"
	oldHost, oldPause := allowedHost, retryPause
	allowedHost = func(u string) bool { return strings.HasPrefix(u, srv.URL+"/") }
	retryPause = 0
	t.Cleanup(func() { allowedHost, retryPause = oldHost, oldPause })
	i := New(t.TempDir())
	i.arch = "amd64"
	i.lock = Lock{Version: version, Archives: map[string]Archive{"amd64": pinned}}
	return i, &hits
}

// The pinned archive is downloaded once, checked, and only its program kept, executable by
// all whatever the umask.
func TestEnsureInstallsThePinnedBinary(t *testing.T) {
	old := syscall.Umask(0o077)
	t.Cleanup(func() { syscall.Umask(old) })
	body := tgz(t, map[string]string{"package/claude": "#!/bin/sh\necho 9.9.9\n", "package/README.md": "x"})
	i, hits := served(t, "9.9.9", body, Archive{Size: int64(len(body)), SHA256: sum(body)})
	if i.Ready() {
		t.Fatal("ready before Ensure")
	}
	var seen int64
	if err := i.Ensure(context.Background(), func(done, total int64) { seen = done }); err != nil {
		t.Fatal(err)
	}
	if !i.Ready() || seen != int64(len(body)) {
		t.Fatalf("ready %v, progress %d of %d", i.Ready(), seen, len(body))
	}
	ents, _ := os.ReadDir(i.Dir())
	if len(ents) != 1 || ents[0].Name() != "claude" {
		t.Fatalf("the folder holds %v, want the program alone", ents)
	}
	for _, p := range []string{i.root, i.Dir(), filepath.Join(i.Dir(), "claude")} {
		if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o755 {
			t.Errorf("%s: %v, want rwxr-xr-x (the chat's user isn't this one)", p, fi.Mode())
		}
	}
	if ents, _ := os.ReadDir(i.root); len(ents) != 1 || ents[0].Name() != "9.9.9" {
		t.Fatalf("the data folder holds %v, want the version's folder alone (no archive or work folder kept)", ents)
	}
	if err := i.Ensure(context.Background(), nil); err != nil || *hits != 1 {
		t.Fatalf("again: %v, %d downloads", err, *hits)
	}
}

// A download that isn't the pinned archive (another sum, another size) installs nothing.
func TestEnsureRefusesAnotherArchive(t *testing.T) {
	body := tgz(t, map[string]string{"package/claude": "evil"})
	for name, a := range map[string]Archive{
		"sum":     {Size: int64(len(body)), SHA256: strings.Repeat("0", 64)},
		"shorter": {Size: int64(len(body)) + 10, SHA256: sum(body)},
		"longer":  {Size: int64(len(body)) - 10, SHA256: sum(body)},
	} {
		i, _ := served(t, "9.9.9", body, a)
		err := i.Ensure(context.Background(), nil)
		if err == nil || i.Ready() {
			t.Errorf("%s: installed (%v)", name, err)
		}
		if name != "shorter" && !errors.Is(err, ErrChecksum) {
			t.Errorf("%s: %v, want ErrChecksum", name, err)
		}
		if ents, _ := os.ReadDir(i.root); len(ents) != 0 {
			t.Errorf("%s: left %v", name, ents)
		}
	}
}

// An archive without the program, or with it as a link, installs nothing.
func TestEnsureRefusesAnArchiveWithoutTheProgram(t *testing.T) {
	body := tgz(t, map[string]string{"package/other": "x"})
	i, _ := served(t, "9.9.9", body, Archive{Size: int64(len(body)), SHA256: sum(body)})
	if err := i.Ensure(context.Background(), nil); err == nil || i.Ready() {
		t.Fatalf("installed: %v", err)
	}
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	tw := tar.NewWriter(zw)
	_ = tw.WriteHeader(&tar.Header{Name: "package/claude", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"})
	_ = tw.Close()
	_ = zw.Close()
	link := b.Bytes()
	i, _ = served(t, "9.9.9", link, Archive{Size: int64(len(link)), SHA256: sum(link)})
	if err := i.Ensure(context.Background(), nil); err == nil || i.Ready() {
		t.Fatalf("a link installed: %v", err)
	}
}

// Only the npm registry's Claude Code packages are downloaded.
func TestOnlyTheRegistry(t *testing.T) {
	i := New(t.TempDir())
	i.arch = "amd64"
	i.lock = Lock{Version: "9.9.9", Archives: map[string]Archive{"amd64": {URL: "https://example.com/claude.tgz", Size: 1, SHA256: "00"}}}
	if err := i.Ensure(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("%v", err)
	}
	i = New(t.TempDir()) // (a fresh one: the refusal above is remembered for failPause)
	i.arch = "riscv64"
	if err := i.Ensure(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "riscv64") {
		t.Fatalf("another CPU: %v", err)
	}
	for _, u := range []string{Pin().Archives["amd64"].URL, Pin().Archives["arm64"].URL} {
		if !allowedHost(u) {
			t.Errorf("the pin's own %s isn't allowed", u)
		}
	}
}

// A new pin keeps the one before it (a running chat may still use it) and removes older ones,
// and what interrupted installs left (an old archive, a half-made folder, a stale work
// folder), but not the work folder of an install under way.
func TestPruneKeepsThePreviousPin(t *testing.T) {
	body := tgz(t, map[string]string{"package/claude": "new"})
	i, _ := served(t, "3.0.0", body, Archive{Size: int64(len(body)), SHA256: sum(body)})
	for n, v := range []string{"1.0.0", "2.0.0", "2.0.0.tmp", workPrefix + "crashed", workPrefix + "busy"} {
		d := filepath.Join(i.root, v)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(time.Duration(n-2) * time.Hour)
		if v == workPrefix+"crashed" {
			at = time.Now().Add(-staleWork - time.Minute)
		}
		_ = os.Chtimes(d, at, at)
	}
	if err := os.WriteFile(filepath.Join(i.root, "2.0.0.tgz"), []byte("half"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := i.Ensure(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	var names []string
	ents, _ := os.ReadDir(i.root)
	for _, e := range ents {
		names = append(names, e.Name())
	}
	if strings.Join(names, ",") != workPrefix+"busy,2.0.0,3.0.0" {
		t.Fatalf("left %v, want the previous pin and the new one", names)
	}
}

// The compiled-in pin is whole: both CPUs, sizes and sums.
func TestThePin(t *testing.T) {
	p := Pin()
	if p.Version == "" {
		t.Fatal("no version")
	}
	for _, arch := range []string{"amd64", "arm64"} {
		a, ok := p.Archives[arch]
		if !ok || a.Size <= 0 || len(a.SHA256) != 64 || !strings.HasSuffix(a.URL, "-"+p.Version+".tgz") {
			t.Errorf("%s: %+v", arch, a)
		}
	}
}

// A failed install is answered from memory for a while (no download per chat start); a
// caller that gives up while another installs isn't held, and isn't counted as a failure.
func TestFailureRememberedAndWaitsCancel(t *testing.T) {
	body := tgz(t, map[string]string{"package/claude": "x"})
	i, hits := served(t, "9.9.9", body, Archive{Size: int64(len(body)), SHA256: strings.Repeat("0", 64)})
	first := i.Ensure(context.Background(), nil)
	if !errors.Is(first, ErrChecksum) {
		t.Fatalf("%v", first)
	}
	if err := i.Ensure(context.Background(), nil); !errors.Is(err, ErrChecksum) || *hits != 1 {
		t.Fatalf("again: %v after %d downloads, want the same error and 1", err, *hits)
	}
	old := failPause
	failPause = 0
	t.Cleanup(func() { failPause = old })
	_ = i.Ensure(context.Background(), nil)
	if *hits != 2 {
		t.Fatalf("after the pause: %d downloads, want 2", *hits)
	}

	// one install for every waiter: the first caller giving up doesn't end it for the others
	release := make(chan struct{})
	var mu sync.Mutex
	gets := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gets++
		mu.Unlock()
		<-release
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	allowedHost = func(u string) bool { return strings.HasPrefix(u, srv.URL+"/") } // (served's cleanup puts it back)
	j := New(t.TempDir())
	j.arch = "amd64"
	j.lock = Lock{Version: "9.9.9", Archives: map[string]Archive{"amd64": {URL: srv.URL + "/claude-code-linux-x64-9.9.9.tgz", Size: int64(len(body)), SHA256: sum(body)}}}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := j.Ensure(ctx, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a waiter that gave up: %v", err)
	}
	second := make(chan error, 1)
	go func() { second <- j.Ensure(context.Background(), nil) }()
	time.Sleep(50 * time.Millisecond)
	close(release)
	if err := <-second; err != nil || !j.Ready() {
		t.Fatalf("the other waiter: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if gets != 1 {
		t.Errorf("%d downloads, want 1 (the first caller's, carried on)", gets)
	}
	if j.lastFailure() != nil {
		t.Error("giving up was remembered as a failure")
	}
}

// A CPU the pin has no build for is remembered for good; a 404 isn't tried again.
func TestPermanentAndRefused(t *testing.T) {
	i := New(t.TempDir())
	i.arch = "riscv64"
	if err := i.Ensure(context.Background(), nil); !errors.Is(err, ErrNoBuild) {
		t.Fatalf("%v", err)
	}
	old := failPause
	failPause = 0
	t.Cleanup(func() { failPause = old })
	if err := i.lastFailure(); !errors.Is(err, ErrNoBuild) {
		t.Errorf("forgotten: %v", err)
	}
	var gets atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { gets.Add(1); http.NotFound(w, r) }))
	t.Cleanup(srv.Close)
	err := fetch(context.Background(), Archive{URL: srv.URL + "/x.tgz", Size: 1, SHA256: strings.Repeat("0", 64)}, filepath.Join(t.TempDir(), "x"), nil)
	if !errors.Is(err, errRefused) || gets.Load() != 1 {
		t.Errorf("%v after %d tries", err, gets.Load())
	}
}

// A download that stops sending fails its attempt instead of waiting forever.
func TestStalledDownload(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("abc"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	old := readIdle
	readIdle = 100 * time.Millisecond
	t.Cleanup(func() { readIdle = old })
	err := fetchOnce(context.Background(), Archive{URL: srv.URL + "/x.tgz", Size: 100, SHA256: strings.Repeat("0", 64)}, filepath.Join(t.TempDir(), "x"), nil)
	if err == nil || !strings.Contains(err.Error(), "nothing came") {
		t.Fatalf("%v", err)
	}
}
