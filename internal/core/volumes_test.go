package core

import (
	"slices"
	"testing"
)

func TestBindArgsBySubpath(t *testing.T) {
	t.Cleanup(func() { subpathVolumes.Store(nil) })
	args := []string{"run", "-v", "/vols/data/_data/t/work:/work", "-v", "/vols/data/_data:/all:ro", "-v", "/vols/data/_data2/x:/x", "-v", "cache:/c",
		"-v", "/vols/data/_data/a,b:/a,b:ro", "img", "tool", "-v", "/vols/data/_data/x"}
	if got, err := bindArgs(args); err != nil || !slices.Equal(got, args) {
		t.Errorf("by path: %q, %v", got, err)
	}
	subpathVolumes.Store(&map[string]string{"/vols/data/_data": "sb-data"})
	want := []string{"run", "--mount", "type=volume,src=sb-data,dst=/work,volume-subpath=t/work", "--mount", "type=volume,src=sb-data,dst=/all,readonly",
		"-v", "/vols/data/_data2/x:/x", "-v", "cache:/c",
		"--mount", `type=volume,src=sb-data,"dst=/a,b","volume-subpath=a,b",readonly`, "img", "tool", "-v", "/vols/data/_data/x"}
	if got, err := bindArgs(args); err != nil || !slices.Equal(got, want) {
		t.Errorf("by subpath: %q, %v", got, err)
	}
	if got, err := bindArgs([]string{"-v", "/vols/data/_data/t:/work:z"}); err == nil {
		t.Errorf("a mode it doesn't know: %q", got)
	}
}
