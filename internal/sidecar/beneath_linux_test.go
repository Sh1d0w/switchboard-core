package sidecar

import (
	"os"
	"path/filepath"
	"testing"
)

// A folder's size counts its own files only: a link (to a big file elsewhere, to /, to the
// folder above) counts as a link, and the folder itself given as a link counts nothing.
func TestSizeBeneathFollowsNoLink(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "chat", "profile")
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "a"), make([]byte, 64<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "outside")
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "big"), make([]byte, 4<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Symlink(outside, filepath.Join(dir, "to-outside"))
	_ = os.Symlink("/", filepath.Join(dir, "to-root"))
	n := SizeBeneath(root, "chat", "profile")
	if n < 64<<10 || n >= 1<<20 {
		t.Fatalf("size %d: want the 64 KB file and the links only", n)
	}
	_ = os.Symlink(outside, filepath.Join(root, "chat", "linked"))
	if n := SizeBeneath(root, "chat", "linked"); n != 0 {
		t.Fatalf("a folder that is a link measured %d", n)
	}
	if n := SizeBeneath(root, "chat", "none"); n != 0 {
		t.Fatalf("a missing folder measured %d", n)
	}
}

// Folders nested past what the walk enters aren't counted as empty: what they hold wasn't
// measured, and the answer is more than any cap.
func TestSizeBeneathTooDeep(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "share")
	for i := 0; i <= sizeDepth; i++ {
		p = filepath.Join(p, "d")
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if n := SizeBeneath(root, "share"); n >= SizeTooDeep {
		t.Fatalf("%d folders deep measured %d", sizeDepth, n)
	}
	if err := os.Mkdir(p, 0o700); err != nil {
		t.Fatal(err)
	}
	if n := SizeBeneath(root, "share"); n != SizeTooDeep {
		t.Fatalf("a folder past the depth measured %d", n)
	}
}
