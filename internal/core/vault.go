package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Vault keys: the key that seals the stored credentials, kept out of backups, exported by
// hand (.sbvk) and rotated on the server (docs/site/concepts/security-model.md). The export
// carries the key in use and the keys rotations left behind, so archives made before a
// rotation still restore; a restore checks the key it was given against the archive's.

// VaultFormat is the .sbvk file's format.
const VaultFormat = "sbvk1"

// VaultKeyEntry is one key in an export: its fingerprint, its text and when it was made.
type VaultKeyEntry struct {
	KeyID   string `json:"key_id"`
	Key     string `json:"key"` // the sbvk1-… text, for offline keeping
	Created int64  `json:"created"`
}

// VaultFile is the .sbvk export: the server's vault keys, for offline keeping.
type VaultFile struct {
	Format   string          `json:"format"` // "sbvk1"
	Instance string          `json:"instance"`
	KeyID    string          `json:"key_id"` // the key in use
	Created  int64           `json:"created"`
	Keys     []VaultKeyEntry `json:"keys"`
}

// VaultStatus is what the API shows: metadata about the keys, never a key.
type VaultStatus struct {
	KeyID    string `json:"key_id"`
	Rotating bool   `json:"rotating"` // a rotation is under way or was interrupted
	// ExportedAt (ms): when the client last acknowledged an export as kept — the file written
	// and synced to its disk (POST /vault/export/ack); 0: never. Preparing an export alone
	// doesn't count: a download that never landed must not read as a kept key.
	ExportedAt int64 `json:"exported_at"`
	// ExportedStale: an export was kept, but under a key the server has since rotated away
	// from — the file can't restore backups taken after the rotation.
	ExportedStale bool `json:"exported_stale"`
	OldKeys       int  `json:"old_keys"` // keys kept from rotations before the current one
	// RetiredKeys are those keys' metadata, oldest first ([] when none): never a key's text.
	RetiredKeys []store.VaultKeyMeta `json:"retired_keys"`
	Format      string               `json:"format"`
}

// ParseVaultKeys reads a .sbvk export (the JSON file) or a bare sbvk1- key text, and returns
// its keys. A file's keys are picked by the archive's key id at restore; a bare key is the
// only one.
func ParseVaultKeys(b []byte) ([]VaultKeyEntry, error) {
	s := strings.TrimSpace(string(b))
	if strings.HasPrefix(s, "{") {
		var f VaultFile
		if err := json.Unmarshal([]byte(s), &f); err != nil {
			return nil, fmt.Errorf("that isn't a vault key file: %v", err)
		}
		if f.Format != VaultFormat {
			return nil, fmt.Errorf("this vault key file is format %q, not %s", f.Format, VaultFormat)
		}
		if len(f.Keys) == 0 {
			return nil, errors.New("the vault key file holds no keys")
		}
		// the archive's key id picks the key at restore: an empty or repeated one makes the
		// pick ambiguous, so the file is refused rather than guessed at
		seen := map[string]bool{}
		for _, k := range f.Keys {
			if strings.TrimSpace(k.KeyID) == "" {
				return nil, errors.New("a key in the file has no key id")
			}
			if seen[k.KeyID] {
				return nil, fmt.Errorf("the file holds two keys under the id %s", k.KeyID)
			}
			seen[k.KeyID] = true
			if _, err := ParseVaultKey(k.Key); err != nil {
				return nil, fmt.Errorf("key %s in the file: %w", k.KeyID, err)
			}
		}
		return f.Keys, nil
	}
	k, err := ParseVaultKey(s)
	if err != nil {
		return nil, err
	}
	return []VaultKeyEntry{{KeyID: VaultKeyID(k), Key: s, Created: time.Now().UnixMilli()}}, nil
}

// vaultKeyPath is the key file in the data directory.
func (e *Engine) vaultKeyPath() string { return filepath.Join(e.cfg.DataDir, "vault.key") }

// VaultKeyID is the fingerprint of the vault key in use ("" before the store recorded one).
func (e *Engine) VaultKeyID() string { return e.st.Setting(store.VaultKeyIDKey) }

// VaultStatus is the keys' metadata: what Settings → Security shows.
func (e *Engine) VaultStatus() VaultStatus {
	retired, _ := e.st.RetiredVaultKeys() // metadata only: no key material for a metadata call
	if retired == nil {
		retired = []store.VaultKeyMeta{}
	}
	var exported int64
	fmt.Sscanf(e.st.Setting(store.VaultExportedKey), "%d", &exported)
	exportedKey := e.st.Setting(store.VaultExportedKeyIDKey)
	cur := e.VaultKeyID()
	return VaultStatus{
		KeyID:         cur,
		Rotating:      e.st.Setting(store.VaultRotatingKey) != "",
		ExportedAt:    exported,
		ExportedStale: exported != 0 && exportedKey != "" && exportedKey != cur,
		OldKeys:       len(retired),
		RetiredKeys:   retired,
		Format:        VaultFormat,
	}
}

// VaultExport makes the .sbvk file: the key in use and the keys rotations left behind. The
// key texts are returned once, for the caller to write offline (the API sends it no-store
// and the export is audited); nothing stores them.
func (e *Engine) VaultExport() (*VaultFile, error) {
	// the key in use, from the store — not the file: a rename that failed can leave a
	// retired key on disk while the database is sealed under the next one, and the export
	// must carry the key that opens the database (and every backup taken since).
	k, err := e.st.CurrentVaultKey()
	if err != nil {
		return nil, err
	}
	if len(k) != 32 {
		return nil, fmt.Errorf("the vault key is damaged (%d bytes, want 32)", len(k))
	}
	old, err := e.st.OldVaultKeys()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	f := &VaultFile{
		Format:   VaultFormat,
		Instance: e.Instance(),
		KeyID:    VaultKeyID(k),
		Created:  now.UnixMilli(),
		Keys:     []VaultKeyEntry{{KeyID: VaultKeyID(k), Key: VaultKeyText(k), Created: now.UnixMilli()}},
	}
	for _, r := range old {
		f.Keys = append(f.Keys, VaultKeyEntry{KeyID: r.KeyID, Key: VaultKeyText(r.Key), Created: r.Created})
	}
	// the export the server prepared: it counts as kept only once the client acknowledges
	// this very file (VaultExportAck) after writing it. One that can't be recorded could
	// never be acknowledged, so it fails here instead.
	if err := e.st.SetVaultExportPending(f.KeyID, f.Created); err != nil {
		return nil, err
	}
	// the audit row is the API handler's: it knows who asked
	return f, nil
}

// ErrVaultExportStale: an acknowledgement names an export that isn't the last one prepared
// under the key in use (a rotation since, another export since, or none at all).
var ErrVaultExportStale error = resErr{"this file isn't the last export prepared under the vault key in use (the key was rotated since, or another export was made): export again", store.ErrConflict}

// VaultExportAck records that the client kept an export: keyID and created are the file's
// own. It counts only for the last export the server prepared, under the key still in use;
// otherwise ErrVaultExportStale. The answer is the vault status after it.
func (e *Engine) VaultExportAck(keyID string, created int64) (VaultStatus, error) {
	if strings.TrimSpace(keyID) == "" || created <= 0 {
		return VaultStatus{}, errors.New("send the exported file's key_id and created")
	}
	ok, err := e.st.AckVaultExport(keyID, created, time.Now().UnixMilli())
	if err != nil {
		return VaultStatus{}, err
	}
	if !ok {
		return VaultStatus{}, ErrVaultExportStale
	}
	return e.VaultStatus(), nil
}

// ErrVaultRotating: a vault key rotation is under way, or one that didn't finish waits for the
// server's next start to adopt or discard it.
var ErrVaultRotating error = resErr{"rotation in progress", store.ErrConflict}

// ForgetRetiredVaultKeys deletes keys rotations left behind: the ids given, or every one with
// all (exactly one of the two). Archives sealed under a forgotten key can't be restored from
// this server's exports any more. The key in use is never forgotten (a plain error: 400); an
// id that isn't a retired key forgets nothing (store.ErrNotFound: 404). It runs in the slot a
// rotation runs in, refused (ErrVaultRotating) while one is under way or unresolved, and no
// rotation starts until it is done. The audit row is the API handler's.
func (e *Engine) ForgetRetiredVaultKeys(ids []string, all bool) (int, error) {
	if all == (len(ids) > 0) {
		return 0, errors.New("send key_ids (the retired keys to forget) or all: true, not both")
	}
	for _, id := range ids {
		if strings.TrimSpace(id) == "" {
			return 0, errors.New("a key id is empty")
		}
	}
	n := 0
	err := e.bk.unlessRotating(func() error {
		if e.st.Setting(store.VaultRotatingKey) != "" {
			return ErrVaultRotating
		}
		// (checked with the slot held: no rotation can change the key in use meanwhile)
		cur := e.VaultKeyID()
		for _, id := range ids {
			if id == cur {
				return errors.New("the key in use can't be forgotten: it seals the credentials and every backup taken since the last rotation")
			}
		}
		var err error
		n, err = e.st.ForgetVaultKeys(ids, all)
		return err
	})
	return n, err
}

// unlessRotating runs fn holding the backup job's slot, so no rotation starts meanwhile;
// ErrVaultRotating when a rotation holds it. Other jobs (a backup, a check) don't stop fn: it
// is a short write, and they read the database consistently either way.
func (b *backupState) unlessRotating(fn func() error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.job != nil && b.job.Finished == 0 && b.job.Kind == "rotate" {
		return ErrVaultRotating
	}
	return fn()
}

// RotateVaultKey makes a new vault key and re-seals everything under it. It runs in the
// backup job's slot, so a backup never overlaps it, and it's crash-safe: the new key is
// written, fsynced and its directory entry made durable as vault.key.next first, the re-seal
// is one transaction, and the rename comes last — a crash anywhere leaves the server able to
// start (the next start finishes or abandons the rotation). The old key is kept, sealed
// under the new one, so archives made before the rotation still restore; its text goes out
// with the next export. Refused while a previous rotation is unresolved: the server adopts
// or discards it at its next start. The key rotated from is the one the store seals with,
// not the file on disk, which a failed rename can leave stale.
func (e *Engine) RotateVaultKey() (string, error) {
	if _, err := e.bk.start("rotate", ""); err != nil {
		return "", err
	}
	keyID, err := e.runVaultRotation()
	if err != nil {
		e.bk.finish(err, nil)
		return "", err
	}
	e.bk.finish(nil, map[string]any{"key_id": keyID})
	return keyID, nil
}

func (e *Engine) runVaultRotation() (string, error) {
	// a previous rotation that didn't finish leaves its key half in place; the server
	// adopts or discards it at its next start (openVault). Rotating over it could discard
	// the only copy of the key the database is sealed under.
	if e.st.Setting(store.VaultRotatingKey) != "" {
		return "", errors.New("a previous rotation didn't finish: the server adopts or discards it at its next start — restart the server first")
	}
	// the key in use, from the store — not the file: a rename that failed can leave a
	// retired key on disk (the server keeps running on the key in .next until its restart)
	oldKey, err := e.st.CurrentVaultKey()
	if err != nil {
		return "", err
	}
	newKey := randomBytes(32)
	// the new key, on disk, fsynced, and its directory entry made durable, before anything
	// depends on it
	next := e.vaultKeyPath() + ".next"
	if err := writeVaultKeyFile(next, newKey); err != nil {
		return "", err
	}
	if err := e.st.SetSetting(store.VaultRotatingKey, VaultKeyID(newKey)); err != nil {
		os.Remove(next)
		return "", err
	}
	if err := e.st.RotateVaultKey(oldKey, newKey); err != nil {
		os.Remove(next)
		_ = e.st.DeleteSettings(store.VaultRotatingKey)
		return "", err
	}
	// the re-seal's commit must be on disk before the rename makes the new key the only one
	// on disk: the store syncs commits lazily (synchronous NORMAL), and a power cut that lost
	// the commit after the rename landed would leave the database sealed under a key nobody
	// has any more. On a failure .next and the marker stay: the next start opens the database
	// with whichever key it is sealed under (openVault keeps the old key or adopts .next).
	if err := vaultDurable(e.st); err != nil {
		return "", fmt.Errorf("the credentials are re-sealed, but the change couldn't be made durable (%v): the new key stays in %s and the server finishes or abandons the rotation at its next start", err, next)
	}
	// (a crash from here to the rename leaves the re-seal committed: the next start adopts
	// the .next, once the current key can't open the database)
	if err := os.Rename(next, e.vaultKeyPath()); err != nil {
		return "", fmt.Errorf("the credentials are re-sealed, but the new key isn't in place yet (%s): the server finishes the rotation at its next start: %w", next, err)
	}
	// the rename is made (the error above is the one that matters); making its directory
	// entry durable after a commit can only be best-effort
	if err := store.FsyncDir(filepath.Dir(e.vaultKeyPath())); err != nil {
		log.Printf("vault: the new key file is in place, but its directory didn't fsync (%v): a power loss right now could lose it", err)
	}
	_ = e.st.DeleteSettings(store.VaultRotatingKey)
	// the audit row is the API handler's: it knows who asked
	return VaultKeyID(newKey), nil
}

// vaultDurable makes the store's commits so far survive a power cut (tests swap it to see the
// rotation call it before the rename, and to fail it).
var vaultDurable = func(st *store.Store) error { return st.Durable() }

// writeVaultKeyFile writes a vault key owner-only, atomically (a temp file, fsync, rename),
// and makes the rename's directory entry durable: a power loss must not leave the database
// committed under a key whose file never landed.
func writeVaultKeyFile(path string, key []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".vault-key-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(key); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	return store.FsyncDir(filepath.Dir(path))
}
