package machine

import (
	"os"
	"path/filepath"
	"testing"
)

// consult_config: a consult agent's config goes in its host chat's cfg dir (the container's
// /sb/cfg/consult/<id>/oc), and goes again; ids that could reach elsewhere are refused.
func TestConsultConfig(t *testing.T) {
	a, _ := testAgent(t)
	files := map[string]string{"opencode.json": `{"model":"sb/x"}`, "AGENTS.md": "role"}
	if err := a.consultConfig("t_host", "t_consult1", files, false); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(a.DataDir, "threads", "t_host", "cfg", "consult", "t_consult1")
	if b, err := os.ReadFile(filepath.Join(dir, "oc", "opencode.json")); err != nil || string(b) != files["opencode.json"] {
		t.Fatalf("written: %q %v", b, err)
	}
	if err := a.consultConfig("t_host", "t_consult1", nil, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("not removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(a.DataDir, "threads", "t_host", "cfg", "consult")); err != nil {
		t.Errorf("the consult dir went too: %v", err)
	}
	for _, ids := range [][2]string{{"t_host", "../x"}, {"../../etc", "t_c"}, {"t_host", ""}} {
		if err := a.consultConfig(ids[0], ids[1], files, false); err == nil {
			t.Errorf("%v was taken", ids)
		}
	}
}
