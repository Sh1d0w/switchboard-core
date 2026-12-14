package store

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
)

// Machines run chat containers for the control plane. "local" (this machine) is built in;
// others enrol with their own token (only its hash is stored) and can be drained (no new
// chats) before they are removed.

const LocalMachine = "local"

type Machine struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Labels   []string `json:"labels"`
	Capacity int      `json:"capacity"` // chats it runs at once before others are preferred
	State    string   `json:"state"`    // active | draining
	Price    float64  `json:"price"`    // what it costs per hour, in the user's currency (0: nothing extra)
	// DockerNoVM: Docker for agents runs without a VM (the compose tier, weaker isolation)
	// where the machine has no KVM; its owner turns it on (off by default)
	DockerNoVM bool `json:"docker_no_vm"`
	// DockerCacheMax: how much its registry cache keeps, in bytes (0: the default, 20 GiB)
	DockerCacheMax int64       `json:"docker_cache_max"`
	Info           MachineInfo `json:"info"` // what it reported when it connected
	Created        int64       `json:"created"`
	LastSeen       int64       `json:"last_seen"`
}

type MachineInfo struct {
	Hostname string `json:"hostname,omitempty"`
	OS       string `json:"os,omitempty"`
	Arch     string `json:"arch,omitempty"`
	CPUs     int    `json:"cpus,omitempty"`
	MemoryMB int64  `json:"memory_mb,omitempty"`
	Version  string `json:"version,omitempty"` // the runner and protocol (core.Version)
	Build    string `json:"build,omitempty"`   // the binary's version (core.Build)
	// TailscaleVersion is the Tailscale installed here, reported by the machine's agent
	// (core.TailscaleVersion); empty when there is none, it can't be read, or the machine
	// is not on Tailscale. The control plane reads its own for "This machine".
	TailscaleVersion string `json:"tailscale_version,omitempty"`
	// Docker is its Docker when it said hello (the machines list shows a newer reading)
	Docker *DockerHost `json:"docker,omitempty"`
}

// DockerHost is the Docker a computer runs chats with: its version, where it came from, and
// what Set up again would change there (Notices, for the machines list): core.ReadDockerHost.
type DockerHost struct {
	Version string `json:"version"`
	// Source: "ce" (Docker's own packages), "distro" (the distribution's: Debian's and
	// Ubuntu's docker.io, Fedora's moby-engine, Arch's docker), "other" (a static install,
	// Docker Desktop, a snap…), "" (unknown)
	Source  string `json:"source,omitempty"`
	Package string `json:"package,omitempty"` // the package dockerd came with
	// Pacman: that package is pacman's (Arch's docker is the setup's choice there, where an
	// rpm distribution's package of the same name is one the setup moves to Docker CE). Read
	// on the computer itself, for its notices: never sent.
	Pacman bool `json:"-"`
	// Latest is Docker CE's newest version the package manager knows of, when it's newer
	// than this one (an update Set up again would install)
	Latest      string         `json:"latest,omitempty"`
	LiveRestore bool           `json:"live_restore"`
	Rootless    bool           `json:"rootless,omitempty"`
	Notices     []DockerNotice `json:"notices,omitempty"`
}

// DockerNotice is one thing to fix about a computer's Docker: what to say, the root command
// that fixes it on that computer (to copy; "" when there is none), and the how-to's part.
type DockerNotice struct {
	Text    string `json:"text"`
	Command string `json:"command,omitempty"`
	Docs    string `json:"docs,omitempty"`
}

const machineCols = `id,name,labels,capacity,state,info,created,last_seen,price,docker_no_vm,docker_cache_max`

func scanMachine(sc interface{ Scan(...any) error }) (*Machine, error) {
	var m Machine
	var labels, info string
	if err := sc.Scan(&m.ID, &m.Name, &labels, &m.Capacity, &m.State, &info, &m.Created, &m.LastSeen, &m.Price, &m.DockerNoVM, &m.DockerCacheMax); err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(labels), &m.Labels)
	_ = json.Unmarshal([]byte(info), &m.Info)
	if m.Labels == nil {
		m.Labels = []string{}
	}
	return &m, nil
}

// CreateMachine enrols a machine and returns its token (shown once).
func (s *Store) CreateMachine(name string, labels []string, capacity int) (*Machine, string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, "", err
	}
	token := "sbm_" + hex.EncodeToString(b)
	if labels == nil {
		labels = []string{}
	}
	m := &Machine{ID: NewID("mc_"), Name: name, Labels: labels, Capacity: capacity, State: "active", Created: now()}
	lj, _ := json.Marshal(labels)
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO machines(id,name,token_hash,labels,capacity,state,created) VALUES(?,?,?,?,?,?,?)`,
		m.ID, m.Name, tokenHash(token), string(lj), m.Capacity, m.State, m.Created)
	return m, token, err
}

func (s *Store) MachineByToken(token string) (*Machine, error) {
	m, err := scanMachine(s.db.QueryRow(`SELECT `+machineCols+` FROM machines WHERE token_hash=?`, tokenHash(token)))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return m, err
}

func (s *Store) Machine(id string) (*Machine, error) {
	m, err := scanMachine(s.db.QueryRow(`SELECT `+machineCols+` FROM machines WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return m, err
}

func (s *Store) Machines() ([]Machine, error) {
	rows, err := s.db.Query(`SELECT ` + machineCols + ` FROM machines ORDER BY created`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Machine{}
	for rows.Next() {
		m, err := scanMachine(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *m)
	}
	return out, rows.Err()
}

// UpdateMachine sets a machine's name, labels, capacity, state, price, Docker without a VM
// and registry cache size.
func (s *Store) UpdateMachine(m *Machine) error {
	lj, _ := json.Marshal(m.Labels)
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`UPDATE machines SET name=?, labels=?, capacity=?, state=?, price=?, docker_no_vm=?, docker_cache_max=? WHERE id=?`,
		m.Name, string(lj), m.Capacity, m.State, m.Price, m.DockerNoVM, m.DockerCacheMax, m.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// MachineSeen records a connection (and what the machine reported about itself).
func (s *Store) MachineSeen(id string, info MachineInfo) error {
	ij, _ := json.Marshal(info)
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE machines SET info=?, last_seen=? WHERE id=?`, string(ij), now(), id)
	return err
}

// DeleteMachine removes a machine from the pool. Its token's hash is kept (removed_machines),
// so its agent, when it next connects, is told it was removed and uninstalls itself, rather
// than taken for one this control plane never knew (which only stops).
func (s *Store) DeleteMachine(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT OR REPLACE INTO removed_machines(token_hash,id,name,removed)
		SELECT token_hash,id,name,? FROM machines WHERE id=? AND id!=?`, now(), id, LocalMachine); err != nil {
		return err
	}
	// chats placed there keep its id: their home is gone, so they move (and start fresh)
	if _, err := tx.Exec(`DELETE FROM machines WHERE id=?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// RemovedMachine is the machine a token belonged to, when it was removed from the pool.
func (s *Store) RemovedMachine(token string) (id, name string, err error) {
	err = s.db.QueryRow(`SELECT id,name FROM removed_machines WHERE token_hash=?`, tokenHash(token)).Scan(&id, &name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrNotFound
	}
	return id, name, err
}

// SetThreadMachine records where a chat runs.
func (s *Store) SetThreadMachine(threadID, machineID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE threads SET machine_id=? WHERE id=?`, machineID, threadID)
	return err
}

// CreateLocalMachine adds "this machine" to the pool (it needs no token).
func (s *Store) CreateLocalMachine(capacity int) error {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT OR IGNORE INTO machines(id,name,token_hash,labels,capacity,state,created) VALUES(?,?,?,?,?,?,?)`,
		LocalMachine, "This machine", "unusable:"+hex.EncodeToString(b), "[]", capacity, "active", now())
	return err
}

// tokenHash is how a machine's token is kept: only its hash.
func tokenHash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}
