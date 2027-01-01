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
	// TokenPending: a rotation's new token is still kept sealed (its window open, its token
	// not used yet). The machine gate blanks it at the token's first use (never sent).
	TokenPending bool `json:"-"`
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
	// Provider is the Docker app whose VM runs its chats ("docker-desktop"), on a Mac.
	Provider string `json:"provider,omitempty"`
	// Cant is what this kind of machine can never run, whatever is set up on it, by resource
	// kind, and why: placement skips it for chats that need it.
	Cant map[string]string `json:"cant,omitempty"`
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
	Latest      string `json:"latest,omitempty"`
	LiveRestore bool   `json:"live_restore"`
	Rootless    bool   `json:"rootless,omitempty"`
	// NoCeiling: the chats' slice has no memory ceiling there and only root can set it. Read on
	// the computer itself, for its notices: never sent.
	NoCeiling bool           `json:"-"`
	Notices   []DockerNotice `json:"notices,omitempty"`
}

// DockerNotice is one thing to fix about a computer's Docker: what to say, the root command
// that fixes it on that computer (to copy; "" when there is none), and the how-to's part.
type DockerNotice struct {
	Text    string `json:"text"`
	Command string `json:"command,omitempty"`
	Docs    string `json:"docs,omitempty"`
}

const machineCols = `id,name,labels,capacity,state,info,created,last_seen,price,docker_no_vm,docker_cache_max,token_issued,token_pending!=''`

func scanMachine(sc interface{ Scan(...any) error }) (*Machine, error) {
	var m Machine
	var labels, info string
	if err := sc.Scan(&m.ID, &m.Name, &labels, &m.Capacity, &m.State, &info, &m.Created, &m.LastSeen, &m.Price, &m.DockerNoVM, &m.DockerCacheMax, &m.TokenIssued, &m.TokenPending); err != nil {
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
	token, err := newMachineToken()
	if err != nil {
		return nil, "", err
	}
	if labels == nil {
		labels = []string{}
	}
	m := &Machine{ID: NewID("mc_"), Name: name, Labels: labels, Capacity: capacity, State: "active", Created: now()}
	lj, _ := json.Marshal(labels)
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = s.db.Exec(`INSERT INTO machines(id,name,token_hash,labels,capacity,state,created) VALUES(?,?,?,?,?,?,?)`,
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
// the newest one a machine's own rotation issued, until its first use or its window's end).
func tokenHash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

// MachineRotateWindow is how long a machine's own token rotation is idempotent (a rotation
// whose answer was lost gets the same token on retry, with the rotation id it started with),
// and how long the token it replaces still serves hello and the rotation — the routes a machine
// that missed the answer learns of the new token on. Every other route refuses it at once.
const MachineRotateWindow = 10 * time.Minute

// The refusals of a machine's own rotation (RotateOwnMachineToken). Each is a sign the token
// is held by someone besides the machine, and the control plane tells the Owner.
var (
	// ErrRotationInFlight: a rotation is in flight for this machine under another rotation id:
	// the pending token answers only the rotation that asked for it, so a thief holding the
	// replaced token can't keep pace with the machine's rotations.
	ErrRotationInFlight = errors.New("a rotation is in flight for this machine")
	// ErrTokenReplaced: the token presented was already replaced, and the rotation that
	// replaced it isn't this one (its new token was used, or another id started it).
	ErrTokenReplaced = errors.New("this machine's token was already replaced")
	// ErrRotationNotDue: the token isn't due to rotate (a machine rotates only when its hello
	// or a route says so).
	ErrRotationNotDue = errors.New("this machine's token doesn't need rotating yet")
)

// IssueMachineToken is an Owner's rotation: a new token, shown once, its 90 days starting now.
// The old token ends at once (the Owner is replacing it: the machine has to pick the new one
// up), and nothing is kept for a retry — no machine asked for this token, so nothing could
// fetch it again: only its hash is stored.
func (s *Store) IssueMachineToken(id string) (string, error) {
	token, err := newMachineToken()
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var old string
	if err := s.db.QueryRow(`SELECT token_hash FROM machines WHERE id=?`, id).Scan(&old); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrNotFound
		}
		return "", err
	}
	if err := usableMachineToken(old); err != nil {
		return "", err
	}
	_, err = s.db.Exec(`UPDATE machines SET token_hash=?, token_prev='', token_prev_until=0, token_pending='', token_pending_at=0, token_pending_nonce='', token_issued=? WHERE id=?`,
		tokenHash(token), now(), id)
	return token, err
}

// RotateOwnMachineToken is a machine's own rotation, checked and issued in one locked step (so
// two rotations can't both pass the checks and both issue). presented is the token the request
// carried (the current one, or the one a rotation replaced within its window), nonce the
// rotation id the machine's attempt started with, and dueBefore the issue time a token must be
// older than to rotate (its last week, or the grace: unix ms). In order:
//   - a rotation in flight with this rotation id: its token again (retry true) — the answer
//     was lost, and the machine asks again, perhaps on the token it replaced;
//   - one in flight under another id: ErrRotationInFlight;
//   - presented isn't the current token (it was replaced, and the new one is in use):
//     ErrTokenReplaced;
//   - the current token isn't due: ErrRotationNotDue;
//   - otherwise a new token, kept sealed for the window (a retry gets it) until its first use
//     blanks it (ConfirmMachineToken); the replaced one serves hello and the rotation for the
//     window.
func (s *Store) RotateOwnMachineToken(id, presented, nonce string, dueBefore int64) (token string, retry bool, err error) {
	if nonce == "" {
		return "", false, errors.New("a machine's rotation carries its rotation id")
	}
	fresh, err := newMachineToken()
	if err != nil {
		return "", false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var cur, sealed, pendNonce string
	var pendAt, issued int64
	if err := s.db.QueryRow(`SELECT token_hash, token_pending, token_pending_at, token_pending_nonce, token_issued FROM machines WHERE id=?`, id).
		Scan(&cur, &sealed, &pendAt, &pendNonce, &issued); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, ErrNotFound
		}
		return "", false, err
	}
	if err := usableMachineToken(cur); err != nil {
		return "", false, err
	}
	t := now()
	if sealed != "" && pendAt > 0 {
		if t-pendAt <= MachineRotateWindow.Milliseconds() {
			if pendNonce != nonce {
				return "", false, ErrRotationInFlight
			}
			v, err := s.unseal("machines.token_pending", sealed)
			if err != nil {
				return "", false, err
			}
			return v, true, nil
		}
		// its window passed: no retry can ask for it now
		if _, err := s.db.Exec(`UPDATE machines SET token_pending='', token_pending_at=0, token_pending_nonce='' WHERE id=?`, id); err != nil {
			return "", false, err
		}
	}
	if tokenHash(presented) != cur {
		return "", false, ErrTokenReplaced
	}
	if issued == 0 || issued >= dueBefore {
		return "", false, ErrRotationNotDue
	}
	_, err = s.db.Exec(`UPDATE machines SET token_hash=?, token_prev=?, token_prev_until=?, token_pending=?, token_pending_at=?, token_pending_nonce=?, token_issued=? WHERE id=?`,
		tokenHash(fresh), cur, t+MachineRotateWindow.Milliseconds(), s.seal("machines.token_pending", fresh), t, nonce, t, id)
	if err != nil {
		return "", false, err
	}
	return fresh, false, nil
}

// ConfirmMachineToken blanks the sealed copy of a machine's new token at its first use: the
// machine has it, so no retry needs it, and the database holds its hash alone again. token is
// the one the request carried: only its own pending copy is blanked (never a newer rotation's).
func (s *Store) ConfirmMachineToken(id, token string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE machines SET token_pending='', token_pending_at=0, token_pending_nonce='' WHERE id=? AND token_hash=? AND token_pending!=''`,
		id, tokenHash(token))
	return err
}

// BlankExpiredMachineTokens blanks the sealed rotation tokens whose window has passed unused:
// at a start, and by the server's periodic housekeeping (every 10 minutes), so no working
// machine token outlives its window in the database (or in a backup taken meanwhile) by more
// than that.
func (s *Store) BlankExpiredMachineTokens() {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.db.Exec(`UPDATE machines SET token_pending='', token_pending_at=0, token_pending_nonce='' WHERE token_pending!='' AND token_pending_at<?`,
		now()-MachineRotateWindow.Milliseconds())
}

// StampMachineTokenIssued starts the 90 days of a token that has none yet: a machine enrolled
// before token rotation (at its first request since the upgrade), or a newly enrolled one (at
// its first request). A rotated token's days start at its issue instead. Machines without a
// usable token (this machine) are left alone.
func (s *Store) StampMachineTokenIssued(id string) error {
	_, err := s.db.Exec(`UPDATE machines SET token_issued=? WHERE id=? AND token_issued=0 AND token_hash!='' AND token_hash NOT LIKE 'unusable:%'`, now(), id)
	return err
}

func newMachineToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "sbm_" + hex.EncodeToString(b), nil
}

// usableMachineToken: a machine's stored token hash is one a rotation may replace.
func usableMachineToken(hash string) error {
	if hash == "" {
		return errors.New("this machine has no token") // "this machine" enrols without one
	}
	if strings.HasPrefix(hash, "unusable:") {
		return errors.New("this machine doesn't use a token")
	}
	return nil
}
