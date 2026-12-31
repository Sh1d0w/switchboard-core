package machine

import (
	"archive/tar"
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// A machine's copy of a project's skills follows the control plane's tar, in place (it is
// mounted into running chats): files and scripts arrive, a removed skill goes.
func TestSyncSkills(t *testing.T) {
	files := map[string]int64{"polish/SKILL.md": 0o644, "polish/scripts/run": 0o755, "polish/reference/a.md": 0o644}
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/machine/v1/p/p0123456789/skills" || r.Header.Get("Authorization") != "Bearer sbm_x" {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for name, mode := range files {
			_ = tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: 2, Typeflag: tar.TypeReg})
			_, _ = tw.Write([]byte("hi"))
		}
		_ = tw.Close()
		_, _ = w.Write(buf.Bytes())
	}))
	defer cp.Close()
	a := &Agent{Server: cp.URL, Token: "sbm_x", client: cp.Client(), DataDir: t.TempDir(), RunDir: t.TempDir()}
	dir := a.skillsDir("p0123456789")
	if err := os.MkdirAll(filepath.Join(dir, "gone"), 0o755); err != nil {
		t.Fatal(err)
	}
	inode := func() os.FileInfo { fi, _ := os.Stat(dir); return fi }
	before := inode()
	if err := a.syncSkills(t.Context(), "p0123456789"); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(dir, "polish", "scripts", "run")); err != nil || fi.Mode()&0o111 == 0 {
		t.Errorf("script: %v %v", fi, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "gone")); !os.IsNotExist(err) {
		t.Error("a removed skill stayed")
	}
	if !os.SameFile(before, inode()) {
		t.Error("the folder itself was replaced (a running chat's mount would go stale)")
	}
	if err := a.syncSkills(t.Context(), "../x"); err == nil {
		t.Error("bad project id accepted")
	}
}
