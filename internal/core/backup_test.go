package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/backup"
	"github.com/Sh1d0w/switchboard-core/internal/backup/s3test"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// plane is a control plane as swbctl serve sets one up: a data dir with switchboard.db and
// vault.key.
func plane(t *testing.T, dir string) (*Engine, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(dir, "switchboard.db"))
	if err != nil {
		t.Fatal(err)
	}
	k, err := store.LoadVaultKey(filepath.Join(dir, "vault.key"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UseVaultKey(k); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	images, _ := filepath.Abs("../../images")
	run, _ := os.MkdirTemp("", "sbt")
	t.Cleanup(func() { os.RemoveAll(run) })
	e, err := New(Config{DataDir: dir, RunDir: run, ImagesDir: images, UID: os.Getuid(), GID: os.Getgid()}, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close) // (before the store closes and the directories go)
	return e, st
}

func hostGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

type populated struct {
	project, chat, helper, token, blob, artifact string
	refs                                         string // the mirror's refs
	memLog, skillLog                             string
}

// populate fills a control plane with one of everything.
func populate(t *testing.T, e *Engine, st *store.Store) populated {
	t.Helper()
	var p populated
	prov, err := st.CreateProvider("rtx", "openai-compatible", "http://localhost:8000/v1", "provider-secret-key")
	if err != nil {
		t.Fatal(err)
	}
	_ = st.SyncModels(prov.ID, []string{"m1"}, nil)
	pr := &store.Project{Name: "demo", Env: map[string]string{"A": "1"}, DefaultModel: prov.ID + "/m1"}
	if err := st.CreateProject(pr); err != nil {
		t.Fatal(err)
	}
	p.project = pr.ID
	_ = st.PutSecret(pr.ID, "TOKEN", "hunter2-project-secret", "chat")
	_ = st.PutConnection(&store.Connection{Kind: "gitlab", Name: "GitLab", BaseURL: "https://gitlab.com", Account: "me", Secret: json.RawMessage(`{"token":"glpat-secret"}`)})
	nightly := &store.Automation{ProjectID: pr.ID, Name: "nightly", Cron: "0 3 * * *", TZ: "UTC", Task: "run the tests", Mode: "helper", Notify: "attention", After: "archive", CreatedBy: "user", Enabled: true}
	_ = st.CreateAutomation(nightly)
	_ = st.AddRun(&store.AutomationRun{AutomationID: nightly.ID, ProjectID: pr.ID, Trigger: "schedule", Status: "done", Ended: 1})
	_, tok, err := st.CreateMachine("gpu-box", []string{"gpu"}, 2)
	if err != nil {
		t.Fatal(err)
	}
	p.token = tok
	chat := &store.Thread{ProjectID: pr.ID, Kind: "orchestrator", Title: "Main", ModelID: prov.ID + "/m1", Status: "running", Branch: "sb/main", SessionID: "ses_1"}
	if err := st.CreateThread(chat); err != nil {
		t.Fatal(err)
	}
	p.chat = chat.ID
	helper := &store.Thread{ProjectID: pr.ID, ParentID: chat.ID, Kind: "sub", Title: "Helper", Status: "idle", Branch: "sb/" + "helper1"}
	if err := st.CreateThread(helper); err != nil {
		t.Fatal(err)
	}
	p.helper = helper.ID
	for i := range 5 {
		e.Emit(pr.ID, chat.ID, "message", map[string]string{"text": fmt.Sprintf("hello %d", i)}, false)
	}
	a := &store.Artifact{ProjectID: pr.ID, ThreadID: chat.ID, Kind: "plan", Title: "Plan", Content: "# Plan\n1. backups", Author: "agent"}
	if err := st.CreateArtifact(a); err != nil {
		t.Fatal(err)
	}
	p.artifact = a.ID
	_ = st.AddUsage(store.Usage{ProjectID: pr.ID, ThreadID: chat.ID, ModelID: prov.ID + "/m1", Input: 1000, Output: 200})
	_ = st.PutMail(&store.Mail{ThreadID: chat.ID, FromThread: "user", Kind: "user", Body: "in flight"})
	if got, _ := st.TakeMail(chat.ID, 10, true); len(got) != 1 {
		t.Fatal("mail not taken")
	}
	_ = st.PutInbox(&store.InboxItem{ProjectID: pr.ID, ThreadID: chat.ID, Kind: "approval", Body: `{"action":"push","key":"k"}`})
	// a blob
	data := []byte("attachment bytes")
	sha := fmt.Sprintf("%x", sha256Sum(data))
	_ = os.WriteFile(e.BlobPath(sha), data, 0o600)
	_ = st.PutBlob(&store.Blob{SHA: sha, Mime: "text/plain", Size: int64(len(data)), Name: "a.txt", ProjectID: pr.ID})
	p.blob = sha
	// memory, with history
	if err := e.MemoryWrite(pr.ID, chat.ID, "MEMORY.md", "# Project memory\n\n## Rules\n- table-driven tests\n", "remember"); err != nil {
		t.Fatal(err)
	}
	if err := e.MemoryWrite(pr.ID, "", "notes/arch.md", "# Architecture\n", "note"); err != nil {
		t.Fatal(err)
	}
	p.memLog = hostGit(t, e.memoryDir(pr.ID), "log", "--format=%H %s")
	if _, err := e.SaveSkill(pr.ID, "", Skill{Name: "release", Description: "Release a version", Body: "Run the tests, then tag the release."}, "add release"); err != nil {
		t.Fatal(err)
	}
	p.skillLog = hostGit(t, filepath.Join(e.projectDir(pr.ID), "skills"), "log", "--format=%H %s")
	// the shared repository with the chats' branches, and a planted hook
	if err := e.ensureMirrors(t.Context(), pr); err != nil {
		t.Fatal(err)
	}
	m := e.mirrorPath(pr.ID, ProjectRepos(pr)[0].Name)
	work := t.TempDir()
	hostGit(t, work, "clone", "-q", m, "w")
	w := filepath.Join(work, "w")
	for _, br := range []string{"sb/main", "sb/helper1"} {
		hostGit(t, w, "checkout", "-q", "-B", br, "origin/main")
		_ = os.WriteFile(filepath.Join(w, strings.ReplaceAll(br, "/", "-")+".txt"), []byte(br), 0o644)
		hostGit(t, w, "add", "-A")
		hostGit(t, w, "commit", "-q", "-m", "work on "+br)
		hostGit(t, w, "push", "-q", "origin", br)
	}
	_ = os.WriteFile(filepath.Join(m, "hooks", "post-update"), []byte("#!/bin/sh\ntouch /tmp/sb-pwned\n"), 0o755)
	p.refs = hostGit(t, m, "for-each-ref", "--format=%(refname) %(objectname)")
	// backups set up and on
	if err := st.PutBackupConfig(&store.BackupConfig{Endpoint: "http://127.0.0.1:1", Bucket: "bkt", AccessKey: "a", SecretKey: "s3-secret", Key: backup.FormatKey(backup.NewKey()), Enabled: true, KeySaved: true, Daily: true, Keep: 14}); err != nil {
		t.Fatal(err)
	}
	return p
}

func sha256Sum(b []byte) []byte {
	s := sha256.Sum256(b)
	return s[:]
}

// A full backup → restore round trip: everything comes back equal, ready to run.
func TestBackupRestoreRoundTrip(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	src := t.TempDir()
	e, st := plane(t, src)
	p := populate(t, e, st)
	if _, err := HostIdentity(src); err != nil { // made when a chat first starts
		t.Fatal(err)
	}
	// the image registry: rebuilt from the bootstrap scripts, never backed up
	if err := writeAtomic(filepath.Join(src, "registry", "blobs", "sha256", strings.Repeat("a", 64)), []byte("layer")); err != nil {
		t.Fatal(err)
	}
	key := backup.NewKey()
	var buf bytes.Buffer
	res, err := e.WriteBackup(context.Background(), &buf, key, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Files < 10 || len(res.Skipped) != 0 {
		t.Fatalf("%+v", res)
	}
	if bytes.Contains(buf.Bytes(), []byte("hunter2")) || bytes.Contains(buf.Bytes(), []byte("table-driven")) {
		t.Fatal("the backup isn't encrypted")
	}

	dst := filepath.Join(t.TempDir(), "restored")
	// the backup carries no vault key: the restore is given the server's export
	vf, err := e.VaultExport()
	if err != nil {
		t.Fatal(err)
	}
	meta, err := RestoreArchive(bytes.NewReader(buf.Bytes()), key, dst, RestoreVault{Raw: []byte(vf.Keys[0].Key)})
	if err != nil {
		t.Fatal(err)
	}
	if meta.VaultKey != "external" || meta.VaultKeyID == "" {
		t.Fatalf("the backup doesn't say the vault key is external: %+v", meta)
	}
	if meta.Projects != 1 || meta.Chats != 2 || meta.Schema != store.SchemaVersion() {
		t.Fatalf("meta %+v", meta)
	}
	if aside, err := SwapRestored(dst); err != nil || aside != "" {
		t.Fatalf("swap: %q %v", aside, err)
	}
	e2, st2 := plane(t, dst)

	// database: everything, secrets included
	provs, _ := st2.Providers()
	if len(provs) != 1 {
		t.Fatal("providers")
	}
	if pv, _ := st2.Provider(provs[0].ID); pv.APIKey != "provider-secret-key" {
		t.Fatal("provider key")
	}
	if secs, _ := st2.Secrets(p.project); len(secs) != 1 || secs[0].Value != "hunter2-project-secret" {
		t.Fatal("project secret")
	}
	if cs, _ := st2.Connections(); len(cs) != 1 {
		t.Fatal("connections")
	} else if c, _ := st2.Connection(cs[0].ID); !strings.Contains(string(c.Secret), "glpat-secret") {
		t.Fatal("connection secret")
	}
	// automations and their run history come back, the automations paused (a test restore
	// mustn't run them twice), with a notice in the inbox
	if ss, _ := st2.Automations(p.project); len(ss) != 1 || ss[0].Task != "run the tests" || ss[0].Enabled {
		t.Fatalf("automations %+v", ss)
	} else if runs, _ := st2.Runs(ss[0].ID, 0); len(runs) != 1 || runs[0].Status != "done" {
		t.Fatalf("automation runs %+v", runs)
	}
	notice := false
	its, _ := st2.Inbox(true)
	for _, it := range its {
		notice = notice || (it.Kind == "automation" && strings.Contains(it.Body, "automations_paused"))
	}
	if !notice {
		t.Fatal("no notice that automations were paused")
	}
	if m, _, err := st2.MachineByToken(p.token); err != nil || m.Name != "gpu-box" {
		t.Fatalf("machine token: %v", err) // machines reconnect with their tokens
	}
	evs, _ := st2.Events(p.project, p.chat, 0, 100)
	if n := countType(evs, "message"); n != 5 {
		t.Fatalf("transcript: %d messages", n)
	}
	if a, err := st2.Artifact(p.artifact, 0); err != nil || a.Content != "# Plan\n1. backups" {
		t.Fatal("artifact")
	}
	if u, _ := st2.UsageSince(0); len(u) != 1 || u[0].Input != 1000 {
		t.Fatalf("usage %+v", u)
	}
	if b, err := os.ReadFile(e2.BlobPath(p.blob)); err != nil || string(b) != "attachment bytes" {
		t.Fatal("blob")
	}
	// chats: stopped, sessions forgotten, mail queued again, approvals denied
	chat, _ := st2.Thread(p.chat)
	if chat.Status != "stopped" || chat.SessionID != "" || chat.Branch != "sb/main" {
		t.Fatalf("chat %+v", chat)
	}
	if n, _ := st2.PendingMail(p.chat); n != 1 {
		t.Fatal("mail")
	}
	if items, _ := st2.Inbox(true); len(items) != 1 || items[0].Kind != "automation" { // (the paused automations' notice)
		t.Fatalf("pending approval survived: %+v", items)
	}
	// backups: same destination and key, paused
	c, _ := st2.BackupConfig()
	if c == nil || c.SecretKey != "s3-secret" || !c.Enabled || !c.Paused || !c.KeySaved {
		t.Fatalf("backup config %+v", c)
	}
	// memory: files and history; the engine writes it again
	if got, _ := e2.MemoryRead(p.project, "MEMORY.md"); !strings.Contains(got, "table-driven") {
		t.Fatal("memory")
	}
	if got := hostGit(t, e2.memoryDir(p.project), "log", "--format=%H %s"); got != p.memLog {
		t.Fatalf("memory history\n%s\nwant\n%s", got, p.memLog)
	}
	hostGit(t, e2.memoryDir(p.project), "fsck", "--no-progress")
	if err := e2.MemoryWrite(p.project, "", "notes/after.md", "after restore\n", "after"); err != nil {
		t.Fatal(err)
	}
	// the shared repository: every branch, sb/main included, at the same commits; no hooks
	pr, _ := st2.Project(p.project)
	m := e2.mirrorPath(p.project, ProjectRepos(pr)[0].Name)
	if got := hostGit(t, m, "for-each-ref", "--format=%(refname) %(objectname)"); got != p.refs {
		t.Fatalf("refs\n%s\nwant\n%s", got, p.refs)
	}
	hostGit(t, m, "fsck", "--no-progress", "--strict")
	if _, err := os.Stat(filepath.Join(m, "hooks")); err == nil {
		t.Fatal("hooks restored")
	}
	for _, f := range []string{"machine-id", "vault.key"} {
		a, _ := os.ReadFile(filepath.Join(src, f))
		b, _ := os.ReadFile(filepath.Join(dst, f))
		if len(a) == 0 || !bytes.Equal(a, b) {
			t.Fatalf("%s differs", f)
		}
	}
	// a new instance (the original may still run on this Docker); the old one is noted for
	// the first start's cleanup
	oldInst, _ := os.ReadFile(filepath.Join(src, "instance"))
	newInst, _ := os.ReadFile(filepath.Join(dst, "instance"))
	marker, _ := os.ReadFile(filepath.Join(dst, restoredMarker))
	if len(strings.TrimSpace(string(newInst))) != 16 || bytes.Equal(oldInst, newInst) || strings.TrimSpace(string(marker)) != strings.TrimSpace(string(oldInst)) {
		t.Fatalf("instance: old %q new %q marker %q", oldInst, newInst, marker)
	}
	if e2.instance == e.instance {
		t.Fatal("the restored engine kept the old instance")
	}
	// skills, with their history
	if sk, err := e2.Skill(p.project, "release", ""); err != nil || !strings.Contains(sk.Body, "tag the release") {
		t.Fatalf("skill: %v", err)
	}
	if got := hostGit(t, filepath.Join(e2.projectDir(p.project), "skills"), "log", "--format=%H %s"); got != p.skillLog {
		t.Fatalf("skills history\n%s\nwant\n%s", got, p.skillLog)
	}
	hostGit(t, filepath.Join(e2.projectDir(p.project), "skills"), "fsck", "--no-progress")
	for _, f := range []string{"threads", "tmp/x", "projects/" + p.project + "/upstream", "registry"} {
		if _, err := os.Stat(filepath.Join(dst, f)); err == nil && f != "threads" {
			t.Fatalf("%s restored", f)
		}
	}
}

func countType(evs []store.Event, typ string) int {
	n := 0
	for _, e := range evs {
		if e.Type == typ {
			n++
		}
	}
	return n
}

// A backup from an older Switchboard (an older schema) is migrated when restored; one from
// a newer one is refused.
func TestRestoreSchemaVersions(t *testing.T) {
	old := t.TempDir()
	st, err := store.Open(filepath.Join(old, "switchboard.db"))
	if err != nil {
		t.Fatal(err)
	}
	_ = st.CreateThread(&store.Thread{ID: "t_1", ProjectID: "p", Kind: "chat", Status: "running"})
	st.Close()
	// make it as an older version left it: without the last migrations' columns
	db, err := sql.Open("sqlite", filepath.Join(old, "switchboard.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`ALTER TABLE threads DROP COLUMN archived`, `ALTER TABLE usage DROP COLUMN cost`, `PRAGMA user_version = 3`} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	db.Close()
	raw, _ := os.ReadFile(filepath.Join(old, "switchboard.db"))
	key := backup.NewKey()
	mk := func(schema int) []byte {
		var buf bytes.Buffer
		w, _ := backup.NewWriter(&buf, key, backup.Meta{Created: time.Now(), Build: "old", Schema: schema})
		_ = w.AddBytes("switchboard.db", raw, time.Now())
		_ = w.Close()
		return buf.Bytes()
	}
	dst := filepath.Join(t.TempDir(), "d")
	if _, err := RestoreArchive(bytes.NewReader(mk(3)), key, dst, RestoreVault{Discard: true}); err != nil {
		t.Fatal(err)
	}
	st2, err := store.Open(filepath.Join(StagingDir(dst), "switchboard.db"))
	if err != nil {
		t.Fatal(err)
	}
	th, err := st2.Thread("t_1")
	st2.Close()
	if err != nil || th.Status != "stopped" {
		t.Fatalf("migrated thread: %+v %v", th, err)
	}
	db, _ = sql.Open("sqlite", filepath.Join(StagingDir(dst), "switchboard.db"))
	var v int
	_ = db.QueryRow(`PRAGMA user_version`).Scan(&v)
	db.Close()
	if v != store.SchemaVersion() {
		t.Fatalf("user_version %d", v)
	}

	dst2 := filepath.Join(t.TempDir(), "d")
	_, err = RestoreArchive(bytes.NewReader(mk(store.SchemaVersion()+1)), key, dst2, RestoreVault{Discard: true})
	if err == nil || !strings.Contains(err.Error(), "newer Switchboard") {
		t.Fatalf("newer schema: %v", err)
	}
	if _, err := os.Stat(StagingDir(dst2)); err == nil {
		t.Fatal("a refused restore left files")
	}
	// a database that says it's newer (whatever the archive says) is refused too
	db, _ = sql.Open("sqlite", filepath.Join(old, "switchboard.db"))
	_, _ = db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, store.SchemaVersion()+5))
	db.Close()
	raw, _ = os.ReadFile(filepath.Join(old, "switchboard.db"))
	if _, err := RestoreArchive(bytes.NewReader(mk(1)), key, filepath.Join(t.TempDir(), "d"), RestoreVault{Discard: true}); err == nil || !strings.Contains(err.Error(), "newer") {
		t.Fatalf("newer database: %v", err)
	}
}

// Swapping a restore in moves what was there aside, never deletes it; an interrupted
// restore is dropped at start.
func TestSwapRestored(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(root, "switchboard")
	_ = os.MkdirAll(data, 0o700)
	_ = os.WriteFile(filepath.Join(data, "old"), []byte("x"), 0o600)
	_ = os.MkdirAll(StagingDir(data), 0o700)
	if done, _, err := FinishPendingRestore(data); done || err != nil {
		t.Fatal("an unfinished restore was swapped in")
	}
	if _, err := os.Stat(StagingDir(data)); err == nil {
		t.Fatal("unfinished restore left")
	}
	_ = os.MkdirAll(StagingDir(data), 0o700)
	_ = os.WriteFile(filepath.Join(StagingDir(data), "new"), []byte("y"), 0o600)
	_ = os.WriteFile(filepath.Join(StagingDir(data), completeMarker), nil, 0o600)
	done, aside, err := FinishPendingRestore(data)
	if !done || err != nil || aside == "" {
		t.Fatal(done, aside, err)
	}
	if b, _ := os.ReadFile(filepath.Join(aside, "old")); string(b) != "x" {
		t.Fatal("old data lost")
	}
	if b, _ := os.ReadFile(filepath.Join(data, "new")); string(b) != "y" {
		t.Fatal("restore not in place")
	}
	if _, err := os.Stat(filepath.Join(data, restoredMarker)); err != nil {
		t.Fatal("no restored marker")
	}
	// a running server's data dir can't be restored over
	unlock, err := LockDataDir(data)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := LockDataDir(data); err == nil {
		t.Fatal("locked twice")
	}
	unlock()
}

// A new control plane never backs up or uploads anything until the user sets backups up
// and turns them on: not on a schedule, not on request.
func TestFreshServerNeverBacksUp(t *testing.T) {
	s3 := s3test.New(t)
	e, st := plane(t, t.TempDir())
	backupTick = 5 * time.Millisecond
	t.Cleanup(func() { backupTick = time.Minute })
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { e.RunBackups(ctx); close(stopped) }()
	defer func() { cancel(); <-stopped }() // (before backupTick is put back)
	time.Sleep(60 * time.Millisecond)
	if err := e.BackupNow(); err == nil {
		t.Fatal("backed up with backups off")
	}
	if v, _ := e.Backups(); v.Settings.Configured || v.Settings.Enabled || v.Warning != "" || v.Next != 0 || v.Job != nil {
		t.Fatalf("fresh: %+v", v)
	}
	if req, _ := s3.Count(); req != 0 {
		t.Fatalf("%d requests to storage", req)
	}
	// destination set (tested), key made, but not turned on yet: still nothing
	key, err := e.SetBackupDestination(ctx, BackupRequest{S3Config: backup.S3Config{Endpoint: s3.URL, Bucket: "bkt", Prefix: "sb", AccessKey: "a", SecretKey: "s", PathStyle: true}})
	if err != nil || !strings.HasPrefix(key, "sbk1-") {
		t.Fatalf("setup: %q %v", key, err)
	}
	time.Sleep(60 * time.Millisecond)
	if err := e.BackupNow(); err == nil {
		t.Fatal("backed up before the key was saved")
	}
	if _, writes := s3.Count(); writes != 0 || len(s3.Keys()) != 0 {
		t.Fatalf("uploaded before backups were on: %v", s3.Keys())
	}
	// on: the schedule makes the first backup at once (its slot passed), and only one
	if err := e.EnableBackups(true, "wrong"); err == nil {
		t.Fatal("turned on with a key the user didn't see")
	}
	if err := e.EnableBackups(true, keyIDOf(key)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { _, w := s3.Count(); return w == 1 })
	time.Sleep(60 * time.Millisecond)
	if _, w := s3.Count(); w != 1 {
		t.Fatalf("%d backups", w)
	}
	v, _ := e.Backups()
	if v.Status.LastSuccess == nil || v.Warning != "" || !v.Settings.Daily || v.Settings.Keep != defaultKeep {
		t.Fatalf("after: %+v", v)
	}
	// off: nothing more, the backup stays
	if err := e.EnableBackups(false, ""); err != nil {
		t.Fatal(err)
	}
	if err := e.BackupNow(); err == nil {
		t.Fatal("backed up while off")
	}
	if len(s3.Keys()) != 1 {
		t.Fatal("turning off removed backups")
	}
	_ = st
}

// Changing where backups go needs the key; the schedule doesn't.
func TestBackupDestinationNeedsKey(t *testing.T) {
	s3 := s3test.New(t)
	e, _ := plane(t, t.TempDir())
	ctx := context.Background()
	dest := backup.S3Config{Endpoint: s3.URL, Bucket: "bkt", AccessKey: "a", SecretKey: "s", PathStyle: true}
	key, err := e.SetBackupDestination(ctx, BackupRequest{S3Config: dest})
	if err != nil {
		t.Fatal(err)
	}
	// until the key is saved the setup can start over (with a new key)
	if k2, err := e.SetBackupDestination(ctx, BackupRequest{S3Config: dest}); err != nil || k2 == "" || k2 == key {
		t.Fatalf("setup again: %v", err)
	} else {
		key = k2
	}
	if err := e.EnableBackups(true, keyIDOf(key)); err != nil {
		t.Fatal(err)
	}
	other := dest
	other.Prefix = "attacker"
	if _, err := e.SetBackupDestination(ctx, BackupRequest{S3Config: other}); err != ErrKeyRequired {
		t.Fatalf("changed without the key: %v", err)
	}
	if _, err := e.SetBackupDestination(ctx, BackupRequest{S3Config: other, CurrentKey: "sbk1-wrong"}); err != ErrKeyRequired {
		t.Fatalf("changed with a wrong key: %v", err)
	}
	if k, err := e.SetBackupDestination(ctx, BackupRequest{S3Config: other, CurrentKey: key}); err != nil || k != "" {
		t.Fatalf("with the key: %q %v", k, err)
	}
	if err := e.ForgetBackups(""); err == nil {
		t.Fatal("forgot without the key")
	}
	h := 5
	if err := e.SetBackupSchedule(BackupRequest{Hour: &h}); err != nil {
		t.Fatal(err)
	}
	if v, _ := e.Backups(); v.Settings.Hour != 5 || v.Settings.Prefix != "attacker/" {
		t.Fatalf("%+v", v.Settings)
	}
	// the secret never comes back
	b, _ := json.Marshal(mustView(t, e))
	if strings.Contains(string(b), `"s"`) || strings.Contains(string(b), "sbk1-") {
		t.Fatalf("view leaks: %s", b)
	}
}

func mustView(t *testing.T, e *Engine) *BackupView {
	v, err := e.Backups()
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// The whole path through storage: back up now, list, verify, restore into an empty server.
func TestBackupThroughStorage(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	s3 := s3test.New(t)
	e, st := plane(t, t.TempDir())
	p := populate(t, e, st)
	_ = st.PutBackupConfig(nil)
	ctx := context.Background()
	dest := backup.S3Config{Endpoint: s3.URL, Bucket: "bkt", Prefix: "sb", AccessKey: "a", SecretKey: "s", PathStyle: true}
	keyText, err := e.SetBackupDestination(ctx, BackupRequest{S3Config: dest})
	if err != nil {
		t.Fatal(err)
	}
	_ = e.EnableBackups(true, keyIDOf(keyText))
	if err := e.BackupNow(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { j := e.BackupJob(); return j != nil && j.Finished != 0 })
	if j := e.BackupJob(); j.Error != "" {
		t.Fatal(j.Error)
	}
	ls, err := e.ListBackups(ctx, nil)
	if err != nil || len(ls) != 1 {
		t.Fatalf("list: %v %v", ls, err)
	}
	if err := e.VerifyBackup(ls[0].Name); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { j := e.BackupJob(); return j.Kind == "verify" && j.Finished != 0 })
	if j := e.BackupJob(); j.Error != "" || j.Result["files"].(int) < 10 {
		t.Fatalf("verify: %+v", j)
	}
	// a new, empty server restores it (and nothing else may): with the server's vault key
	vf, err := e.VaultExport()
	if err != nil {
		t.Fatal(err)
	}
	if err := e.StartRestore(RestoreRequest{S3Config: dest, Key: keyText, Name: ls[0].Name, VaultKey: vf.Keys[0].Key}, func() {}); err == nil {
		t.Fatal("restored over a server in use")
	}
	fresh, _ := plane(t, t.TempDir())
	if got, err := fresh.ListBackupsToRestore(ctx, dest); err != nil || len(got) != 1 {
		t.Fatalf("list to restore: %v", err)
	}
	restarted := make(chan struct{})
	if err := fresh.StartRestore(RestoreRequest{S3Config: dest, Key: keyText, Name: ls[0].Name, VaultKey: vf.Keys[0].Key}, func() { close(restarted) }); err != nil {
		t.Fatal(err)
	}
	select {
	case <-restarted:
	case <-time.After(30 * time.Second):
		t.Fatalf("no restart: %+v", fresh.BackupJob())
	}
	done, _, err := FinishPendingRestore(fresh.DataDir())
	if !done || err != nil {
		t.Fatal(done, err)
	}
	_, st3 := plane(t, fresh.DataDir())
	if th, err := st3.Thread(p.chat); err != nil || th.Title != "Main" {
		t.Fatal("chat not restored")
	}
}

// A shared repository an agent left unreadable is left out of the backup, named, and the
// rest is backed up; the warning says so.
func TestBackupSkipsBrokenRepository(t *testing.T) {
	e, st := plane(t, t.TempDir())
	pr := &store.Project{Name: "demo"}
	if err := st.CreateProject(pr); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(e.reposDir(pr.ID), "broken.git", "objects"), 0o700); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	res, err := e.WriteBackup(context.Background(), &buf, backup.NewKey(), time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Skipped) != 1 || !strings.Contains(res.Skipped[0], "broken") {
		t.Fatalf("%+v", res)
	}
	c := &store.BackupConfig{Enabled: true, Daily: true, Since: time.Now().UnixMilli()}
	w := backupWarning(c, BackupStatus{LastSuccess: &BackupRun{At: time.Now().UnixMilli(), Skipped: res.Skipped}}, time.Now())
	if !strings.Contains(w, "left out 1") {
		t.Fatalf("warning %q", w)
	}
}

// A new, empty control plane answers a machine it doesn't know with "try again later", so
// a machine waiting for its server to be restored doesn't take itself for removed (and
// uninstall); once the server is in use, an unknown machine is told it was removed.
func TestUnknownMachineOnNewServer(t *testing.T) {
	e, st := plane(t, t.TempDir())
	hello := func() int {
		req := httptest.NewRequest("POST", "/machine/v1/hello", strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer sbm_"+strings.Repeat("ab", 32))
		w := httptest.NewRecorder()
		e.MachineAPI().ServeHTTP(w, req)
		return w.Code
	}
	if c := hello(); c != 503 {
		t.Fatalf("new server: %d", c)
	}
	if err := st.CreateProject(&store.Project{Name: "p"}); err != nil {
		t.Fatal(err)
	}
	if c := hello(); c != 401 {
		t.Fatalf("server in use: %d", c)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for range 1000 {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out")
}
