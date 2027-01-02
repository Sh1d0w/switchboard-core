package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
)

// Backups: where they go and with which key (sealed with the vault key, like other
// credentials), what happened last, a consistent copy of the database to put in one, and
// what a restored database needs before it runs.

// BackupConfig is the backup destination, key and schedule.
type BackupConfig struct {
	Endpoint  string `json:"endpoint"`
	Region    string `json:"region"`
	Bucket    string `json:"bucket"`
	Prefix    string `json:"prefix"`
	AccessKey string `json:"access_key"`
	SecretKey string `json:"secret_key"`
	PathStyle bool   `json:"path_style"`
	Key       string `json:"key"` // the recovery key, as text (sbk1-…)
	// KeySaved: the user said they saved the key (when turning backups on the first time).
	// From then on, changing the destination or forgetting the settings needs the key.
	KeySaved bool `json:"key_saved"`

	// Enabled: the user finished the setup (destination tested, key saved) and backups are
	// on. Off by default; nothing is ever uploaded while it's false.
	Enabled bool  `json:"enabled"`
	Daily   bool  `json:"daily"`  // back up every day at Hour (this server's local time)
	Hour    int   `json:"hour"`   // 0–23
	Keep    int   `json:"keep"`   // how many backups to keep
	Paused  bool  `json:"paused"` // restored from a backup: no scheduled backups until the user resumes
	Since   int64 `json:"since"`  // when the destination was last set (ms)
}

const backupKey = "backup"

// BackupConfig returns the backup settings, or nil when backups aren't set up.
func (s *Store) BackupConfig() (*BackupConfig, error) {
	raw := s.Setting(backupKey)
	if raw == "" {
		return nil, nil
	}
	plain, err := s.unseal("settings."+backupKey, raw)
	if err != nil {
		return nil, err
	}
	var c BackupConfig
	if err := json.Unmarshal([]byte(plain), &c); err != nil {
		return nil, fmt.Errorf("backup settings: %w", err)
	}
	return &c, nil
}

// PutBackupConfig saves the backup settings (nil turns backups off).
func (s *Store) PutBackupConfig(c *BackupConfig) error {
	defer s.credentialsChanged() // (its access keys and recovery key)
	if c == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		_, err := s.db.Exec(`DELETE FROM settings WHERE key=?`, backupKey)
		return err
	}
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	// the seal happens under the store's lock, in the same hold as the write: a rotation
	// in between would leave the settings sealed under the retired key, which nothing
	// reads again. (SetSetting takes the lock itself, so the write is inlined here.)
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = s.db.Exec(`INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		backupKey, s.seal("settings."+backupKey, string(b)))
	return err
}

// SnapshotTo writes a consistent copy of the database to path (which must not exist),
// while the server runs on. The ChatGPT plan's tokens and the Grok plan's key aren't in it (dropPlanTokens).
func (s *Store) SnapshotTo(path string) error {
	if _, err := os.Stat(path); err == nil {
		return errors.New("snapshot: the file exists")
	}
	if _, err := s.db.Exec(`VACUUM INTO ?`, path); err != nil {
		return err
	}
	return dropPlanTokens(path)
}

// Counts are how many of each thing the database holds (a new, empty control plane has
// none of them).
type Counts struct {
	Projects, Chats, Providers, Connections, Machines int
}

func (s *Store) Counts() (Counts, error) {
	var c Counts
	err := s.db.QueryRow(`SELECT (SELECT COUNT(*) FROM projects), (SELECT COUNT(*) FROM threads), (SELECT COUNT(*) FROM providers),
		(SELECT COUNT(*) FROM connections), (SELECT COUNT(*) FROM machines WHERE id != ?)`, LocalMachine).
		Scan(&c.Projects, &c.Chats, &c.Providers, &c.Connections, &c.Machines)
	return c, err
}

// Empty: nothing set up yet (a control plane that may be restored into).
func (c Counts) Empty() bool {
	return c.Projects == 0 && c.Chats == 0 && c.Providers == 0 && c.Connections == 0 && c.Machines == 0
}

// PrepareRestored makes a restored database fit to start: nothing a chat was doing when
// the backup was taken survives (its container, workspace, home and agent session aren't
// in a backup), so chats come back stopped, their agent sessions forgotten, messages being
// handed over queued again, push permissions ended, and approvals bound to commits staged
// for pushing (not in a backup) denied. Scheduled backups and automations wait until the
// user resumes them, so a test restore never prunes the backups of the server it came from
// or runs its automations a second time.
func (s *Store) PrepareRestored() error {
	if err := s.stopRestored(); err != nil {
		return fmt.Errorf("preparing the restored database: %w", err)
	}
	// the restored server's devices pair again (revoked ones can't resurrect) and its
	// bootstrap secret is minted anew at the next start; a rotation marker from before the
	// backup is stale (the half-finished key file isn't in a backup)
	if err := s.ResetAuthState(); err != nil {
		return fmt.Errorf("preparing the restored database: %w", err)
	}
	if _, err := s.db.Exec(`DELETE FROM settings WHERE key=?`, VaultRotatingKey); err != nil {
		return err
	}
	c, err := s.BackupConfig()
	if err != nil || c == nil {
		return err
	}
	c.Paused = true
	return s.PutBackupConfig(c)
}

func (s *Store) stopRestored() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE threads SET status='stopped' WHERE status IN ('running','starting')`, nil},
		{`UPDATE threads SET session_id='' WHERE session_id != ''`, nil},
		// a workspace kept for unsaved work on this computer isn't in a backup
		{`UPDATE threads SET disk='freed' WHERE disk='kept' AND machine_id IN ('', ?)`, []any{LocalMachine}},
		{`UPDATE mailbox SET delivered=0 WHERE delivered=?`, []any{mailInFlight}},
		{`DELETE FROM grants`, nil},
		{`DELETE FROM grant_mail`, nil},
		{`DELETE FROM grant_base`, nil},
		// a restored copy wakes no chat by itself (the server it came from may still run them)
		{`DELETE FROM timers`, nil},
		// (the outcome: settled, so a start's reconcile of answered proposals —
		// reconcileBootstrapApprovals — leaves these alone: the restore declined them)
		{`UPDATE inbox SET answer='deny', answered=?, outcome='declined' WHERE answered=0 AND kind='approval'`, []any{now()}},
		// automations wait until the user switches them back on (the server the backup came
		// from may still run them), and the user is told; runs that were going are over (the
		// note's body is Switchboard's own words: no blob ids to record, uploads.go)
		{`INSERT OR REPLACE INTO inbox(id,project_id,thread_id,kind,body,created) SELECT 'ib_restored_' || project_id, project_id, '', 'automation',
			json_object('action','automations_paused','name','','count',COUNT(*),
				'error','Restored from a backup: this project''s automations are paused. Switch them back on when this is the server to keep.'), ?
			FROM schedules WHERE enabled=1 GROUP BY project_id`, []any{now()}},
		{`UPDATE schedules SET enabled=0 WHERE enabled=1`, nil},
		{`UPDATE automation_runs SET status='stopped', ended=?, error='the server was restored from a backup' WHERE status IN ('starting','running','needs_you')`, []any{now()}},
		// a restore's builds aren't the ones that ran (buildattempts.go)
		{`UPDATE build_attempts SET status='interrupted', ended=?, error='the server was restored from a backup' WHERE status='running'`, []any{now()}},
		// a backup holds refresh tokens that may have been rotated since: sign in again
		{`UPDATE mcp_servers SET status='needs_auth', status_detail='Restored from a backup: sign in again' WHERE auth='oauth' AND status!='new'`, nil},
	} {
		if _, err := tx.Exec(q.sql, q.args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}
