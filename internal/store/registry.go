package store

import (
	"encoding/json"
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
	if err := s.PutSecret(projectID, RegistryLoginPrefix+host, string(b), ScopeRegistry); err != nil {
		return err
	}
	return s.bumpRegistryGen(projectID)
}

// DeleteRegistryLogin removes the project's login for host (none there: nothing) and moves the
// project's registry generation on.
func (s *Store) DeleteRegistryLogin(projectID, host string) error {
	s.mu.Lock()
	_, err := s.db.Exec(`DELETE FROM secrets WHERE project_id=? AND name=? AND scope=?`, projectID, RegistryLoginPrefix+host, ScopeRegistry)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return s.bumpRegistryGen(projectID)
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

func (s *Store) bumpRegistryGen(projectID string) error {
	n := max(s.RegistryGen(projectID)+1, time.Now().UnixNano())
	return s.SetSetting("registry_gen:"+projectID, strconv.FormatInt(n, 10))
}
