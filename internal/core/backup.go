package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/backup"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Backups of the control plane (docs/disaster-recovery.md). Off until the user sets them
// up (a destination that passed a test, and a recovery key they saved); then daily at an
// hour they choose, keeping the newest N, plus "back up now".
//
// What a backup holds, and why (everything else is rebuilt or is a chat's scratch space):
//
//	switchboard.db  projects, chats and transcripts, artifacts, settings, providers and
//	                keys, Git connections, schedules, machines (their token hashes), usage,
//	                inbox — a consistent copy (VACUUM INTO), taken while the server runs
//	                (the vault key that opens its sealed credentials is not in the archive:
//	                export it beside the backup, Settings → Security → Export vault key)
//	machine-id      the identity chats see as /etc/machine-id (tools license against it)
//	instance        this control plane's id (labels its containers)
//	blobs/          attachments and media
//	projects/<id>/memory   each project's memory and its git history
//	projects/<id>/skills   the project's skills and their git history
//	projects/<id>/repos    the shared repositories: every chat's published branch
//	                (sb/<chat>, sb/main), and the only copy of repositories without a URL
//
// Left out: threads/ (chat workspaces and homes: scratch; committed work is in repos/),
// projects/<id>/upstream (re-cloned from the Git host), projects/<id>/stage (push staging),
// projects/<id>/removed (mirrors of repositories that left the project: kept out like the
// copies they came from), build/, registry/ and images (rebuilt from each project's
// bootstrap), assets/ (written at start), tmp/, update/, and damaged repository copies set
// aside.

// BackupRun is one backup's outcome.
type BackupRun struct {
	At      int64   `json:"at"` // ms
	Name    string  `json:"name,omitempty"`
	Size    int64   `json:"size,omitempty"`
	Files   int     `json:"files,omitempty"`
	Seconds float64 `json:"seconds,omitempty"`
	Error   string  `json:"error,omitempty"`
	// Skipped: shared repositories that couldn't be copied (agents write them; one left
	// unreadable mustn't stop every backup), each with why
	Skipped []string `json:"skipped,omitempty"`
}

// BackupStatus is what happened last (kept in the database).
type BackupStatus struct {
	LastSuccess *BackupRun `json:"last_success,omitempty"`
	LastFailure *BackupRun `json:"last_failure,omitempty"`
	LastAttempt int64      `json:"last_attempt,omitempty"`
}

// BackupJob is the backup, check or restore under way (or the last one).
type BackupJob struct {
	Kind     string         `json:"kind"`  // backup | verify | restore
	Phase    string         `json:"phase"` // preparing | uploading | downloading | checking | finishing | restarting | done | failed
	Name     string         `json:"name,omitempty"`
	Done     int64          `json:"done"`
	Total    int64          `json:"total"`
	Started  int64          `json:"started"`
	Finished int64          `json:"finished,omitempty"`
	Error    string         `json:"error,omitempty"`
	Result   map[string]any `json:"result,omitempty"`
}

type backupState struct {
	mu  sync.Mutex
	job *BackupJob
}

const (
	defaultKeep = 14
	defaultHour = 3
	staleAfter  = 48 * time.Hour
)

func (b *backupState) start(kind, name string) (*BackupJob, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.job != nil && b.job.Finished == 0 {
		return nil, fmt.Errorf("a %s is already under way", map[string]string{"backup": "backup", "verify": "check", "restore": "restore", "rotate": "vault key rotation"}[b.job.Kind])
	}
	b.job = &BackupJob{Kind: kind, Name: name, Phase: "preparing", Started: time.Now().UnixMilli()}
	return b.job, nil
}

func (b *backupState) update(fn func(j *BackupJob)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.job != nil {
		fn(b.job)
	}
}

func (b *backupState) snapshot() *BackupJob {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.job == nil {
		return nil
	}
	j := *b.job
	return &j
}

func (b *backupState) finish(err error, result map[string]any) {
	b.update(func(j *BackupJob) {
		j.Finished = time.Now().UnixMilli()
		j.Result = result
		if err != nil {
			j.Phase, j.Error = "failed", err.Error()
		} else {
			j.Phase = "done"
		}
	})
}

// ---------- settings ----------

// BackupSettings is what the app sees of the settings: never the secret or the key.
type BackupSettings struct {
	Configured bool   `json:"configured"` // a destination is saved
	Enabled    bool   `json:"enabled"`
	Endpoint   string `json:"endpoint,omitempty"`
	Region     string `json:"region,omitempty"`
	Bucket     string `json:"bucket,omitempty"`
	Prefix     string `json:"prefix,omitempty"`
	AccessKey  string `json:"access_key,omitempty"`
	PathStyle  bool   `json:"path_style"`
	Daily      bool   `json:"daily"`
	Hour       int    `json:"hour"`
	Keep       int    `json:"keep"`
	Paused     bool   `json:"paused"`
	KeyID      string `json:"key_id,omitempty"` // a fingerprint of the key, to tell keys apart
	KeySaved   bool   `json:"key_saved"`        // the setup was finished (else it's under way)
}

// BackupView is the settings, what happened last, the job under way and a warning.
type BackupView struct {
	Settings BackupSettings `json:"settings"`
	Status   BackupStatus   `json:"status"`
	Job      *BackupJob     `json:"job,omitempty"`
	Next     int64          `json:"next,omitempty"` // the next scheduled backup (ms)
	Warning  string         `json:"warning,omitempty"`
	Empty    bool           `json:"empty"` // nothing set up on this server: it can be restored into
	Schema   int            `json:"schema"`
	Build    string         `json:"build"`
}

func s3Of(c *store.BackupConfig) backup.S3Config {
	return backup.S3Config{Endpoint: c.Endpoint, Region: c.Region, Bucket: c.Bucket, Prefix: c.Prefix, AccessKey: c.AccessKey, SecretKey: c.SecretKey, PathStyle: c.PathStyle}
}

func (e *Engine) backupStatus() BackupStatus {
	var s BackupStatus
	_ = json.Unmarshal([]byte(e.st.Setting("backup_status")), &s)
	return s
}

func (e *Engine) saveBackupStatus(s BackupStatus) {
	b, _ := json.Marshal(s)
	_ = e.st.SetSetting("backup_status", string(b))
}

// Backups returns the backup settings and state.
func (e *Engine) Backups() (*BackupView, error) {
	c, err := e.st.BackupConfig()
	if err != nil {
		return nil, err
	}
	counts, err := e.st.Counts()
	if err != nil {
		return nil, err
	}
	v := &BackupView{Status: e.backupStatus(), Job: e.bk.snapshot(), Empty: counts.Empty(), Schema: store.SchemaVersion(), Build: Build}
	if c == nil {
		v.Settings = BackupSettings{Daily: true, Hour: defaultHour, Keep: defaultKeep, Region: "us-east-1"}
		return v, nil
	}
	v.Settings = BackupSettings{Configured: true, Enabled: c.Enabled, Endpoint: c.Endpoint, Region: c.Region, Bucket: c.Bucket, Prefix: c.Prefix,
		AccessKey: c.AccessKey, PathStyle: c.PathStyle, Daily: c.Daily, Hour: c.Hour, Keep: c.Keep, Paused: c.Paused, KeySaved: c.KeySaved}
	v.Settings.KeyID = keyIDOf(c.Key)
	if c.Enabled && c.Daily && !c.Paused {
		v.Next = nextBackup(c, v.Status, time.Now()).UnixMilli()
	}
	v.Warning = backupWarning(c, v.Status, time.Now())
	return v, nil
}

// backupWarning: something the user should know about backups that are on, or "".
func backupWarning(c *store.BackupConfig, s BackupStatus, now time.Time) string {
	if c == nil || !c.Enabled {
		return "" // off: nothing to warn about
	}
	if c.Paused {
		return "Backups are paused: this server was restored from a backup. Resume them when you're sure it's the one to keep."
	}
	if s.LastFailure != nil && (s.LastSuccess == nil || s.LastFailure.At > s.LastSuccess.At) {
		return "The last backup failed: " + s.LastFailure.Error
	}
	if s.LastSuccess != nil && len(s.LastSuccess.Skipped) > 0 {
		return fmt.Sprintf("The last backup left out %d shared repositories it couldn't copy: %s", len(s.LastSuccess.Skipped), strings.Join(s.LastSuccess.Skipped, "; "))
	}
	since := c.Since
	if s.LastSuccess != nil {
		since = s.LastSuccess.At
	}
	if since > 0 && now.Sub(time.UnixMilli(since)) > staleAfter {
		if s.LastSuccess == nil {
			return "No backup has been made yet."
		}
		return fmt.Sprintf("The last backup is %d days old.", int(now.Sub(time.UnixMilli(since)).Hours()/24))
	}
	return ""
}

// BackupRequest sets up or changes e.bk.
type BackupRequest struct {
	backup.S3Config
	Daily      *bool  `json:"daily"`
	Hour       *int   `json:"hour"`
	Keep       *int   `json:"keep"`
	CurrentKey string `json:"current_key"` // needed to change a destination that has a key
	Key        string `json:"key"`         // a key of the user's own to use (otherwise one is made)
}

var ErrKeyRequired = errors.New("changing where backups go needs the current backup key")

// SetBackupDestination saves where backups go after testing it. Until the setup is
// finished (the user saved the key and turned backups on) it makes a new recovery key and
// returns it: the only time it is shown. After that, changing the destination needs the
// key: whoever can reach the server must not be able to send its backups (all its
// secrets) somewhere else. Backups stay off until EnableBackups.
func (e *Engine) SetBackupDestination(ctx context.Context, req BackupRequest) (newKey string, err error) {
	cur, err := e.st.BackupConfig()
	if err != nil {
		return "", err
	}
	dest := req.S3Config
	if cur != nil && dest.SecretKey == "" && sameDestination(cur, dest) {
		dest.SecretKey = cur.SecretKey // the secret isn't sent back to the app; unchanged
	}
	if err := dest.Normalize(); err != nil {
		return "", err
	}
	if cur != nil && cur.KeySaved && !sameDestination(cur, dest) && !e.backupKeyMatches(cur, req.CurrentKey) {
		return "", ErrKeyRequired
	}
	cl, err := backup.NewClient(dest)
	if err != nil {
		return "", err
	}
	tctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := cl.Test(tctx); err != nil {
		return "", fmt.Errorf("the storage didn't pass the test: %w", err)
	}
	c := &store.BackupConfig{Daily: true, Hour: defaultHour, Keep: defaultKeep}
	if cur != nil {
		*c = *cur
	}
	c.Endpoint, c.Region, c.Bucket, c.Prefix, c.AccessKey, c.SecretKey, c.PathStyle =
		dest.Endpoint, dest.Region, dest.Bucket, dest.Prefix, dest.AccessKey, dest.SecretKey, dest.PathStyle
	applySchedule(c, req)
	if !c.KeySaved { // (a setup left unfinished gets a new key: the old one was never kept)
		k := backup.NewKey()
		if req.Key != "" {
			if k, err = backup.ParseKey(req.Key); err != nil {
				return "", err
			}
		}
		c.Key = backup.FormatKey(k)
		newKey = c.Key
		c.Enabled = false // on once the user says the key is saved
	}
	c.Since = time.Now().UnixMilli()
	if err := e.st.PutBackupConfig(c); err != nil {
		return "", err
	}
	where := dest.Where()
	log.Printf("backups: destination set to %s", where)
	e.Emit("", "", "backup_config", map[string]string{"change": "destination", "where": where}, false)
	return newKey, nil
}

// KeyIDOf is a key's public fingerprint ("" for no key).
func KeyIDOf(text string) string { return keyIDOf(text) }

func keyIDOf(text string) string {
	k, err := backup.ParseKey(text)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", backup.KeyID(k)[:4])
}

func sameDestination(c *store.BackupConfig, d backup.S3Config) bool {
	n := d
	n.SecretKey = "x"
	_ = n.Normalize()
	return n.Endpoint == c.Endpoint && n.Region == c.Region && n.Bucket == c.Bucket && n.Prefix == c.Prefix && n.AccessKey == c.AccessKey && n.PathStyle == c.PathStyle
}

func applySchedule(c *store.BackupConfig, req BackupRequest) {
	if req.Daily != nil {
		c.Daily = *req.Daily
	}
	if req.Hour != nil && *req.Hour >= 0 && *req.Hour <= 23 {
		c.Hour = *req.Hour
	}
	if req.Keep != nil {
		c.Keep = min(max(*req.Keep, 1), 1000)
	}
}

func (e *Engine) backupKeyMatches(c *store.BackupConfig, text string) bool {
	want, err1 := backup.ParseKey(c.Key)
	got, err2 := backup.ParseKey(text)
	return err1 == nil && err2 == nil && backup.Equal(want, got)
}

// SetBackupSchedule changes when backups run and how many are kept (no key needed: it
// can't send them anywhere new).
func (e *Engine) SetBackupSchedule(req BackupRequest) error {
	c, err := e.st.BackupConfig()
	if err != nil {
		return err
	}
	if c == nil {
		return errors.New("set up backups first")
	}
	applySchedule(c, req)
	return e.st.PutBackupConfig(c)
}

// EnableBackups turns backups on (the user saved the key) or off. Off keeps the
// destination, its key and the backups already stored. Finishing the setup names the key
// the user saw (keyID, from SetBackupDestination's answer), so a setup someone else
// restarted meanwhile isn't turned on with a key the user never saw.
func (e *Engine) EnableBackups(on bool, keyID string) error {
	c, err := e.st.BackupConfig()
	if err != nil {
		return err
	}
	if c == nil {
		return errors.New("set up backups first")
	}
	if on && c.Key == "" {
		return errors.New("set up backups first")
	}
	if on && !c.KeySaved && keyID != keyIDOf(c.Key) {
		return errors.New("the backup settings changed since this key was shown: set backups up again")
	}
	c.Enabled = on
	c.KeySaved = c.KeySaved || on
	c.Paused = false
	if err := e.st.PutBackupConfig(c); err != nil {
		return err
	}
	change := "off"
	if on {
		change = "on"
	}
	log.Printf("backups: turned %s (%s)", change, s3Of(c).Where())
	e.Emit("", "", "backup_config", map[string]string{"change": change, "where": s3Of(c).Where()}, false)
	return nil
}

// ForgetBackups removes the destination and the key (backups already stored stay in the
// bucket). It needs the key, or anyone could then point backups elsewhere; a lost key is
// reset on the server itself (swbctl backup-reset).
func (e *Engine) ForgetBackups(currentKey string) error {
	c, err := e.st.BackupConfig()
	if err != nil || c == nil {
		return err
	}
	if c.KeySaved && !e.backupKeyMatches(c, currentKey) {
		return errors.New("forgetting the backup settings needs the current backup key")
	}
	log.Printf("backups: settings removed")
	e.Emit("", "", "backup_config", map[string]string{"change": "forgotten"}, false)
	return e.st.PutBackupConfig(nil)
}

// TestBackupDestination checks a destination without saving it. Without a secret it uses
// the saved one, but only for the saved destination.
func (e *Engine) TestBackupDestination(ctx context.Context, d backup.S3Config) error {
	if d.SecretKey == "" {
		if c, err := e.st.BackupConfig(); err == nil && c != nil && sameDestination(c, d) {
			d.SecretKey = c.SecretKey
		}
	}
	cl, err := backup.NewClient(d)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	return cl.Test(ctx)
}

// ---------- making a backup ----------

// BackupNow starts a backup in the background. Only when backups are on.
func (e *Engine) BackupNow() error {
	c, err := e.st.BackupConfig()
	if err != nil {
		return err
	}
	if c == nil || !c.Enabled {
		return errors.New("backups are off: set them up in Settings → Backups first")
	}
	if c.Paused {
		return errors.New("backups are paused since this server was restored: resume them first (Settings → Backups)")
	}
	job, err := e.bk.start("backup", "")
	if err != nil {
		return err
	}
	if !e.goBG(func() { e.runBackup(e.bgCtx, c, job) }) {
		err := errors.New("switchboard is shutting down")
		e.bk.finish(err, nil)
		return err
	}
	return nil
}

func (e *Engine) runBackup(ctx context.Context, c *store.BackupConfig, job *BackupJob) {
	start := time.Now()
	st := e.backupStatus()
	st.LastAttempt = start.UnixMilli()
	e.saveBackupStatus(st)
	run, err := e.uploadBackup(ctx, c)
	st = e.backupStatus()
	if err != nil {
		log.Printf("backup failed: %v", err)
		st.LastFailure = &BackupRun{At: time.Now().UnixMilli(), Error: err.Error()}
		e.saveBackupStatus(st)
		e.bk.finish(err, nil)
		e.Emit("", "", "backup", map[string]any{"ok": false, "error": err.Error()}, true)
		return
	}
	run.Seconds = time.Since(start).Seconds()
	st.LastSuccess = run
	e.saveBackupStatus(st)
	log.Printf("backup %s: %d files, %d bytes in %.1fs", run.Name, run.Files, run.Size, run.Seconds)
	if len(run.Skipped) > 0 {
		log.Printf("backup %s left out: %s", run.Name, strings.Join(run.Skipped, "; "))
	}
	e.bk.finish(nil, map[string]any{"name": run.Name, "size": run.Size, "files": run.Files, "seconds": run.Seconds, "skipped": run.Skipped})
	e.Emit("", "", "backup", map[string]any{"ok": true, "name": run.Name}, true)
}

func (e *Engine) uploadBackup(ctx context.Context, c *store.BackupConfig) (*BackupRun, error) {
	key, err := backup.ParseKey(c.Key)
	if err != nil {
		return nil, fmt.Errorf("the backup key in the settings is damaged: %v", err)
	}
	cl, err := backup.NewClient(s3Of(c))
	if err != nil {
		return nil, err
	}
	now := time.Now()
	name := backup.ObjectName(now, store.SchemaVersion(), Build)
	pr, pw := io.Pipe()
	var res BackupContents
	done := make(chan error, 1)
	go func() {
		r, err := e.WriteBackup(ctx, pw, key, now, func(phase string, d, t int64) {
			e.bk.update(func(j *BackupJob) { j.Phase, j.Done, j.Total, j.Name = phase, d, t, name })
		})
		res = r
		pw.CloseWithError(err)
		done <- err
	}()
	size, err := cl.Put(ctx, cl.Config().Prefix+name, pr, nil)
	pr.CloseWithError(errors.New("upload stopped"))
	werr := <-done
	if err != nil { // (when the writer failed, this is its error)
		return nil, err
	}
	if werr != nil {
		return nil, werr
	}
	e.bk.update(func(j *BackupJob) { j.Phase = "finishing" })
	// retention, only after a backup is safely stored, only of our own backups
	objs, err := cl.List(ctx, cl.Config().Prefix)
	if err != nil {
		log.Printf("backup retention: %v", err)
	} else {
		for _, old := range backup.Expired(backup.Backups(objs, cl.Config().Prefix), c.Keep) {
			if old.Name == name {
				continue
			}
			if err := cl.Delete(ctx, cl.Config().Prefix+old.Name); err != nil {
				log.Printf("backup retention: removing %s: %v", old.Name, err)
			}
		}
	}
	return &BackupRun{At: time.Now().UnixMilli(), Name: name, Size: size, Files: res.Files, Skipped: res.Skipped}, nil
}

// BackupContents is what a backup holds: how many files, and the shared repositories it
// had to leave out.
type BackupContents struct {
	Files   int
	Skipped []string
}

// WriteBackup writes a backup of this control plane to w, encrypted with key. progress
// (may be nil) hears the phase and bytes so far.
func (e *Engine) WriteBackup(ctx context.Context, w io.Writer, key []byte, created time.Time, progress func(phase string, done, total int64)) (res BackupContents, err error) {
	if progress == nil {
		progress = func(string, int64, int64) {}
	}
	progress("preparing", 0, 0)
	stage, err := os.MkdirTemp(e.spoolDir(), "backup-")
	if err != nil {
		return res, err
	}
	defer os.RemoveAll(stage)
	if err := os.Chmod(stage, 0o700); err != nil {
		return res, err
	}
	// the database first: files are taken after it, so they're at least as new as what it
	// refers to
	if err := e.st.SnapshotTo(filepath.Join(stage, "switchboard.db")); err != nil {
		return res, fmt.Errorf("copying the database: %w", err)
	}
	projects, err := e.st.Projects()
	if err != nil {
		return res, err
	}
	counts, _ := e.st.Counts()
	for _, p := range projects {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		skipped, err := e.snapshotProject(p.ID, filepath.Join(stage, "projects", p.ID))
		if err != nil {
			return res, err
		}
		res.Skipped = append(res.Skipped, skipped...)
	}
	// the list of what goes in, to know the total
	type item struct {
		rel, path string
	}
	var items []item
	var total int64
	add := func(rel, path string) {
		if fi, err := os.Lstat(path); err == nil && fi.Mode().IsRegular() {
			items = append(items, item{rel, path})
			total += fi.Size()
		}
	}
	add("switchboard.db", filepath.Join(stage, "switchboard.db"))
	// (vault.key stays out: the credentials it opens are only as safe as the archive that
	// carries it. backup.json says so, with the key's fingerprint for the restore to match.)
	for _, f := range []string{"machine-id", "instance"} {
		add(f, filepath.Join(e.cfg.DataDir, f))
	}
	_ = filepath.WalkDir(filepath.Join(stage, "projects"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			rel, _ := filepath.Rel(stage, p)
			add(filepath.ToSlash(rel), p)
		}
		return nil
	})
	blobDir := filepath.Join(e.cfg.DataDir, "blobs")
	if ents, err := os.ReadDir(blobDir); err == nil {
		for _, d := range ents {
			if ValidSHA(d.Name()) && len(d.Name()) == 64 {
				add("blobs/"+d.Name(), filepath.Join(blobDir, d.Name()))
			}
		}
	}
	hostname, _ := os.Hostname()
	aw, err := backup.NewWriter(w, key, backup.Meta{Created: created.UTC(), Build: Build, Schema: store.SchemaVersion(), Hostname: hostname,
		Projects: counts.Projects, Chats: counts.Chats,
		VaultKey: "external", VaultKeyID: e.VaultKeyID()})
	if err != nil {
		return res, err
	}
	var done int64
	progress("uploading", 0, total)
	for _, it := range items {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		f, err := os.Open(it.path)
		if errors.Is(err, fs.ErrNotExist) && strings.HasPrefix(it.rel, "blobs/") {
			continue // deleted meanwhile (its chat was)
		}
		if err != nil {
			return res, err
		}
		fi, err := f.Stat()
		if err != nil {
			f.Close()
			return res, err
		}
		err = aw.Add(it.rel, f, fi.Size(), fi.ModTime())
		f.Close()
		if err != nil {
			return res, err
		}
		done += fi.Size()
		progress("uploading", done, total)
	}
	if len(aw.Short) > 0 {
		log.Printf("backup: %d files changed while being read (kept as they were): %s", len(aw.Short), strings.Join(aw.Short[:min(5, len(aw.Short))], ", "))
	}
	res.Files, _ = aw.Files()
	return res, aw.Close()
}

var mirrorNameRe = lazyRegexp(`^([A-Za-z0-9._-]{1,64})\.git$`)

// snapshotProject copies a project's memory and skills (each under its lock) and shared
// repositories into dst, without running git in them. A shared repository that can't be
// copied (agents write them) is left out and named in skipped; the backup goes on.
func (e *Engine) snapshotProject(id, dst string) (skipped []string, err error) {
	for _, d := range []string{"memory", "skills"} { // host-only git work trees
		src := filepath.Join(e.projectDir(id), d)
		if !exists(src) {
			continue
		}
		l := e.lock(d + ":" + id)
		l.Lock()
		err := backup.SnapshotTree(src, filepath.Join(dst, d))
		l.Unlock()
		if err != nil {
			return nil, fmt.Errorf("project %s: %s: %w", id, d, err)
		}
	}
	repos, err := os.OpenRoot(e.reposDir(id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer repos.Close()
	ents, err := repos.FS().(fs.ReadDirFS).ReadDir(".")
	if err != nil {
		return nil, err
	}
	names := []string{}
	for _, d := range ents {
		if m := mirrorNameRe.FindStringSubmatch(d.Name()); m != nil && d.IsDir() {
			names = append(names, m[1])
		}
	}
	slices.Sort(names)
	for _, name := range names {
		l := e.lock("mirror:" + id + "/" + name) // a machine's branch being taken in
		l.Lock()
		err := backup.SnapshotRepoIn(repos, name+".git", filepath.Join(dst, "repos", name+".git"))
		l.Unlock()
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue // (the repository left the project between the listing and the lock: its mirror was moved aside, repocleanup.go)
			}
			skipped = append(skipped, fmt.Sprintf("project %s, %s: %v", id, name, err))
		}
	}
	return skipped, nil
}

// ---------- schedule ----------

// nextBackup is when the next scheduled backup is due: the latest daily slot not yet
// backed up (now, if it passed), retried hourly after a failure.
func nextBackup(c *store.BackupConfig, s BackupStatus, now time.Time) time.Time {
	slot := time.Date(now.Year(), now.Month(), now.Day(), c.Hour, 0, 0, 0, now.Location())
	if slot.After(now) {
		slot = slot.AddDate(0, 0, -1)
	}
	if s.LastSuccess != nil && time.UnixMilli(s.LastSuccess.At).After(slot) {
		return slot.AddDate(0, 0, 1)
	}
	if last := time.UnixMilli(s.LastAttempt); s.LastAttempt > 0 && last.After(slot) {
		return last.Add(time.Hour)
	}
	return now
}

// backupDue: backups are on, daily and not paused, and the next one is due.
func backupDue(c *store.BackupConfig, s BackupStatus, now time.Time) bool {
	return c != nil && c.Enabled && c.Daily && !c.Paused && !nextBackup(c, s, now).After(now)
}

var backupTick = time.Minute // how often the schedule is looked at (tests shorten it)

// RunBackups runs scheduled backups until ctx ends. It never does anything while backups
// are off.
func (e *Engine) RunBackups(ctx context.Context) {
	tick := time.NewTicker(backupTick)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		c, err := e.st.BackupConfig()
		if err != nil || !backupDue(c, e.backupStatus(), time.Now()) {
			continue
		}
		job, err := e.bk.start("backup", "")
		if err != nil {
			continue // one is under way
		}
		e.runBackup(ctx, c, job)
	}
}

// ---------- listing and checking ----------

// ListBackups lists the backups at the saved destination, or at d when given (restoring).
func (e *Engine) ListBackups(ctx context.Context, d *backup.S3Config) ([]backup.Listed, error) {
	if d == nil {
		c, err := e.st.BackupConfig()
		if err != nil {
			return nil, err
		}
		if c == nil {
			return nil, errors.New("backups aren't set up")
		}
		s := s3Of(c)
		d = &s
	}
	cl, err := backup.NewClient(*d)
	if err != nil {
		return nil, err
	}
	objs, err := cl.List(ctx, cl.Config().Prefix)
	if err != nil {
		return nil, err
	}
	out := backup.Backups(objs, cl.Config().Prefix)
	if out == nil {
		out = []backup.Listed{}
	}
	return out, nil
}

// VerifyBackup starts checking a stored backup in the background: it downloads it,
// decrypts it and checks every file against its manifest, restoring nothing.
func (e *Engine) VerifyBackup(name string) error {
	if _, ok := backup.ParseName(name); !ok {
		return errors.New("not a backup's name")
	}
	c, err := e.st.BackupConfig()
	if err != nil {
		return err
	}
	if c == nil {
		return errors.New("backups aren't set up")
	}
	key, err := backup.ParseKey(c.Key)
	if err != nil {
		return err
	}
	if _, err := e.bk.start("verify", name); err != nil {
		return err
	}
	if !e.goBG(func() {
		meta, man, err := e.verify(e.bgCtx, s3Of(c), name, key)
		var res map[string]any
		if err == nil {
			res = map[string]any{"files": len(man.Files), "bytes": man.Bytes, "build": meta.Build, "schema": meta.Schema, "created": meta.Created,
				"projects": meta.Projects, "chats": meta.Chats}
			log.Printf("backup %s checked: %d files", name, len(man.Files))
		}
		e.bk.finish(err, res)
	}) {
		err := errors.New("switchboard is shutting down")
		e.bk.finish(err, nil)
		return err
	}
	return nil
}

func (e *Engine) verify(ctx context.Context, d backup.S3Config, name string, key []byte) (backup.Meta, *backup.Manifest, error) {
	cl, err := backup.NewClient(d)
	if err != nil {
		return backup.Meta{}, nil, err
	}
	body, size, err := cl.Get(ctx, cl.Config().Prefix+name)
	if err != nil {
		return backup.Meta{}, nil, err
	}
	defer body.Close()
	e.bk.update(func(j *BackupJob) { j.Phase, j.Total = "checking", size })
	return backup.Read(&countingReader{r: body, fn: func(n int64) { e.bk.update(func(j *BackupJob) { j.Done = n }) }}, key, nil, nil)
}

// countingReader reports how much was read (at most every 256 KiB).
type countingReader struct {
	r    io.Reader
	n    int64
	last int64
	fn   func(int64)
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	if c.n-c.last >= 256<<10 || err != nil {
		c.last = c.n
		c.fn(c.n)
	}
	return n, err
}
