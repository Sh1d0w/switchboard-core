package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
)

// A project's registry logins are project secrets of the scope "registry": one per registry
// host (normalised by the caller as the image cache names registries), named
// "registry:<host>" (no environment variable can have that name), its value the username and
// the password, sealed like every secret. They never reach a chat's environment, its start
// hook or an image build: those take the scopes chat, start and build only.

// ScopeRegistry is the secrets' scope of registry logins.
const ScopeRegistry = "registry"

// RegistryLoginPrefix starts a registry login's secret name.
const RegistryLoginPrefix = "registry:"

// RegistryLogin is a project's login for one registry. Password is never sent to an app.
type RegistryLogin struct {
	Host     string `json:"host"`
	Username string `json:"username"`
	Password string `json:"-"`
}

type registryValue struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// RegistrySecretValues is what a registry login's sealed value holds as secrets (for
// masking): the password (the value itself when it can't be read) and, when the password is
// a service account's JSON key, the private key in it as it is once read (the key file has
// it on one line, its line ends written out).
func RegistrySecretValues(value string) []string {
	var v registryValue
	if json.Unmarshal([]byte(value), &v) != nil {
		return []string{value}
	}
	out := []string{v.Password}
	var key struct {
		PrivateKey string `json:"private_key"`
	}
	if strings.HasPrefix(strings.TrimSpace(v.Password), "{") && json.Unmarshal([]byte(v.Password), &key) == nil && key.PrivateKey != "" {
		out = append(out, key.PrivateKey)
	}
	return out
}

// PutRegistryLogin sets the project's login for host (replacing one there) and moves the
// project's registry generation on.
func (s *Store) PutRegistryLogin(projectID, host, username, password string) error {
	b, err := json.Marshal(registryValue{username, password})
	if err != nil {
		return err
	}
	// the seal happens under the store's lock, in the same hold as the write: a rotation
	// in between would leave the login sealed under the retired key, which nothing reads
	// again.
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.changeRegistryLogins(projectID, `INSERT INTO secrets(project_id,name,value,scope) VALUES(?,?,?,?)
	  ON CONFLICT(project_id,name) DO UPDATE SET value=excluded.value, scope=excluded.scope`,
		projectID, RegistryLoginPrefix+host, s.seal("secrets.value", string(b)), ScopeRegistry)
}

// DeleteRegistryLogin removes the project's login for host (none there: nothing) and moves the
// project's registry generation on.
func (s *Store) DeleteRegistryLogin(projectID, host string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.changeRegistryLogins(projectID, `DELETE FROM secrets WHERE project_id=? AND name=? AND scope=?`,
		projectID, RegistryLoginPrefix+host, ScopeRegistry)
}

// changeRegistryLogins makes a change to the project's logins and moves its registry
// generation on, both or neither: a changed set under the generation a machine already holds
// would never be sent to it. The caller holds s.mu.
func (s *Store) changeRegistryLogins(projectID, change string, args ...any) error {
	defer s.credentialsChanged()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(change, args...); err != nil {
		return err
	}
	var was string
	if err := tx.QueryRow(`SELECT value FROM settings WHERE key=?`, "registry_gen:"+projectID).Scan(&was); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	gen, _ := strconv.ParseInt(was, 10, 64)
	gen = max(gen+1, time.Now().UnixNano())
	if _, err := tx.Exec(`INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		"registry_gen:"+projectID, strconv.FormatInt(gen, 10)); err != nil {
		return err
	}
	return tx.Commit()
}

// RegistryLogins is the project's registry logins, by host, with their passwords.
func (s *Store) RegistryLogins(projectID string) ([]RegistryLogin, error) {
	secs, err := s.Secrets(projectID)
	if err != nil {
		return nil, err
	}
	out := []RegistryLogin{}
	for _, x := range secs {
		host, ok := strings.CutPrefix(x.Name, RegistryLoginPrefix)
		if x.Scope != ScopeRegistry || !ok {
			continue
		}
		var v registryValue
		if json.Unmarshal([]byte(x.Value), &v) != nil {
			continue
		}
		out = append(out, RegistryLogin{Host: host, Username: v.Username, Password: v.Password})
	}
	return out, nil
}

// RegistryLoginProjects lists the projects that hold at least one registry login.
func (s *Store) RegistryLoginProjects() ([]string, error) {
	rows, err := s.db.Query(`SELECT DISTINCT project_id FROM secrets WHERE scope=? ORDER BY project_id`, ScopeRegistry)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// RegistryGen is the project's registry generation: it moves on with each change of its
// logins, and never back (kept, so a restart of the control plane can't give a new set the
// number an old one had on a machine). 0: never changed.
func (s *Store) RegistryGen(projectID string) int64 {
	n, _ := strconv.ParseInt(s.Setting("registry_gen:"+projectID), 10, 64)
	return n
}
