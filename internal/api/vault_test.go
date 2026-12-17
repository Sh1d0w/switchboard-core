package api

import (
	"fmt"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// newVaultTestAPI is a test server whose store seals with a vault key (the plain test engine
// runs without one, and the vault routes need it).
func newVaultTestAPI(t *testing.T) (*core.Engine, http.Handler) {
	t.Helper()
	e, h := newTestAPIEngine(t)
	k, err := store.LoadVaultKey(filepath.Join(e.DataDir(), "vault.key"))
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Store().UseVaultKey(k); err != nil {
		t.Fatal(err)
	}
	return e, h
}

// hasAudit: the audit log holds a row with this target and outcome.
func hasAudit(t *testing.T, st *store.Store, target, outcome string) bool {
	t.Helper()
	rows, err := st.AuthAudit(100)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Action == "vault" && r.Target == target && r.Outcome == outcome {
			return true
		}
	}
	return false
}

// POST /vault/export prepares the file but doesn't count as an export kept; POST
// /vault/export/ack with the file's key_id and created does, only for the last export prepared
// under the key in use (409 export_stale otherwise), and a bad body is a 400.
func TestVaultExportAckRoute(t *testing.T) {
	e, h := newVaultTestAPI(t)
	code, f := do(t, h, "POST", "/api/v1/vault/export", "", "{}")
	if code != 200 {
		t.Fatalf("export: %d %v", code, f)
	}
	keyID, _ := f["key_id"].(string)
	created, _ := f["created"].(float64)
	if keyID == "" || created <= 0 {
		t.Fatalf("the export carries no key_id or created: %v", f)
	}
	if code, st := do(t, h, "GET", "/api/v1/vault", "", ""); code != 200 || st["exported_at"] != float64(0) {
		t.Fatalf("a prepared export counted as kept: %d %v", code, st)
	}
	for _, bad := range []string{`{`, `{"key_id":"` + keyID + `"}`, `{"created":1}`, `{"key_id":"` + keyID + `","created":"soon"}`} {
		if code, out := do(t, h, "POST", "/api/v1/vault/export/ack", "", bad); code != http.StatusBadRequest {
			t.Errorf("ack %s: %d %v, want 400", bad, code, out)
		}
	}
	stale := fmt.Sprintf(`{"key_id":%q,"created":%d}`, keyID, int64(created)-1)
	code, out := do(t, h, "POST", "/api/v1/vault/export/ack", "", stale)
	if code != http.StatusConflict || out["error"] != "export_stale" || out["detail"] == "" || out["detail"] == nil {
		t.Fatalf("an ack of another export: %d %v, want 409 export_stale with a detail", code, out)
	}
	if !hasAudit(t, e.Store(), "export_ack", "refused (stale)") {
		t.Error("the refused ack has no audit row")
	}
	good := fmt.Sprintf(`{"key_id":%q,"created":%d}`, keyID, int64(created))
	code, st := do(t, h, "POST", "/api/v1/vault/export/ack", "", good)
	if code != 200 || st["key_id"] != keyID || st["exported_at"] == float64(0) || st["exported_stale"] != false {
		t.Fatalf("the ack: %d %v, want the vault status with exported_at set", code, st)
	}
	if !hasAudit(t, e.Store(), "export_ack", "ok") {
		t.Error("the ack has no audit row")
	}
	// a rotation since: the file no longer covers the key in use
	if _, err := e.RotateVaultKey(); err != nil {
		t.Fatal(err)
	}
	if code, out := do(t, h, "POST", "/api/v1/vault/export/ack", "", good); code != http.StatusConflict || out["error"] != "export_stale" {
		t.Fatalf("an ack after a rotation: %d %v, want 409 export_stale", code, out)
	}
	if code, st := do(t, h, "GET", "/api/v1/vault", "", ""); code != 200 || st["exported_stale"] != true {
		t.Fatalf("the status after the rotation: %d %v, want exported_stale", code, st)
	}
}
