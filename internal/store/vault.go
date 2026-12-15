package store

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Credentials (provider keys, project secrets, Git connection secrets) are stored encrypted
// with AES-256-GCM under a key kept in its own file beside the database, so a copy of the
// database alone (a backup, a synced folder) reveals none of them. Each value is bound to
// its column, so values can't be swapped between places.

const sealedPrefix = "enc1:"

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
	s.aead = gcm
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
			s.aead = nil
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
	return nil
}

var sealedColumns = []struct{ table, col string }{{"providers", "api_key"}, {"secrets", "value"}, {"connections", "secret"},
	{"mcp_servers", "client"}, {"mcp_servers", "credential"}}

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

// seal encrypts a value for a column ("table.col"); empty stays empty. Without a key (tests)
// values are stored as they are.
func (s *Store) seal(where, v string) string {
	if s.aead == nil || v == "" {
		return v
	}
	nonce := make([]byte, s.aead.NonceSize())
	_, _ = rand.Read(nonce)
	return sealedPrefix + base64.StdEncoding.EncodeToString(s.aead.Seal(nonce, nonce, []byte(v), []byte(where)))
}

func (s *Store) unseal(where, v string) (string, error) {
	enc, ok := strings.CutPrefix(v, sealedPrefix)
	if !ok {
		return v, nil // stored before encryption (encrypted on the next start)
	}
	if s.aead == nil {
		return "", fmt.Errorf("%s is encrypted but the vault key isn't loaded", where)
	}
	b, err := base64.StdEncoding.DecodeString(enc)
	if err != nil || len(b) < s.aead.NonceSize() {
		return "", fmt.Errorf("%s: damaged encrypted value", where)
	}
	out, err := s.aead.Open(nil, b[:s.aead.NonceSize()], b[s.aead.NonceSize():], []byte(where))
	if err != nil {
		return "", fmt.Errorf("%s: can't decrypt (wrong vault key?)", where)
	}
	return string(out), nil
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
