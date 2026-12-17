package core

import (
	"encoding/json"
	"errors"
	"fmt"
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
	KeyID      string `json:"key_id"`
	Rotating   bool   `json:"rotating"`    // a rotation is under way or was interrupted
	ExportedAt int64  `json:"exported_at"` // ms; the last export
	OldKeys    int    `json:"old_keys"`    // keys kept from rotations before the current one
	Format     string `json:"format"`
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
		for _, k := range f.Keys {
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
	old, _ := e.st.OldVaultKeys()
	var exported int64
	fmt.Sscanf(e.st.Setting(store.VaultExportedKey), "%d", &exported)
	return VaultStatus{
		KeyID:      e.VaultKeyID(),
		Rotating:   e.st.Setting(store.VaultRotatingKey) != "",
		ExportedAt: exported,
		OldKeys:    len(old),
		Format:     VaultFormat,
	}
}

// VaultExport makes the .sbvk file: the key in use and the keys rotations left behind. The
// key texts are returned once, for the caller to write offline (the API sends it no-store
// and the export is audited); nothing stores them.
func (e *Engine) VaultExport() (*VaultFile, error) {
	k, err := os.ReadFile(e.vaultKeyPath())
	if err != nil {
		return nil, fmt.Errorf("reading the vault key: %w", err)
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
	_ = e.st.SetSetting(store.VaultExportedKey, fmt.Sprintf("%d", now.UnixMilli()))
	// the audit row is the API handler's: it knows who asked
	return f, nil
}

// RotateVaultKey makes a new vault key and re-seals everything under it. It runs in the
// backup job's slot, so a backup never overlaps it, and it's crash-safe: the new key is
// written and fsynced as vault.key.next first, the re-seal is one transaction, and the
// rename comes last — a crash anywhere leaves the server able to start (the next start
// finishes or abandons the rotation). The old key is kept, sealed under the new one, so
// archives made before the rotation still restore; its text goes out with the next export.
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
	oldKey, err := os.ReadFile(e.vaultKeyPath())
	if err != nil {
		return "", fmt.Errorf("reading the vault key: %w", err)
	}
	if len(oldKey) != 32 {
		return "", fmt.Errorf("the vault key is damaged (%d bytes, want 32)", len(oldKey))
	}
	newKey := randomBytes(32)
	// the new key, on disk and fsynced, before anything depends on it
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
	// (a crash from here to the rename leaves the re-seal committed: the next start adopts
	// the .next, once the current key can't open the database)
	if err := os.Rename(next, e.vaultKeyPath()); err != nil {
		return "", fmt.Errorf("the credentials are re-sealed, but the new key isn't in place yet (%s): the server finishes the rotation at its next start: %w", next, err)
	}
	_ = e.st.DeleteSettings(store.VaultRotatingKey)
	// the audit row is the API handler's: it knows who asked
	return VaultKeyID(newKey), nil
}

// writeVaultKeyFile writes a vault key owner-only, atomically (a temp file, fsync, rename).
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
	return os.Rename(tmp.Name(), path)
}
