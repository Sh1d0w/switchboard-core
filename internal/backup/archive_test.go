package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)

func archive(t *testing.T, key []byte, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := NewWriter(&buf, key, Meta{Created: t0, Build: "test", Schema: 3})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range sortedKeys(files) {
		if err := w.AddBytes(name, []byte(files[name]), t0); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sortedKeys(m map[string]string) []string {
	var k []string
	for x := range m {
		k = append(k, x)
	}
	for i := range k { // tiny insertion sort (no slices import needed here)
		for j := i; j > 0 && k[j] < k[j-1]; j-- {
			k[j], k[j-1] = k[j-1], k[j]
		}
	}
	return k
}

func TestArchiveExtract(t *testing.T) {
	key := NewKey()
	files := map[string]string{
		"switchboard.db":                                      "db",
		"vault.key":                                           strings.Repeat("k", 32),
		"blobs/" + strings.Repeat("ab", 32):                   "blob",
		"projects/pj_1/memory/MEMORY.md":                      "# memory",
		"projects/pj_1/skills/release.md":                     "# release",
		"projects/pj_1/memory/.git/HEAD":                      "ref: refs/heads/main\n",
		"projects/pj_1/memory/.git/config":                    "[core]\n\tfsmonitor = /bin/evil\n\tbare = false\n",
		"projects/pj_1/memory/.git/hooks/post-commit":         "#!/bin/sh\nevil",
		"projects/pj_1/repos/app.git/HEAD":                    "ref: refs/heads/main\n",
		"projects/pj_1/repos/app.git/refs/heads/sb/main":      "abc\n",
		"projects/pj_1/repos/app.git/config":                  "[core]\n\tsshCommand = evil\n[extensions]\n\tobjectFormat = sha256\n",
		"projects/pj_1/repos/app.git/hooks/pre-receive":       "evil",
		"projects/pj_1/repos/app.git/objects/info/alternates": "/home/x/other.git/objects",
	}
	ct := archive(t, key, files)
	dir := t.TempDir()
	meta, err := Extract(bytes.NewReader(ct), key, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Build != "test" || meta.Schema != 3 || !meta.Created.Equal(t0) {
		t.Fatalf("meta %+v", meta)
	}
	read := func(p string) string {
		b, err := os.ReadFile(filepath.Join(dir, p))
		if err != nil {
			return "<missing>"
		}
		return string(b)
	}
	if read("switchboard.db") != "db" || read("projects/pj_1/repos/app.git/refs/heads/sb/main") != "abc\n" || read("projects/pj_1/memory/MEMORY.md") != "# memory" ||
		read("projects/pj_1/skills/release.md") != "# release" {
		t.Fatal("files differ")
	}
	for _, gone := range []string{"projects/pj_1/memory/.git/hooks", "projects/pj_1/repos/app.git/hooks", "projects/pj_1/repos/app.git/objects/info/alternates"} {
		if _, err := os.Lstat(filepath.Join(dir, gone)); err == nil {
			t.Errorf("%s was restored", gone)
		}
	}
	if c := read("projects/pj_1/repos/app.git/config"); strings.Contains(c, "evil") || !strings.Contains(c, "objectformat = sha256") || !strings.Contains(c, "bare = true") {
		t.Errorf("repo config: %q", c)
	}
	if c := read("projects/pj_1/memory/.git/config"); strings.Contains(c, "evil") || !strings.Contains(c, "bare = false") {
		t.Errorf("memory config: %q", c)
	}
	// Verify (no fn) reads the same archive and checks it
	if _, man, err := Read(bytes.NewReader(ct), key, nil, nil); err != nil || len(man.Files) != len(files) || man.Build != "test" {
		t.Fatalf("verify: %v", err)
	}
	// a newer schema is refused before anything is written
	dir2 := t.TempDir()
	_, err = Extract(bytes.NewReader(ct), key, dir2, func(m Meta) error {
		if m.Schema > 2 {
			return errors.New("newer")
		}
		return nil
	})
	if err == nil || err.Error() != "newer" {
		t.Fatalf("schema check: %v", err)
	}
	if ents, _ := os.ReadDir(dir2); len(ents) != 0 {
		t.Fatal("files were written before the check")
	}
}

// rawArchive builds an archive by hand (as a forged or buggy one would be), encrypted with
// the right key, so only the path and manifest checks stand in the way.
func rawArchive(t *testing.T, key []byte, entries []tar.Header, bodies []string, manifest *Manifest) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc, _ := Encrypt(&buf, key, t0)
	gz := gzip.NewWriter(enc)
	tw := tar.NewWriter(gz)
	meta, _ := json.Marshal(Meta{Format: 1, Created: t0, Schema: 1})
	_ = tw.WriteHeader(&tar.Header{Name: MetaName, Size: int64(len(meta)), Mode: 0o600, Typeflag: tar.TypeReg})
	_, _ = tw.Write(meta)
	auto := &Manifest{}
	for i, h := range entries {
		h := h
		if h.Typeflag == tar.TypeReg {
			h.Size = int64(len(bodies[i]))
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(tw, bodies[i])
		sum := sha256.Sum256([]byte(bodies[i]))
		auto.Files = append(auto.Files, ManifestEntry{Path: strings.TrimPrefix(h.Name, DataPrefix), Size: int64(len(bodies[i])), SHA256: hex.EncodeToString(sum[:])})
	}
	if manifest == nil {
		manifest = auto
	}
	mb, _ := json.Marshal(manifest)
	_ = tw.WriteHeader(&tar.Header{Name: ManifestName, Size: int64(len(mb)), Mode: 0o600, Typeflag: tar.TypeReg})
	_, _ = tw.Write(mb)
	_ = tw.Close()
	_ = gz.Close()
	_ = enc.Close()
	return buf.Bytes()
}

func TestExtractRefusesUnsafe(t *testing.T) {
	key := NewKey()
	reg := func(name string) tar.Header { return tar.Header{Name: name, Mode: 0o600, Typeflag: tar.TypeReg} }
	cases := map[string]tar.Header{
		"traversal":           reg("data/projects/pj_1/memory/../../../../etc/x"),
		"absolute":            reg("/etc/passwd"),
		"outside data":        reg("other/file"),
		"unknown top file":    reg("data/evil.sh"),
		"nested repo":         reg("data/projects/pj_1/memory/notes/.git/config"),
		"bad project id":      reg("data/projects/../memory/x"),
		"symlink":             {Name: "data/projects/pj_1/memory/link.md", Linkname: "/etc/passwd", Typeflag: tar.TypeSymlink},
		"hard link":           {Name: "data/projects/pj_1/memory/link.md", Linkname: "data/vault.key", Typeflag: tar.TypeLink},
		"device":              {Name: "data/projects/pj_1/memory/dev", Typeflag: tar.TypeChar, Devmajor: 1, Devminor: 3},
		"repo name traversal": reg("data/projects/pj_1/repos/../x.git/HEAD"),
		"backslash":           reg("data/projects/pj_1/memory/a\\..\\b"),
	}
	for name, h := range cases {
		ct := rawArchive(t, key, []tar.Header{h}, []string{"x"}, nil)
		dir := t.TempDir()
		if _, err := Extract(bytes.NewReader(ct), key, dir, nil); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if _, err := os.Stat("/etc/x"); err == nil {
			t.Fatal("wrote outside")
		}
	}
	// a file that doesn't match the manifest, or one the manifest doesn't list
	ct := rawArchive(t, key, []tar.Header{reg("data/switchboard.db")}, []string{"db"},
		&Manifest{Files: []ManifestEntry{{Path: "switchboard.db", Size: 2, SHA256: strings.Repeat("0", 64)}}})
	if _, err := Extract(bytes.NewReader(ct), key, t.TempDir(), nil); !errors.Is(err, ErrDamaged) {
		t.Errorf("hash mismatch: %v", err)
	}
	ct = rawArchive(t, key, []tar.Header{reg("data/switchboard.db")}, []string{"db"}, &Manifest{})
	if _, err := Extract(bytes.NewReader(ct), key, t.TempDir(), nil); !errors.Is(err, ErrDamaged) {
		t.Errorf("unlisted file: %v", err)
	}
	// the same file twice
	ct = rawArchive(t, key, []tar.Header{reg("data/switchboard.db"), reg("data/switchboard.db")}, []string{"a", "b"}, nil)
	if _, err := Extract(bytes.NewReader(ct), key, t.TempDir(), nil); err == nil {
		t.Error("duplicate accepted")
	}
}

// A file restored over a symlink planted in the target can't escape it (os.Root), and an
// existing file is never overwritten.
func TestExtractIntoRoot(t *testing.T) {
	key := NewKey()
	dir := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "projects")); err != nil {
		t.Fatal(err)
	}
	ct := archive(t, key, map[string]string{"projects/pj_1/memory/MEMORY.md": "x"})
	if _, err := Extract(bytes.NewReader(ct), key, dir, nil); err == nil {
		t.Fatal("followed a link out of the target")
	}
	if ents, _ := os.ReadDir(outside); len(ents) != 0 {
		t.Fatal("wrote through the link")
	}
}

func TestArchiveShortFile(t *testing.T) {
	key := NewKey()
	var buf bytes.Buffer
	w, _ := NewWriter(&buf, key, Meta{Created: t0})
	if err := w.Add("switchboard.db", strings.NewReader("abc"), 10, t0); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	if len(w.Short) != 1 {
		t.Fatal("short file not reported")
	}
	if _, _, err := Read(bytes.NewReader(buf.Bytes()), key, nil, nil); err != nil {
		t.Fatalf("a padded archive still verifies: %v", err)
	}
}
