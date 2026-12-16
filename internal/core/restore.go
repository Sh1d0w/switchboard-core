package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/backup"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Restoring a backup. Whatever starts it (`swbctl restore`, or the app on a new,
// empty control plane), it goes the same way: the archive is restored into a directory
// beside the data directory (<data>.restoring), checked file by file against its manifest,
// and its database is migrated and made fit to start (store.PrepareRestored). Only then is
// it swapped in: the old data directory, if any, is moved aside (never deleted).
//
// Nothing from the archive is run: paths are checked, links and devices refused, git
// hooks, alternates and config commands left out (backup.Extract).

const (
	restoringSuffix = ".restoring"
	completeMarker  = ".restore-complete" // in the staging dir: ready to swap in
	restoredMarker  = ".restored"         // in the data dir: the first start after a restore
)

// StagingDir is where a restore of dataDir is prepared.
func StagingDir(dataDir string) string { return filepath.Clean(dataDir) + restoringSuffix }

// RestoreVault is the vault key a restore is given: a .sbvk file or a bare key text (its
// keys are picked by the archive's key id), or the way to do without the key at all —
// blanking the sealed credentials, which the Owner confirms on the API.
type RestoreVault struct {
	Raw     []byte
	Discard bool
}

// RestoreArchive restores the backup read from r into the staging directory beside
// dataDir and prepares it. A backup from a newer Switchboard is refused before anything is
// written. The vault key: an archive made before vault keys left backups carries its own;
// a newer one needs the key given (vault), matched against the archive's, or a discard.
func RestoreArchive(r io.Reader, key []byte, dataDir string, vault RestoreVault) (backup.Meta, error) {
	stage := StagingDir(dataDir)
	if err := os.RemoveAll(stage); err != nil {
		return backup.Meta{}, err
	}
	if err := os.MkdirAll(filepath.Dir(stage), 0o700); err != nil {
		return backup.Meta{}, err
	}
	if err := os.Mkdir(stage, 0o700); err != nil {
		return backup.Meta{}, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(stage)
		}
	}()
	meta, err := backup.Extract(r, key, stage, func(m backup.Meta) error {
		if m.Schema > store.SchemaVersion() {
			return fmt.Errorf("this backup was made by a newer Switchboard (%s, schema %d); this one (%s) reads up to schema %d: update Switchboard first, then restore",
				m.Build, m.Schema, Build, store.SchemaVersion())
		}
		return nil
	})
	if err != nil {
		return meta, err
	}
	if err := gateVault(stage, meta, vault); err != nil {
		return meta, err
	}
	if err := prepareRestored(stage, vault); err != nil {
		return meta, err
	}
	// A restored server is a new instance: the original may still run on this Docker (a
	// test restore), and its containers carry the old id. The old id is kept in the marker,
	// for the one-time cleanup of containers left from before (AfterRestore).
	old, _ := os.ReadFile(filepath.Join(stage, "instance"))
	_ = os.Remove(filepath.Join(stage, "instance"))
	if _, err := instanceID(stage); err != nil {
		return meta, err
	}
	if err := os.WriteFile(filepath.Join(stage, completeMarker), []byte(strings.TrimSpace(string(old))+"\n"), 0o600); err != nil {
		return meta, err
	}
	ok = true
	return meta, nil
}

// gateVault checks the archive's vault key against the key the restore was given, and puts
// the key in place for prepareRestored (or leaves the database without one, for a discard,
// whose sealed credentials are blanked). Archives made before vault keys left backups carry
// their own key (or, the oldest of all, none and no sealed values): they restore without
// one. A key given for one of those must still be its key.
func gateVault(stage string, meta backup.Meta, vault RestoreVault) error {
	keyPath := filepath.Join(stage, "vault.key")
	embedded, _ := os.ReadFile(keyPath)
	if vault.Discard {
		if len(embedded) > 0 {
			_ = os.Remove(keyPath)
		}
		return nil
	}
	given := len(bytes.TrimSpace(vault.Raw)) > 0
	if meta.VaultKeyID == "" && !given {
		return nil // an older archive: its embedded key opens the database, or there's nothing sealed
	}
	if !given {
		return errors.New("this backup's vault key isn't in the archive: give the .sbvk file exported from the server (Settings → Security → Export vault key, or `swbctl vault export`), or discard the stored credentials")
	}
	keys, err := ParseVaultKeys(vault.Raw)
	if err != nil {
		return err
	}
	want := meta.VaultKeyID
	if want == "" && len(embedded) == 32 {
		want = VaultKeyID(embedded) // an older archive: its embedded key is the one
	}
	for _, k := range keys {
		if k.KeyID != want {
			continue
		}
		b, err := ParseVaultKey(k.Key)
		if err != nil {
			return err
		}
		return writeVaultKeyFile(keyPath, b)
	}
	ids := make([]string, 0, len(keys))
	for _, k := range keys {
		ids = append(ids, k.KeyID)
	}
	return fmt.Errorf("that's not the vault key this backup was made with: the backup's key is %s, the file holds %s", want, strings.Join(ids, ", "))
}

// prepareRestored opens the restored database (migrating one from an older version) and
// makes it fit to start: the vault key opens what it seals (a discard blanks it instead),
// and its devices pair again (PrepareRestored).
func prepareRestored(dir string, vault RestoreVault) error {
	if _, err := os.Stat(filepath.Join(dir, "switchboard.db")); err != nil {
		return fmt.Errorf("the backup has no database")
	}
	st, err := store.Open(filepath.Join(dir, "switchboard.db"))
	if err != nil {
		return err
	}
	defer st.Close()
	if vault.Discard {
		if err := st.DiscardSealedCredentials(); err != nil {
			return err
		}
	} else if _, err := os.Stat(filepath.Join(dir, "vault.key")); err == nil {
		k, err := store.LoadVaultKey(filepath.Join(dir, "vault.key"))
		if err != nil {
			return err
		}
		if err := st.UseVaultKey(k); err != nil {
			return err
		}
		// the key must open what the database seals: a column value (UseVaultKey checked
		// those) and a settings row — a server whose only sealed values are settings needs
		// this check to be checked at all
		if err := st.CheckSealedSetting(); err != nil {
			return err
		}
	}
	return st.PrepareRestored()
}

// SwapRestored puts a prepared restore in place of dataDir; the old one, if it holds
// anything, is moved aside and its new name returned.
func SwapRestored(dataDir string) (aside string, err error) {
	dataDir = filepath.Clean(dataDir)
	stage := StagingDir(dataDir)
	if _, err := os.Stat(filepath.Join(stage, completeMarker)); err != nil {
		return "", errors.New("no finished restore to put in place")
	}
	if ents, err := os.ReadDir(dataDir); err == nil {
		if len(ents) > 0 {
			aside = fmt.Sprintf("%s.before-restore-%s", dataDir, time.Now().Format("20060102-150405"))
			if err := os.Rename(dataDir, aside); err != nil {
				return "", fmt.Errorf("moving the old data aside: %w", err)
			}
		} else if err := os.Remove(dataDir); err != nil {
			return "", err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if err := os.Rename(stage, dataDir); err != nil {
		if aside != "" {
			_ = os.Rename(aside, dataDir)
		}
		return "", err
	}
	if err := os.Rename(filepath.Join(dataDir, completeMarker), filepath.Join(dataDir, restoredMarker)); err != nil {
		return aside, err
	}
	return aside, nil
}

// FinishPendingRestore runs when the server starts, before it opens anything: a restore
// the app prepared is swapped in, and one left unfinished is removed.
func FinishPendingRestore(dataDir string) (done bool, aside string, err error) {
	stage := StagingDir(dataDir)
	if _, err := os.Stat(stage); errors.Is(err, fs.ErrNotExist) {
		return false, "", nil
	}
	if _, err := os.Stat(filepath.Join(stage, completeMarker)); err != nil {
		return false, "", os.RemoveAll(stage) // interrupted: the server stays as it was
	}
	aside, err = SwapRestored(dataDir)
	return err == nil, aside, err
}

// LockDataDir holds a lock on the data directory while a server (or a restore) uses it,
// so a restore never swaps out the directory of a running server, and two servers never
// share one. The lock file is beside the directory (<dir>.lock), so it stays the same file
// when a restore swaps the directory.
func LockDataDir(dataDir string) (unlock func(), err error) {
	dataDir = filepath.Clean(dataDir)
	_ = os.MkdirAll(filepath.Dir(dataDir), 0o700)
	f, err := os.OpenFile(dataDir+".lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil { // a parent this user can't write: the lock goes inside (a restore there
		// can't swap the directory anyway, as that needs the parent too)
		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			return nil, err
		}
		if f, err = os.OpenFile(filepath.Join(dataDir, ".lock"), os.O_RDWR|os.O_CREATE, 0o600); err != nil {
			return nil, err
		}
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("the server is running on %s: stop it first", dataDir)
	}
	return func() { f.Close() }, nil
}

// AfterRestore runs on the first start after a restore, before Restore. The restored
// server has a new instance id, so containers of the one that was lost aren't taken for
// its own; those whose workspaces are gone (or were under this data directory) go now,
// and their chats start again from their branches.
func (e *Engine) AfterRestore() {
	marker := filepath.Join(e.cfg.DataDir, restoredMarker)
	oldID, err := os.ReadFile(marker)
	if err != nil {
		return
	}
	old := strings.TrimSpace(string(oldID))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var out string
	if len(old) == 16 {
		out, err = docker(ctx, "ps", "-aq", "--filter", "label=switchboard.host="+store.LocalMachine+"@"+old)
	}
	var stale []string
	for _, id := range strings.Fields(out) {
		if err != nil {
			break
		}
		// A container whose workspace still exists elsewhere is another control plane's
		// (the original, when this is a test restore on the same computer): left alone.
		src, ierr := docker(ctx, "inspect", "-f", `{{range .Mounts}}{{if eq .Destination "/work"}}{{.Source}}{{end}}{{end}}`, id)
		if ierr != nil {
			continue
		}
		if _, serr := os.Stat(src); src == "" || serr != nil || strings.HasPrefix(src, filepath.Clean(e.cfg.DataDir)+string(filepath.Separator)) {
			stale = append(stale, id)
		} else {
			log.Printf("restored from a backup: container %s belongs to another Switchboard (its workspace is %s): left alone", id, src)
		}
	}
	if len(stale) > 0 {
		_, _ = docker(ctx, append([]string{"rm", "-f"}, stale...)...)
		log.Printf("restored from a backup: removed %d chat containers left from before", len(stale))
	}
	log.Print("restored from a backup: chats start again from their branches; scheduled backups are paused until you resume them")
	_ = os.Remove(marker)
}

// ---------- restoring into this (empty) server, from the app ----------

// RestoreRequest is a backup to restore into this server.
type RestoreRequest struct {
	backup.S3Config
	Key                string `json:"key"`
	Name               string `json:"name"`
	VaultKey           string `json:"vault_key"`             // the .sbvk file or a bare key text
	DiscardCredentials bool   `json:"discard_credentials"` // blank the sealed credentials instead
}

// StartRestore restores a backup into this server, which must be empty (nothing set up):
// a server in use is never replaced from the API. When the restore is ready, finish is
// called to restart the server, which swaps it in as it starts.
func (e *Engine) StartRestore(req RestoreRequest, finish func()) error {
	if finish == nil {
		return errors.New("this server can't restart itself: restore with `swbctl restore` instead")
	}
	if err := e.requireEmpty(); err != nil {
		return err
	}
	key, err := backup.ParseKey(req.Key)
	if err != nil {
		return err
	}
	l, ok := backup.ParseName(req.Name)
	if !ok {
		return errors.New("pick a backup to restore")
	}
	if l.Schema > store.SchemaVersion() {
		return fmt.Errorf("this backup was made by a newer Switchboard (%s): update this server first", l.Build)
	}
	cl, err := backup.NewClient(req.S3Config)
	if err != nil {
		return err
	}
	if _, err := e.bk.start("restore", req.Name); err != nil {
		return err
	}
	started := e.goBG(func() {
		ctx := e.bgCtx
		err := func() error {
			body, size, err := cl.Get(ctx, cl.Config().Prefix+req.Name)
			if err != nil {
				return err
			}
			defer body.Close()
			e.bk.update(func(j *BackupJob) { j.Phase, j.Total = "downloading", size })
			cr := &countingReader{r: body, fn: func(n int64) { e.bk.update(func(j *BackupJob) { j.Done = n }) }}
			meta, err := RestoreArchive(cr, key, e.cfg.DataDir, RestoreVault{Raw: []byte(req.VaultKey), Discard: req.DiscardCredentials})
			if err != nil {
				return err
			}
			if err := e.requireEmpty(); err != nil { // set up meanwhile: keep what's there
				_ = os.RemoveAll(StagingDir(e.cfg.DataDir))
				return err
			}
			e.bk.update(func(j *BackupJob) {
				j.Phase = "restarting"
				j.Result = map[string]any{"projects": meta.Projects, "chats": meta.Chats, "build": meta.Build, "created": meta.Created}
			})
			log.Printf("restored backup %s (%d projects, %d chats); restarting to put it in place", req.Name, meta.Projects, meta.Chats)
			return nil
		}()
		if err != nil {
			log.Printf("restore failed: %v", err)
			e.bk.finish(err, nil)
			return
		}
		time.Sleep(1500 * time.Millisecond) // the app sees "restarting"
		finish()
	})
	if !started {
		err := errors.New("switchboard is shutting down")
		e.bk.finish(err, nil)
		return err
	}
	return nil
}

// Empty: nothing is set up on this server yet (it may be about to be restored).
func (e *Engine) Empty() bool { return e.requireEmpty() == nil }

func (e *Engine) requireEmpty() error {
	c, err := e.st.Counts()
	if err != nil {
		return err
	}
	if !c.Empty() {
		return errors.New("this server is already in use (it has projects, chats, models or machines): a backup is restored only into a new, empty Switchboard. To replace this one, stop it and run `swbctl restore -force` on it")
	}
	return nil
}

// BackupJob is the backup, check or restore under way, or the last one.
func (e *Engine) BackupJob() *BackupJob { return e.bk.snapshot() }

// ListBackupsToRestore lists the backups at a destination the user entered, on an empty
// server only (the restore path).
func (e *Engine) ListBackupsToRestore(ctx context.Context, d backup.S3Config) ([]backup.Listed, error) {
	if err := e.requireEmpty(); err != nil {
		return nil, err
	}
	return e.ListBackups(ctx, &d)
}
