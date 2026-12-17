package api

import (
	"fmt"
	"net/http"
	"path/filepath"
	"testing"
	"time"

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

// GET /vault lists the retired keys (metadata only); POST /vault/retired-keys/forget forgets
// them by id or all: the key in use is a 400, an unknown id a 404 (nothing forgotten), a
// rotation unresolved a 409 "rotation in progress", and a bad body a 400.
func TestVaultForgetRetiredKeysRoute(t *testing.T) {
	e, h := newVaultTestAPI(t)
	code, st := do(t, h, "GET", "/api/v1/vault", "", "")
	if rk, ok := st["retired_keys"].([]any); code != 200 || !ok || len(rk) != 0 {
		t.Fatalf("retired_keys before a rotation: %d %v, want []", code, st)
	}
	first := e.VaultKeyID()
	for i := 0; i < 2; i++ {
		if _, err := e.RotateVaultKey(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond) // (the retired keys are listed by when they were kept)
	}
	code, st = do(t, h, "GET", "/api/v1/vault", "", "")
	rk, _ := st["retired_keys"].([]any)
	if code != 200 || len(rk) != 2 || st["old_keys"] != float64(2) {
		t.Fatalf("the status after two rotations: %d %v", code, st)
	}
	k0, _ := rk[0].(map[string]any)
	if k0["key_id"] != first || k0["created"] == nil || len(k0) != 2 {
		t.Fatalf("a retired key's metadata: %v, want key_id and created only", k0)
	}
	forget := "/api/v1/vault/retired-keys/forget"
	for _, bad := range []string{`{`, `{}`, `{"all":false}`, `{"key_ids":[]}`, `{"key_ids":["` + first + `"],"all":true}`, `{"key_ids":"` + first + `"}`} {
		if code, out := do(t, h, "POST", forget, "", bad); code != http.StatusBadRequest {
			t.Errorf("forget %s: %d %v, want 400", bad, code, out)
		}
	}
	if code, out := do(t, h, "POST", forget, "", `{"key_ids":["`+e.VaultKeyID()+`"]}`); code != http.StatusBadRequest {
		t.Errorf("forget the key in use: %d %v, want 400", code, out)
	}
	if code, out := do(t, h, "POST", forget, "", `{"key_ids":["`+first+`","0123456789abcdef"]}`); code != http.StatusNotFound {
		t.Errorf("forget an unknown id: %d %v, want 404", code, out)
	}
	if err := e.Store().SetSetting(store.VaultRotatingKey, "deadbeefdeadbeef"); err != nil {
		t.Fatal(err)
	}
	if code, out := do(t, h, "POST", forget, "", `{"all":true}`); code != http.StatusConflict || out["error"] != "rotation in progress" || out["detail"] == nil {
		t.Errorf("forget during a rotation: %d %v, want 409 rotation in progress", code, out)
	}
	if err := e.Store().DeleteSettings(store.VaultRotatingKey); err != nil {
		t.Fatal(err)
	}
	if n := e.VaultStatus().OldKeys; n != 2 {
		t.Fatalf("a refused forget forgot keys: %d left", n)
	}
	code, out := do(t, h, "POST", forget, "", `{"key_ids":["`+first+`"]}`)
	left, _ := out["retired_keys"].([]any)
	if code != 200 || out["ok"] != true || out["forgotten"] != float64(1) || len(left) != 1 {
		t.Fatalf("forget one: %d %v", code, out)
	}
	if !hasAudit(t, e.Store(), "forget_retired_keys", "ok (1 forgotten: "+first+")") {
		t.Error("the forget has no audit row")
	}
	code, out = do(t, h, "POST", forget, "", `{"all":true}`)
	left, ok := out["retired_keys"].([]any)
	if code != 200 || out["forgotten"] != float64(1) || !ok || len(left) != 0 {
		t.Fatalf("forget all: %d %v, want forgotten 1 and retired_keys []", code, out)
	}
}

// The forget is confirmed: an Owner device without a confirm token is refused 409
// confirm_required, and nothing is forgotten.
func TestVaultForgetNeedsConfirm(t *testing.T) {
	e, h, secret := newAuthTestAPI(t, "")
	k, err := store.LoadVaultKey(filepath.Join(e.DataDir(), "vault.key"))
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Store().UseVaultKey(k); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RotateVaultKey(); err != nil {
		t.Fatal(err)
	}
	owner := claimOwner(t, e, h, secret)
	code, out := do(t, h, "POST", "/api/v1/vault/retired-keys/forget", owner, `{"all":true}`)
	if code != http.StatusConflict || out["error"] != "confirm_required" {
		t.Fatalf("an unconfirmed forget: %d %v, want 409 confirm_required", code, out)
	}
	if n := e.VaultStatus().OldKeys; n != 1 {
		t.Fatalf("an unconfirmed forget forgot keys: %d left", n)
	}
	// the acknowledgement needs no confirm: an Owner device's ack of no export is just stale
	code, out = do(t, h, "POST", "/api/v1/vault/export/ack", owner, `{"key_id":"`+e.VaultKeyID()+`","created":1}`)
	if code != http.StatusConflict || out["error"] != "export_stale" {
		t.Fatalf("an Owner's ack: %d %v, want 409 export_stale (no confirm asked)", code, out)
	}
}
