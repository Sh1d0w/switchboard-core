package core

import (
	"slices"
	"testing"
)

func TestBindArgsBySubpath(t *testing.T) {
	t.Cleanup(func() { subpathVolumes.Store(nil) })
	args := []string{"run", "-v", "/vols/data/_data/t/work:/work", "-v", "/vols/data/_data:/all:ro", "-v", "/vols/data/_data2/x:/x", "-v", "cache:/c", "img", "-c", "echo"}
	if got := bindArgs(args); !slices.Equal(got, args) {
		t.Errorf("by path: %q", got)
	}
	subpathVolumes.Store(&map[string]string{"/vols/data/_data": "sb-data"})
	want := []string{"run", "--mount", "type=volume,src=sb-data,dst=/work,volume-subpath=t/work", "--mount", "type=volume,src=sb-data,dst=/all,readonly",
		"-v", "/vols/data/_data2/x:/x", "-v", "cache:/c", "img", "-c", "echo"}
	if got := bindArgs(args); !slices.Equal(got, want) {
		t.Errorf("by subpath: %q", got)
	}
}
