package store

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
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
	// TokenIssued: when this token's 90 days began (0: never connected since token rotation
	// began, or enrolled before it and not yet re-helloed). The clients show the rotation date.
	TokenIssued int64 `json:"token_issued,omitempty"`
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

const machineCols = `id,name,labels,capacity,state,info,created,last_seen,price,docker_no_vm,docker_cache_max,token_issued`

func scanMachine(sc interface{ Scan(...any) error }) (*Machine, error) {
	var m Machine
	var labels, info string
	if err := sc.Scan(&m.ID, &m.Name, &labels, &m.Capacity, &m.State, &info, &m.Created, &m.LastSeen, &m.Price, &m.DockerNoVM, &m.DockerCacheMax, &m.TokenIssued); err != nil {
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

// MachineByToken finds a machine by its token: the current one, or the one it replaced within
// its rotation window. viaPrev says which matched — the replaced one: hello tells that machine
// to rotate (it carries a token whose answer may have been lost), and the rotation retry is
// bound to the nonce the rotation started with. Two indexed lookups, so the replaced token's
// window doesn't scan the table.
func (s *Store) MachineByToken(token string) (*Machine, bool, error) {
	h := tokenHash(token)
	m, err := scanMachine(s.db.QueryRow(`SELECT `+machineCols+` FROM machines WHERE token_hash=?`, h))
	if err == nil {
		return m, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, false, err
	}
	m, err = scanMachine(s.db.QueryRow(`SELECT `+machineCols+` FROM machines WHERE token_prev=? AND token_prev_until>?`, h, now()))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, ErrNotFound
	}
	if err != nil {
		return nil, false, err
	}
	return m, true, nil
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

// tokenHash is how a machine's token is kept: only its hash (the sealed token_pending holds
// the newest one for its rotation window alone, and is blanked once the window passes).
func tokenHash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

// MachineRotateWindow is how long a machine token rotation is idempotent, and how long the
// token it replaces keeps working: a rotation whose answer was lost gets the same token on
// retry, and a rotation in flight isn't cut off mid-way.
const MachineRotateWindow = 10 * time.Minute

// IssueMachineToken gives a machine a new token, shown once: its token's 90 days start now,
// and the new one is kept sealed for the rotation window (a retry of the rotation, carrying
// the nonce it started with, gets the same token). keepOld: the agent's own rotation — the
// token it replaces keeps working for the window, so a rotation in flight isn't cut off. An
// Owner's rotation ends it at once (the Owner is replacing it: the machine has to pick the
// new one up). nonce is the rotation id the machine's attempt started with ("" : an Owner's
// rotation, which has no retry to bind).
func (s *Store) IssueMachineToken(id string, keepOld bool, nonce string) (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	token := "sbm_" + hex.EncodeToString(b)
	s.mu.Lock()
	defer s.mu.Unlock()
	var old string
	if err := s.db.QueryRow(`SELECT token_hash FROM machines WHERE id=?`, id).Scan(&old); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrNotFound
		}
		return "", err
	}
	if old == "" {
		return "", errors.New("this machine has no token") // "this machine" enrols without one
	}
	if strings.HasPrefix(old, "unusable:") {
		return "", errors.New("this machine doesn't use a token")
	}
	t := now()
	prev, prevUntil := "", int64(0)
	if keepOld {
		prev, prevUntil = old, t+MachineRotateWindow.Milliseconds()
	}
	_, err := s.db.Exec(`UPDATE machines SET token_hash=?, token_prev=?, token_prev_until=?, token_pending=?, token_pending_at=?, token_pending_nonce=?, token_issued=? WHERE id=?`,
		tokenHash(token), prev, prevUntil, s.seal("machines.token_pending", token), t, nonce, t, id)
	return token, err
}

// PendingMachineToken is the token a rotation issued within its window (so a retry of the
// rotation gets the same token), when there is one. A window that has passed blanks the sealed
// token: once no retry can ask for one, the database holds the hash, not a working token.
func (s *Store) PendingMachineToken(id string) (string, bool, error) {
	var sealed string
	var at int64
	if err := s.db.QueryRow(`SELECT token_pending, token_pending_at FROM machines WHERE id=?`, id).Scan(&sealed, &at); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, ErrNotFound
		}
		return "", false, err
	}
	if sealed == "" || at == 0 {
		return "", false, nil
	}
	if now()-at > MachineRotateWindow.Milliseconds() {
		s.blankMachineTokenPending(id)
		return "", false, nil
	}
	v, err := s.unseal("machines.token_pending", sealed)
	if err != nil {
		return "", false, err
	}
	return v, true, nil
}

// PendingMachineNonce is the rotation id the pending token was issued for ("" : none — an
// Owner's rotation, or none in flight).
func (s *Store) PendingMachineNonce(id string) (string, error) {
	var v string
	if err := s.db.QueryRow(`SELECT token_pending_nonce FROM machines WHERE id=?`, id).Scan(&v); err != nil {
		return "", err
	}
	return v, nil
}

func (s *Store) blankMachineTokenPending(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.db.Exec(`UPDATE machines SET token_pending='', token_pending_at=0, token_pending_nonce='' WHERE id=?`, id)
}

// BlankExpiredMachineTokens blanks the sealed rotation tokens whose window has passed, at a
// start (the sweep a running server's PendingMachineToken does lazily): no working machine
// token outlives its window in the database.
func (s *Store) BlankExpiredMachineTokens() {
	_, _ = s.db.Exec(`UPDATE machines SET token_pending='', token_pending_at=0, token_pending_nonce='' WHERE token_pending!='' AND token_pending_at>0 AND token_pending_at<?`,
		now()-MachineRotateWindow.Milliseconds())
}

// StampMachineTokenIssued starts a machine enrolled before token rotation on the scheme: its
// token's 90 days begin at its first hello under it. Machines without a usable token (this
// machine) are left alone.
func (s *Store) StampMachineTokenIssued(id string) error {
	_, err := s.db.Exec(`UPDATE machines SET token_issued=? WHERE id=? AND token_issued=0 AND token_hash!='' AND token_hash NOT LIKE 'unusable:%'`, now(), id)
	return err
}

// MachineTokenIssued is when a machine's token was issued (0 before token rotation began).
func (s *Store) MachineTokenIssued(id string) (int64, error) {
	var v int64
	if err := s.db.QueryRow(`SELECT token_issued FROM machines WHERE id=?`, id).Scan(&v); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, ErrNotFound
		}
		return 0, err
	}
	return v, nil
}
