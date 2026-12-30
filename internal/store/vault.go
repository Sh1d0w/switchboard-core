package store

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Credentials (provider keys, project secrets, Git connection secrets) are stored encrypted
// with AES-256-GCM under a key kept in its own file beside the database, so a copy of the
// database alone (a backup, a synced folder) reveals none of them. Each value is bound to
// its column, so values can't be swapped between places.

const sealedPrefix = "enc1:"

// prevVaultWindow: how long a rotation keeps the cipher it retired around, for reads that
// straddle the re-seal's commit (one transaction, so the straddle is brief). After it the
// retired key opens nothing, however long the process lives.
const prevVaultWindow = 24 * time.Hour

// LoadVaultKey reads the key file, creating it (owner-only, written atomically) when there
// is none yet.
func LoadVaultKey(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err == nil {
		if len(b) != 32 {
			return nil, fmt.Errorf("vault key %s is damaged (want 32 bytes, got %d)", path, len(b))
		}
		return b, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	b = make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".vault-key-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	// Link, not rename: never replaces a key file that appeared meanwhile.
	if err := os.Link(tmp.Name(), path); err != nil {
		return nil, err
	}
	return b, nil
}

// UseVaultKey turns on encryption and encrypts any values still stored in the clear. It
// refuses a key that can't open what is already encrypted (a lost or swapped vault.key),
// rather than run with credentials nobody can read.
func (s *Store) UseVaultKey(key []byte) error {
	block, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prevAEAD.Store(nil) // a start (or an adoption) has no rotation behind it
	s.prevAEDSince.Store(0)
	s.aead.Store(&vaultCipher{gcm: gcm})
	s.vaultKey = append([]byte(nil), key...)
	for _, c := range sealedColumns {
		var v string
		err := s.db.QueryRow(`SELECT ` + c.col + ` FROM ` + c.table + ` WHERE ` + c.col + ` LIKE '` + sealedPrefix + `%' LIMIT 1`).Scan(&v)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if _, err := s.unseal(c.table+"."+c.col, v); err != nil {
			s.aead.Store(nil)
			s.vaultKey = nil
			return fmt.Errorf("vault.key doesn't open the stored credentials (was it replaced or lost? restore it from a backup): %v", err)
		}
	}
	// Anything to encrypt? Then the file needs rewriting afterwards, even after a crash.
	for _, c := range sealedColumns {
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM ` + c.table + ` WHERE ` + c.col + ` != '' AND ` + c.col + ` NOT LIKE '` + sealedPrefix + `%'`).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			if _, err := s.db.Exec(`INSERT INTO settings(key,value) VALUES('vault_scrubbed','0') ON CONFLICT(key) DO UPDATE SET value='0'`); err != nil {
				return err
			}
			break
		}
	}
	sealed := 0
	for _, c := range sealedColumns {
		n, err := s.sealColumn(c.table, c.col)
		if err != nil {
			return fmt.Errorf("encrypting %s.%s: %w", c.table, c.col, err)
		}
		sealed += n
	}
	// Rewrite the file once values were encrypted, so the old clear ones are gone from it
	// and its log; a crash before that finished is caught on the next start.
	var scrubbed string
	_ = s.db.QueryRow(`SELECT value FROM settings WHERE key='vault_scrubbed'`).Scan(&scrubbed)
	if sealed > 0 || scrubbed != "1" {
		if _, err := s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
			return err
		}
		if _, err := s.db.Exec(`VACUUM`); err != nil {
			return err
		}
		if _, err := s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil { // the rewritten pages, into the file
			return err
		}
		if _, err := s.db.Exec(`INSERT INTO settings(key,value) VALUES('vault_scrubbed','1') ON CONFLICT(key) DO UPDATE SET value='1'`); err != nil {
			return err
		}
	}
	// the fingerprint of the key in use: the vault status and backups' manifest read it
	if _, err := s.db.Exec(`INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		VaultKeyIDKey, VaultKeyFingerprint(key)); err != nil {
		return err
	}
	return nil
}

var sealedColumns = []struct{ table, col string }{{"providers", "api_key"}, {"providers", "credential"}, {"secrets", "value"}, {"connections", "secret"},
	{"mcp_servers", "client"}, {"mcp_servers", "credential"}, {"machines", "token_pending"}}

func (s *Store) sealColumn(table, col string) (int, error) {
	rows, err := s.db.Query(`SELECT rowid, ` + col + ` FROM ` + table + ` WHERE ` + col + ` != '' AND ` + col + ` NOT LIKE '` + sealedPrefix + `%'`)
	if err != nil {
		return 0, err
	}
	type plain struct {
		rowid int64
		v     string
	}
	var todo []plain
	for rows.Next() {
		var p plain
		if err := rows.Scan(&p.rowid, &p.v); err != nil {
			rows.Close()
			return 0, err
		}
		todo = append(todo, p)
	}
	rows.Close()
	for _, p := range todo {
		if _, err := s.db.Exec(`UPDATE `+table+` SET `+col+`=? WHERE rowid=?`, s.seal(table+"."+col, p.v), p.rowid); err != nil {
			return 0, err
		}
	}
	return len(todo), nil
}

// vaultCipher wraps the cipher so it can be published with atomic.Pointer (a pointer to an
// interface is not a valid type argument).
type vaultCipher struct{ gcm cipher.AEAD }

// seal encrypts a value for a column ("table.col"); empty stays empty. Without a key (tests)
// values are stored as they are. Callers that write the value hold s.mu across the seal and
// the write: a rotation between the two would leave it sealed under the retired key, which
// nothing reads again.
func (s *Store) seal(where, v string) string {
	sc := s.aead.Load()
	if sc == nil || v == "" {
		return v
	}
	nonce := make([]byte, sc.gcm.NonceSize())
	_, _ = rand.Read(nonce)
	return sealedPrefix + base64.StdEncoding.EncodeToString(sc.gcm.Seal(nonce, nonce, []byte(v), []byte(where)))
}

func (s *Store) unseal(where, v string) (string, error) {
	enc, ok := strings.CutPrefix(v, sealedPrefix)
	if !ok {
		return v, nil // stored before encryption (encrypted on the next start)
	}
	sc := s.aead.Load()
	if sc == nil {
		return "", fmt.Errorf("%s is encrypted but the vault key isn't loaded", where)
	}
	b, err := base64.StdEncoding.DecodeString(enc)
	if err != nil || len(b) < sc.gcm.NonceSize() {
		return "", fmt.Errorf("%s: damaged encrypted value", where)
	}
	prev := s.prevAEAD.Load()
	if prev != nil && now()-s.prevAEDSince.Load() > prevVaultWindow.Milliseconds() {
		// the window passed: the retired cipher goes, so a key a rotation retired long ago
		// can't open anything however long this process lives
		s.prevAEAD.Store(nil)
		s.prevAEDSince.Store(0)
		prev = nil
	}
	out, err := openWith(prev, sc.gcm, where, b)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// openWith opens b (the nonce first) under gcm, falling back to prev — the cipher a rotation
// retired — when gcm can't: a read that straddles the re-seal's commit finds rows sealed
// under either key until the swap lands.
func openWith(prev *vaultCipher, gcm cipher.AEAD, where string, b []byte) ([]byte, error) {
	out, err := gcm.Open(nil, b[:gcm.NonceSize()], b[gcm.NonceSize():], []byte(where))
	if err == nil {
		return out, nil
	}
	if prev != nil && prev.gcm != gcm && len(b) >= prev.gcm.NonceSize() {
		if out2, err2 := prev.gcm.Open(nil, b[:prev.gcm.NonceSize()], b[prev.gcm.NonceSize():], []byte(where)); err2 == nil {
			return out2, nil
		}
	}
	return nil, fmt.Errorf("%s: can't decrypt (wrong vault key?)", where)
}

// SealedSetting reads a setting stored encrypted with SetSealedSetting ("" when unset).
func (s *Store) SealedSetting(key string) (string, error) {
	v := s.Setting(key)
	if v == "" {
		return "", nil
	}
	return s.unseal("settings."+key, v)
}

// SetSealedSetting stores a credential among the settings, encrypted like the other secrets
// and bound to its key; "" removes it.
func (s *Store) SetSealedSetting(key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.credentialsChanged()
	if value == "" {
		_, err := s.db.Exec(`DELETE FROM settings WHERE key=?`, key)
		return err
	}
	_, err := s.db.Exec(`INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, s.seal("settings."+key, value))
	return err
}

// SealedSettings are the settings stored with SetSealedSetting, by key, decrypted. The backup
// settings, sealed too, aren't among them: BackupConfig reads those. Without a vault key (tests)
// nothing is sealed, so there are none.
func (s *Store) SealedSettings() (map[string]string, error) {
	rows, err := s.db.Query(`SELECT key, value FROM settings WHERE value LIKE ? AND key != ?`, sealedPrefix+"%", backupKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		// (one that can't be opened is left out: nothing else can read it either)
		if plain, err := s.unseal("settings."+k, v); err == nil {
			out[k] = plain
		}
	}
	return out, rows.Err()
}

// CredentialsVersion counts the changes to stored credentials since the store opened: writing
// or removing a provider's key, a project's secret or registry login, a connection's secret, a
// connected tool's sign-in or token, the backup settings or a sealed setting moves it on, once
// the change is in. What keeps credentials in memory (the engine's masks) reads it before it
// reads them, and reads them again when it moved.
func (s *Store) CredentialsVersion() uint64 { return s.creds.Load() }

// credentialsChanged moves CredentialsVersion on: deferred by every writer of credentials, it
// runs after the change is committed.
func (s *Store) credentialsChanged() { s.creds.Add(1) }

// ---------- vault key rotation, export and discard ----------

// VaultKeyFingerprint is a vault key's public fingerprint (16 hex): what backups record and
// .sbvk files carry, so a restore can check the key it was given is the one that sealed the
// database. It reveals nothing of the key.
func VaultKeyFingerprint(key []byte) string {
	h := sha256.Sum256(key)
	return hex.EncodeToString(h[:8])
}

// vaultKeysSchema keeps the keys rotations left behind, sealed under the new key.
const vaultKeysSchema = `
CREATE TABLE IF NOT EXISTS vault_old_keys(
  key_id TEXT PRIMARY KEY, sealed TEXT NOT NULL, created INTEGER NOT NULL);
`

func newAEAD(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// RotateVaultKey re-seals every sealed value — the sealed columns and every enc1: settings
// row, the backup settings included — under a new key, in one transaction, and keeps the old
// key sealed under the new one (vault_old_keys) so an export can still carry it for archives
// made before the rotation. oldKey must be the key in use (CurrentVaultKey); from the commit
// on, the store encrypts with newKey. secure_delete overwrites the old ciphertext as values
// are replaced, so nothing of the old key's work stays in the database file.
//
// An error means nothing was committed: the store still seals with oldKey (the engine may
// then discard the new key file). The new cipher is published before the commit and the old
// one kept as the read fallback, so a reader that straddles the commit finds rows under
// either key; writers are held off by s.mu throughout.
func (s *Store) RotateVaultKey(oldKey, newKey []byte) error {
	if len(oldKey) != 32 || len(newKey) != 32 {
		return errors.New("a vault key is 32 bytes")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	oldSc := s.aead.Load()
	if oldSc == nil {
		return errors.New("no vault key is in use: this server doesn't seal its credentials")
	}
	old := oldSc.gcm
	// the key in use, not some other key that happens to be on disk: re-sealing from a key
	// the database isn't sealed under would leave every value unreadable
	if subtle.ConstantTimeCompare(oldKey, s.vaultKey) != 1 {
		return errors.New("that isn't the vault key in use")
	}
	fresh, err := newAEAD(newKey)
	if err != nil {
		return err
	}
	freshSc := &vaultCipher{gcm: fresh}
	s.prevAEAD.Store(oldSc)
	s.prevAEDSince.Store(now())
	s.aead.Store(freshSc)
	committed := false
	// a failure anywhere before the commit leaves the store sealing with oldKey again
	defer func() {
		if !committed {
			s.aead.Store(oldSc)
		}
	}()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// the sealed columns, then every sealed settings row (the backup settings included)
	for _, c := range sealedColumns {
		if err := resealRows(tx, old, fresh, `SELECT rowid, `+c.col+` FROM `+c.table+` WHERE `+c.col+` LIKE ?`,
			func(string) string { return c.table + "." + c.col }, `UPDATE `+c.table+` SET `+c.col+`=? WHERE rowid=?`); err != nil {
			return err
		}
	}
	// every sealed settings row (the backup settings included), then the keys kept from
	// earlier rotations (sealed under the key they were kept with, now the new one)
	if err := resealRows(tx, old, fresh, `SELECT key, value FROM settings WHERE value LIKE ?`,
		func(id string) string { return "settings." + id }, `UPDATE settings SET value=? WHERE key=?`); err != nil {
		return err
	}
	if err := resealRows(tx, old, fresh, `SELECT key_id, sealed FROM vault_old_keys WHERE sealed LIKE ?`,
		func(id string) string { return "vault_old_keys." + id }, `UPDATE vault_old_keys SET sealed=? WHERE key_id=?`); err != nil {
		return err
	}
	// keep the old key, sealed under the new one, for the archives it still opens
	id := VaultKeyFingerprint(oldKey)
	if _, err := tx.Exec(`INSERT INTO vault_old_keys(key_id,sealed,created) VALUES(?,?,?)
		ON CONFLICT(key_id) DO UPDATE SET sealed=excluded.sealed`, id, sealWith(fresh, "vault_old_keys."+id, string(oldKey)), now()); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		VaultKeyIDKey, VaultKeyFingerprint(newKey)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	s.vaultKey = append([]byte(nil), newKey...)
	s.creds.Add(1) // the masks re-read with the new key
	// the WAL's frames hold the old key's ciphertext until this discards them. A failure
	// here is not a rotation failure: the re-seal is committed (in the WAL, though with
	// synchronous NORMAL not yet synced: the caller makes it durable with Durable before it
	// acts on it outside the database, as the key file's rename does), and the frames leave
	// with the next checkpoint or when the database closes. (Returning it as an error would
	// have the caller discard the new key file — the only copy of the key the database is
	// now sealed under.)
	_, _ = s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	return nil
}

// VaultExportPendingKey is the last .sbvk export the server prepared, "<key_id> <created ms>"
// (the file's own key_id and created). An export counts — VaultExportedKey and
// VaultExportedKeyIDKey — only once the client acknowledges that file as kept.
const VaultExportPendingKey = "vault_export_pending"

func vaultExportPending(keyID string, created int64) string {
	return fmt.Sprintf("%s %d", keyID, created)
}

// SetVaultExportPending records the export the server just prepared: its key id and its
// created time, which an acknowledgement must name.
func (s *Store) SetVaultExportPending(keyID string, created int64) error {
	return s.SetSetting(VaultExportPendingKey, vaultExportPending(keyID, created))
}

// AckVaultExport records an export as kept, at ms: only when keyID is the key in use and
// (keyID, created) is the last export prepared (false otherwise: a rotation since, or no such
// export). The check and the write are one transaction under s.mu, which a rotation holds
// throughout, so no rotation slips between them.
func (s *Store) AckVaultExport(keyID string, created, at int64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.aead.Load() == nil || len(s.vaultKey) == 0 {
		return false, errors.New("no vault key is in use: this server doesn't seal its credentials")
	}
	if keyID != VaultKeyFingerprint(s.vaultKey) {
		return false, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var pending string
	err = tx.QueryRow(`SELECT value FROM settings WHERE key=?`, VaultExportPendingKey).Scan(&pending)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if pending != vaultExportPending(keyID, created) {
		return false, nil
	}
	for _, kv := range [][2]string{{VaultExportedKey, fmt.Sprintf("%d", at)}, {VaultExportedKeyIDKey, keyID}} {
		if _, err := tx.Exec(`INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, kv[0], kv[1]); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// resealRows opens every row's value with old and seals it with fresh, writing it back.
// where names each row's value is bound to (the seal binds values to their place); update
// writes one back (its first argument is the value, the second the row's id).
func resealRows(tx *sql.Tx, old, fresh cipher.AEAD, query string, where func(string) string, update string) error {
	rows, err := tx.Query(query, sealedPrefix+"%")
	if err != nil {
		return err
	}
	type row struct {
		id string
		v  string
	}
	var todo []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.v); err != nil {
			rows.Close()
			return err
		}
		todo = append(todo, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range todo {
		b, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(r.v, sealedPrefix))
		if err != nil || len(b) < old.NonceSize() {
			return fmt.Errorf("%s: damaged encrypted value (rotation stopped)", r.id)
		}
		plain, err := old.Open(nil, b[:old.NonceSize()], b[old.NonceSize():], []byte(where(r.id)))
		if err != nil {
			return fmt.Errorf("%s: can't decrypt with the key in use (rotation stopped): %w", r.id, err)
		}
		if _, err := tx.Exec(update, sealWith(fresh, where(r.id), string(plain)), r.id); err != nil {
			return err
		}
	}
	return nil
}

// sealWith encrypts a value under gcm, bound to where; the seal/unseal pair above, for a key
// other than the one in use.
func sealWith(gcm cipher.AEAD, where, v string) string {
	nonce := make([]byte, gcm.NonceSize())
	_, _ = rand.Read(nonce)
	return sealedPrefix + base64.StdEncoding.EncodeToString(gcm.Seal(nonce, nonce, []byte(v), []byte(where)))
}

// VaultKeyRecord is a vault key kept from a rotation before the current one.
type VaultKeyRecord struct {
	KeyID   string
	Key     []byte
	Created int64
}

// OldVaultKeys returns the keys rotations left behind, oldest first: an export carries them,
// so archives made before a rotation still restore. A record the current key can't open is
// left out (nothing could read it either).
func (s *Store) OldVaultKeys() ([]VaultKeyRecord, error) {
	sc := s.aead.Load()
	if sc == nil {
		return nil, nil
	}
	prev := s.prevAEAD.Load()
	rows, err := s.db.Query(`SELECT key_id, sealed, created FROM vault_old_keys ORDER BY created, key_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []VaultKeyRecord
	for rows.Next() {
		var r VaultKeyRecord
		var sealed string
		if err := rows.Scan(&r.KeyID, &sealed, &r.Created); err != nil {
			return nil, err
		}
		b, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(sealed, sealedPrefix))
		if err != nil || len(b) < sc.gcm.NonceSize()+32 {
			continue
		}
		plain, err := openWith(prev, sc.gcm, "vault_old_keys."+r.KeyID, b)
		if err != nil || len(plain) != 32 {
			continue
		}
		r.Key = plain
		out = append(out, r)
	}
	return out, rows.Err()
}

// VaultKeyMeta is a retired vault key's metadata: its fingerprint and when the rotation that
// retired it kept it. Never the key.
type VaultKeyMeta struct {
	KeyID   string `json:"key_id"`
	Created int64  `json:"created"`
}

// RetiredVaultKeys lists the keys rotations left behind, oldest first, without opening any of
// them (the status shows them; only the export needs the keys themselves). Never nil.
func (s *Store) RetiredVaultKeys() ([]VaultKeyMeta, error) {
	rows, err := s.db.Query(`SELECT key_id, created FROM vault_old_keys ORDER BY created, key_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []VaultKeyMeta{}
	for rows.Next() {
		var m VaultKeyMeta
		if err := rows.Scan(&m.KeyID, &m.Created); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ForgetVaultKeys deletes retired keys — the ids given, or every one with all — in one
// transaction, and says how many went. Every id must be a retired key: an unknown one is
// ErrNotFound and nothing is deleted. secure_delete overwrites the rows on disk, and the WAL's
// copies leave with the checkpoint after the commit (best-effort, as after a rotation).
func (s *Store) ForgetVaultKeys(ids []string, all bool) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	n := 0
	if all {
		res, err := tx.Exec(`DELETE FROM vault_old_keys`)
		if err != nil {
			return 0, err
		}
		k, err := res.RowsAffected()
		if err != nil {
			return 0, err
		}
		n = int(k)
	} else {
		seen := map[string]bool{}
		for _, id := range ids {
			if seen[id] {
				continue
			}
			seen[id] = true
			res, err := tx.Exec(`DELETE FROM vault_old_keys WHERE key_id=?`, id)
			if err != nil {
				return 0, err
			}
			k, err := res.RowsAffected()
			if err != nil {
				return 0, err
			}
			if k == 0 {
				return 0, fmt.Errorf("no retired vault key %s: %w", id, ErrNotFound)
			}
			n += int(k)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	_, _ = s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	return n, nil
}

// CurrentVaultKey is a copy of the key the store seals with — the key in use. The export and
// the rotation work from it rather than from the file on disk, which a rename that failed can
// leave holding a retired key while the database is sealed under the next one.
func (s *Store) CurrentVaultKey() ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.aead.Load() == nil {
		return nil, errors.New("no vault key is in use: this server doesn't seal its credentials")
	}
	return append([]byte(nil), s.vaultKey...), nil
}

// FsyncDir makes a directory's entries durable — a rename's new name included — so a power
// loss can't leave the rename un-made while what depends on it is already committed.
func FsyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// DiscardSealedCredentials blanks every sealed value — the sealed columns and every enc1:
// settings row, the backup settings included — and drops the kept old keys: a restore given
// without its vault key, where the credentials are gone for good and everything else stays.
// (secure_delete overwrites the ciphertext as the values are replaced.)
func (s *Store) DiscardSealedCredentials() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, c := range sealedColumns {
		if _, err := tx.Exec(`UPDATE `+c.table+` SET `+c.col+`='' WHERE `+c.col+` LIKE ?`, sealedPrefix+"%"); err != nil {
			return err
		}
	}
	for _, q := range []string{
		`DELETE FROM settings WHERE value LIKE ?`,
		`DELETE FROM vault_old_keys`,
		`DELETE FROM settings WHERE key IN (?,?)`,
	} {
		var err error
		switch q {
		case `DELETE FROM settings WHERE key IN (?,?)`:
			_, err = tx.Exec(q, VaultKeyIDKey, VaultRotatingKey)
		default:
			_, err = tx.Exec(q, sealedPrefix+"%")
		}
		if err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO settings(key,value) VALUES('vault_scrubbed','1') ON CONFLICT(key) DO UPDATE SET value='1'`); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.creds.Add(1)
	return nil
}

// CheckSealedSetting opens one sealed settings row with the key in use (nil when there are
// none): with UseVaultKey's check of the sealed columns, a restore can verify the vault key
// it was given opens what the database holds — including a server whose only sealed values
// are settings.
func (s *Store) CheckSealedSetting() error {
	var k, v string
	err := s.db.QueryRow(`SELECT key, value FROM settings WHERE value LIKE ? LIMIT 1`, sealedPrefix+"%").Scan(&k, &v)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := s.unseal("settings."+k, v); err != nil {
		return fmt.Errorf("the vault key doesn't open the stored settings: %w", err)
	}
	return nil
}
