package core

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWriteAssetsKeepsReplacedVersionsAWeek(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "oldversion")
	if err := os.MkdirAll(filepath.Join(old, "runner"), 0o755); err != nil {
		t.Fatal(err)
	}
	long := time.Now().Add(-30 * 24 * time.Hour)
	_ = os.Chtimes(old, long, long) // written long ago, replaced only now
	runner, _, err := WriteAssets(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(runner, "main.ts")); err != nil {
		t.Fatalf("runner not written: %v", err)
	}
	if _, err := os.Stat(old); err != nil {
		t.Fatal("a version replaced just now was removed")
	}
	_ = os.Chtimes(filepath.Join(old, ".superseded"), long, long)
	if _, _, err := WriteAssets(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("a version replaced a month ago was kept")
	}
	if _, err := os.Stat(runner); err != nil {
		t.Fatal("the current version was removed")
	}
}
