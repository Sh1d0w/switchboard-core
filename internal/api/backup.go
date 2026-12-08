package api

import (
	"net/http"

	"github.com/Sh1d0w/switchboard-core/internal/backup"
	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// Backups (Settings → Backups) and restoring into a new server (the app's first screen).
// Credentials and the key are sent once and stay on the server: no answer carries them,
// except the new key, once, when backups are set up.
func (a *API) backupRoutes(h func(string, func(http.ResponseWriter, *http.Request) error)) {
	h("GET /api/v1/backup", func(w http.ResponseWriter, r *http.Request) error {
		v, err := a.e.Backups()
		if err != nil {
			return err
		}
		writeJSON(w, 200, v)
		return nil
	})
	// Where backups go: tested before it's saved. Changing a destination that has a key
	// needs current_key. Answers with the new key the first time (shown once).
	h("PUT /api/v1/backup/destination", func(w http.ResponseWriter, r *http.Request) error {
		var req core.BackupRequest
		if err := decode(r, &req); err != nil {
			return err
		}
		key, err := a.e.SetBackupDestination(r.Context(), req)
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"ok": true, "key": key, "key_id": core.KeyIDOf(key)})
		return nil
	})
	h("PUT /api/v1/backup/schedule", func(w http.ResponseWriter, r *http.Request) error {
		var req core.BackupRequest
		if err := decode(r, &req); err != nil {
			return err
		}
		return ok(w, a.e.SetBackupSchedule(req))
	})
	// on: the user saved the key (or resumes after a restore); off keeps the destination
	h("POST /api/v1/backup/enable", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			On    bool   `json:"on"`
			KeyID string `json:"key_id"` // finishing the setup: the key the user saw
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		return ok(w, a.e.EnableBackups(req.On, req.KeyID))
	})
	h("POST /api/v1/backup/forget", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			CurrentKey string `json:"current_key"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		return ok(w, a.e.ForgetBackups(req.CurrentKey))
	})
	h("POST /api/v1/backup/test", func(w http.ResponseWriter, r *http.Request) error {
		var req backup.S3Config
		if err := decode(r, &req); err != nil {
			return err
		}
		return ok(w, a.e.TestBackupDestination(r.Context(), req))
	})
	h("POST /api/v1/backup/run", func(w http.ResponseWriter, r *http.Request) error {
		return ok(w, a.e.BackupNow())
	})
	h("GET /api/v1/backup/list", func(w http.ResponseWriter, r *http.Request) error {
		ls, err := a.e.ListBackups(r.Context(), nil)
		if err != nil {
			return err
		}
		writeJSON(w, 200, ls)
		return nil
	})
	h("POST /api/v1/backup/verify", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Name string `json:"name"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		return ok(w, a.e.VerifyBackup(req.Name))
	})

	// Restoring: only into a server with nothing set up yet.
	h("POST /api/v1/restore/list", func(w http.ResponseWriter, r *http.Request) error {
		var req backup.S3Config
		if err := decode(r, &req); err != nil {
			return err
		}
		ls, err := a.e.ListBackupsToRestore(r.Context(), req)
		if err != nil {
			return err
		}
		writeJSON(w, 200, ls)
		return nil
	})
	h("POST /api/v1/restore", func(w http.ResponseWriter, r *http.Request) error {
		var req core.RestoreRequest
		if err := decode(r, &req); err != nil {
			return err
		}
		return ok(w, a.e.StartRestore(req, a.up.restart))
	})
	h("GET /api/v1/restore", func(w http.ResponseWriter, r *http.Request) error {
		writeJSON(w, 200, map[string]any{"job": a.e.BackupJob()})
		return nil
	})
}
