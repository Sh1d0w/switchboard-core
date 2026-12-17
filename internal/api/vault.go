package api

import (
	"errors"
	"net/http"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// The vault key: its metadata, its hand-made .sbvk export and its rotation. The key texts
// leave the server only through the export, confirmed and no-store; everything else here is
// metadata (docs/site/concepts/security-model.md).
func (a *API) vaultRoutes(h func(string, func(http.ResponseWriter, *http.Request) error)) {
	h("GET /api/v1/vault", func(w http.ResponseWriter, r *http.Request) error {
		writeJSON(w, 200, a.e.VaultStatus())
		return nil
	})
	// The export: the .sbvk file, keys included, once — confirmed, never stored in a cache
	// or a log, and audited here. The client writes it offline, then acknowledges it
	// (export/ack): only that counts as an export kept.
	h("POST /api/v1/vault/export", func(w http.ResponseWriter, r *http.Request) error {
		f, err := a.e.VaultExport()
		if err != nil {
			return err
		}
		a.st.LogAuthAudit(deviceID(r), "vault", "export", "ok", clientIP(r))
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Disposition", `attachment; filename="switchboard-vault-`+f.Instance+`-`+time.Now().UTC().Format("20060102")+`.sbvk"`)
		writeJSON(w, 200, f)
		return nil
	})
	// The acknowledgement: the client wrote the export's file and synced it to disk, so the
	// export counts (exported_at). Only the last export prepared, under the key still in use:
	// anything else is export_stale (409), and nothing is recorded. No confirm: it hands out
	// nothing, and the export it names was confirmed.
	h("POST /api/v1/vault/export/ack", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			KeyID   string `json:"key_id"`
			Created int64  `json:"created"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		st, err := a.e.VaultExportAck(req.KeyID, req.Created)
		if errors.Is(err, core.ErrVaultExportStale) {
			a.st.LogAuthAudit(deviceID(r), "vault", "export_ack", "refused (stale)", clientIP(r))
			writeJSON(w, http.StatusConflict, map[string]string{"error": "export_stale", "detail": err.Error()})
			return nil
		}
		if err != nil {
			return err
		}
		a.st.LogAuthAudit(deviceID(r), "vault", "export_ack", "ok", clientIP(r))
		writeJSON(w, 200, st)
		return nil
	})
	// The rotation: a new key, everything re-sealed under it, the old key kept for the
	// archives it still opens. Runs in the backup job's slot (a backup never overlaps it);
	// export the new file afterwards.
	h("POST /api/v1/vault/rotate", func(w http.ResponseWriter, r *http.Request) error {
		keyID, err := a.e.RotateVaultKey()
		if err != nil {
			return err
		}
		a.st.LogAuthAudit(deviceID(r), "vault", "rotate", "ok", clientIP(r))
		writeJSON(w, 200, map[string]any{"ok": true, "key_id": keyID})
		return nil
	})
}
