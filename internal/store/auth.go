package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

// ---------- device auth: paired devices, pairing codes, confirmations and the audit ----------
//
// The control plane's clients pair: each device gets its own token (shown once, stored only as
// a SHA-256 hash), and a pairing code (hashed, single use, short-lived) carries the access a
// new device gets. High-risk changes need a confirmation bound to their method, path and body.
// Everything that happens is recorded in auth_audit. (docs/site/concepts/security-model.md)

const authSchema = `
CREATE TABLE IF NOT EXISTS client_devices(
  id TEXT PRIMARY KEY, name TEXT NOT NULL, kind TEXT NOT NULL DEFAULT '',
  scope TEXT NOT NULL DEFAULT 'device', caps TEXT NOT NULL DEFAULT '[]',
  token_hash TEXT NOT NULL UNIQUE, created INTEGER NOT NULL,
  last_seen INTEGER NOT NULL DEFAULT 0, revoked_at INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS client_devices_scope ON client_devices(scope, revoked_at);
CREATE TABLE IF NOT EXISTS pairing_codes(
  code_hash TEXT PRIMARY KEY, scope TEXT NOT NULL, caps TEXT NOT NULL DEFAULT '[]',
  created INTEGER NOT NULL, expires_at INTEGER NOT NULL,
  used_at INTEGER NOT NULL DEFAULT 0, used_by TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS auth_confirmations(
  id TEXT PRIMARY KEY, device_id TEXT NOT NULL DEFAULT '', purpose TEXT NOT NULL,
  method TEXT NOT NULL, path TEXT NOT NULL, body_sha256 TEXT NOT NULL,
  status TEXT NOT NULL DEFAULT 'pending', expires_at INTEGER NOT NULL,
  answered_by TEXT NOT NULL DEFAULT '', answered_at INTEGER NOT NULL DEFAULT 0,
  created INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS auth_confirmations_status ON auth_confirmations(status, expires_at);
CREATE TABLE IF NOT EXISTS auth_confirm_tokens(
  token_hash TEXT PRIMARY KEY, confirmation_id TEXT NOT NULL, device_id TEXT NOT NULL,
  method TEXT NOT NULL, path TEXT NOT NULL, body_sha256 TEXT NOT NULL,
  created INTEGER NOT NULL, expires_at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS auth_audit(
  id INTEGER PRIMARY KEY AUTOINCREMENT, ts INTEGER NOT NULL, device_id TEXT NOT NULL DEFAULT '',
  action TEXT NOT NULL, target TEXT NOT NULL DEFAULT '', outcome TEXT NOT NULL DEFAULT '',
  ip TEXT NOT NULL DEFAULT '');
CREATE INDEX IF NOT EXISTS auth_audit_ts ON auth_audit(ts DESC);
`

// Auth settings (the settings table).
const (
	AuthModeKey           = "auth_mode"         // locked | optional | grace | enforced
	AuthGraceUntilKey     = "auth_grace_until"  // ms; when the grace period was planned to end
	AuthBootstrapKey      = "auth_bootstrap_at" // ms; when the bootstrap secret was minted
	AuthBootstrapHashK    = "auth_bootstrap_hash"
	VaultKeyIDKey         = "vault_key_id"          // fingerprint of the vault key in use
	VaultExportedKey      = "vault_exported_at"     // ms; the last .sbvk export prepared
	VaultExportedKeyIDKey = "vault_exported_key_id" // fingerprint the last export covered (staleness after a rotation)
	VaultRotatingKey      = "vault_rotating"        // fingerprint of a rotation's new key, while it's under way
)

// AuthDevice is a paired device.
type AuthDevice struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Kind      string   `json:"kind"`
	Scope     string   `json:"scope"` // owner | device
	Caps      []string `json:"caps"`
	Created   int64    `json:"created"`
	LastSeen  int64    `json:"last_seen"`
	RevokedAt int64    `json:"revoked_at"`
}

// CanApprove says whether a device has the approve capability: it may answer the agents'
// approvals and the grant-bearing questions (POST /inbox/{id}/answer). It is not a confirmer:
// confirmation cards and confirm tokens are the Owner scope's alone.
func (d *AuthDevice) CanApprove() bool {
	if d == nil {
		return false
	}
	for _, c := range d.Caps {
		if c == "approve" {
			return true
		}
	}
	return false
}

// IsOwner says whether a device has the owner scope.
func (d *AuthDevice) IsOwner() bool { return d != nil && d.Scope == "owner" }

// AuthTokenHash is the hash a token is stored and looked up by.
func AuthTokenHash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

func scanAuthDevice(row *sql.Row) (*AuthDevice, error) {
	var d AuthDevice
	var caps string
	err := row.Scan(&d.ID, &d.Name, &d.Kind, &d.Scope, &caps, &d.Created, &d.LastSeen, &d.RevokedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(caps), &d.Caps)
	if d.Caps == nil {
		d.Caps = []string{}
	}
	return &d, nil
}

const authDeviceCols = `id, name, kind, scope, caps, created, last_seen, revoked_at`

// CreateAuthDevice adds a device (tokenHash is of its token, shown once to the caller).
func (s *Store) CreateAuthDevice(id, name, kind, scope string, caps []string, tokenHash string) (*AuthDevice, error) {
	if caps == nil {
		caps = []string{}
	}
	c, err := json.Marshal(caps)
	if err != nil {
		return nil, err
	}
	if scope == "" {
		scope = "device"
	}
	_, err = s.db.Exec(`INSERT INTO client_devices(id,name,kind,scope,caps,token_hash,created) VALUES(?,?,?,?,?,?,?)`,
		id, name, kind, scope, string(c), tokenHash, now())
	if err != nil {
		return nil, err
	}
	return s.AuthDevice(id)
}

// AuthDevice is one device by id.
func (s *Store) AuthDevice(id string) (*AuthDevice, error) {
	return scanAuthDevice(s.db.QueryRow(`SELECT `+authDeviceCols+` FROM client_devices WHERE id=?`, id))
}

// AuthDevices lists the devices that have not been revoked, newest first.
func (s *Store) AuthDevices() ([]AuthDevice, error) {
	rows, err := s.db.Query(`SELECT ` + authDeviceCols + ` FROM client_devices WHERE revoked_at=0 ORDER BY created DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuthDevice
	for rows.Next() {
		var d AuthDevice
		var caps string
		if err := rows.Scan(&d.ID, &d.Name, &d.Kind, &d.Scope, &caps, &d.Created, &d.LastSeen, &d.RevokedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(caps), &d.Caps)
		if d.Caps == nil {
			d.Caps = []string{}
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// AuthDeviceByToken finds a device that has not been revoked by its token's hash.
func (s *Store) AuthDeviceByToken(tokenHash string) (*AuthDevice, error) {
	return scanAuthDevice(s.db.QueryRow(`SELECT `+authDeviceCols+` FROM client_devices WHERE token_hash=? AND revoked_at=0`, tokenHash))
}

// ErrLastOwner: the change would leave the server without an active Owner device (revoking or
// demoting the last one). Checked inside the change's own transaction, so two changes at
// once can't both pass a count that each of them makes stale.
var ErrLastOwner = errors.New("last_owner")

// AuthTouchDevice records that a device was seen (at most once a minute per device).
func (s *Store) AuthTouchDevice(id string) {
	_, _ = s.db.Exec(`UPDATE client_devices SET last_seen=? WHERE id=? AND (last_seen=0 OR last_seen<?)`, now(), id, now()-60000)
}

// endDeviceAccess ends what a revoked or demoted device left behind: the unused pairing codes
// it minted (a stolen Owner token mints them before it is cut off, and they would keep pairing
// new devices), the confirmations still alive on it (its approvals must not run requests it
// never saw; the pending cards it raised must not run on a leftover approval) and the confirm
// tokens it issued. Revoke and demote share it so both cut a device's leftovers the same way.
// It returns the ids of the device's cards that were still waiting (the caller tells the other
// Owners they ended, once the transaction commits).
func endDeviceAccess(tx *sql.Tx, deviceID string) ([]string, error) {
	if _, err := tx.Exec(`DELETE FROM pairing_codes WHERE created_by=? AND used_at=0`, deviceID); err != nil {
		return nil, err
	}
	ending, err := queryIDs(tx, `SELECT id FROM auth_confirmations WHERE device_id=? AND `+livePending, deviceID, now())
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE auth_confirmations SET status='denied' WHERE (answered_by=? AND status='approved') OR (device_id=? AND status IN ('pending','issued'))`, deviceID, deviceID); err != nil {
		return nil, err
	}
	_, err = tx.Exec(`DELETE FROM auth_confirm_tokens WHERE device_id=?`, deviceID)
	return ending, err
}

// livePending is the condition of a card still waiting for an answer (its argument: now()).
const livePending = `status='pending' AND expires_at>?`

func queryIDs(tx *sql.Tx, q string, args ...any) ([]string, error) {
	rows, err := tx.Query(q, args...)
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

// otherOwners counts the active Owner devices other than id (inside the caller's transaction).
func otherOwners(q interface {
	QueryRow(string, ...any) *sql.Row
}, id string) (int, error) {
	var n int
	err := q.QueryRow(`SELECT COUNT(*) FROM client_devices WHERE scope='owner' AND revoked_at=0 AND id!=?`, id).Scan(&n)
	return n, err
}

// RevokeAuthDeviceAndEndDevice marks a device revoked (its token stops working at once) and
// ends what it left behind, in one transaction: a revoke that died between the two would leave
// the codes and approvals of a device that no longer exists. The last active Owner is never
// revoked (ErrLastOwner): the count is read in the same locked transaction as the revoke.
func (s *Store) RevokeAuthDeviceAndEndDevice(id string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var scope string
	var revoked int64
	err = tx.QueryRow(`SELECT scope, revoked_at FROM client_devices WHERE id=?`, id).Scan(&scope, &revoked)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && revoked != 0) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if scope == "owner" {
		n, err := otherOwners(tx, id)
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, ErrLastOwner
		}
	}
	if _, err := tx.Exec(`UPDATE client_devices SET revoked_at=? WHERE id=? AND revoked_at=0`, now(), id); err != nil {
		return nil, err
	}
	ending, err := endDeviceAccess(tx, id)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return ending, nil
}

// ErrDeviceChanged: the device's scope or capabilities are no longer what the caller decided
// on (another change landed in between): nothing is changed, and the caller looks again. A
// conflict (409).
var ErrDeviceChanged error = deviceChangedError{}

type deviceChangedError struct{}

func (deviceChangedError) Error() string {
	return "this device was changed meanwhile: read it again and retry"
}
func (deviceChangedError) Is(target error) bool { return target == ErrConflict }

// UpdateAuthDevice changes a device's name, scope or capabilities in one locked transaction.
// seen is the device as the caller read it when it decided what the change needs (a
// confirmation for taking an Owner's power away, endAccess): a scope or capabilities that
// differ by now are ErrDeviceChanged and nothing is changed, so a change decided on a
// Device-scope device never lands on one promoted in between (nil: no check).
// endAccess also ends what the device left behind (endDeviceAccess: a device that loses its
// Owner scope or its approve capability loses its codes, cards and tokens with it), in the
// same transaction, and returns the ids of its cards that were still waiting. A change that takes the last active Owner's Owner scope away is refused
// (ErrLastOwner) and changes nothing: the count is read inside the transaction, so two
// demotions at once can't leave the server without an Owner.
func (s *Store) UpdateAuthDevice(id string, seen *AuthDevice, name *string, scope *string, caps *[]string, endAccess bool) (*AuthDevice, []string, error) {
	var c []byte
	if caps != nil {
		var err error
		if c, err = json.Marshal(*caps); err != nil {
			return nil, nil, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	var old, oldCaps string
	var revoked int64
	err = tx.QueryRow(`SELECT scope, caps, revoked_at FROM client_devices WHERE id=?`, id).Scan(&old, &oldCaps, &revoked)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && revoked != 0) {
		return nil, nil, ErrNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	if seen != nil {
		var curCaps []string
		_ = json.Unmarshal([]byte(oldCaps), &curCaps)
		if old != seen.Scope || !slices.Equal(curCaps, seen.Caps) {
			return nil, nil, ErrDeviceChanged
		}
	}
	if scope != nil && *scope != "owner" && old == "owner" {
		n, err := otherOwners(tx, id)
		if err != nil {
			return nil, nil, err
		}
		if n == 0 {
			return nil, nil, ErrLastOwner
		}
	}
	if name != nil {
		if _, err := tx.Exec(`UPDATE client_devices SET name=? WHERE id=?`, *name, id); err != nil {
			return nil, nil, err
		}
	}
	if scope != nil {
		if _, err := tx.Exec(`UPDATE client_devices SET scope=? WHERE id=?`, *scope, id); err != nil {
			return nil, nil, err
		}
	}
	if caps != nil {
		if _, err := tx.Exec(`UPDATE client_devices SET caps=? WHERE id=?`, string(c), id); err != nil {
			return nil, nil, err
		}
	}
	var ending []string
	if endAccess {
		if ending, err = endDeviceAccess(tx, id); err != nil {
			return nil, nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	d, err := scanAuthDevice(s.db.QueryRow(`SELECT `+authDeviceCols+` FROM client_devices WHERE id=?`, id))
	return d, ending, err
}

// CountAuthOwners says how many devices have not been revoked with the owner scope.
func (s *Store) CountAuthOwners() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM client_devices WHERE scope='owner' AND revoked_at=0`).Scan(&n)
	return n, err
}

// ClaimFirstOwner inserts the device only when no Owner device exists yet, and says whether it
// did: the check and the insert are one locked step, so two claims arriving together can't
// both make an Owner.
func (s *Store) ClaimFirstOwner(id, name, kind string, caps []string, tokenHash string) (bool, error) {
	if caps == nil {
		caps = []string{}
	}
	c, err := json.Marshal(caps)
	if err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM client_devices WHERE scope='owner' AND revoked_at=0`).Scan(&n); err != nil {
		return false, err
	}
	if n > 0 {
		return false, nil
	}
	_, err = s.db.Exec(`INSERT INTO client_devices(id,name,kind,scope,caps,token_hash,created) VALUES(?,?,?,?,?,?,?)`,
		id, name, kind, "owner", string(c), tokenHash, now())
	if err != nil {
		return false, err
	}
	return true, nil
}

// ---------- pairing codes ----------

// PairingCode is an unused pairing code's record (the code text itself is never stored).
type PairingCode struct {
	Scope     string   `json:"scope"`
	Caps      []string `json:"caps"`
	Created   int64    `json:"created"`
	ExpiresAt int64    `json:"expires_at"`
}

// PairingCodeByHash finds a code's record (constant time in practice: looked up by its hash).
func (s *Store) PairingCodeByHash(codeHash string) (*PairingCode, error) {
	var p PairingCode
	var caps string
	var used int64
	err := s.db.QueryRow(`SELECT scope, caps, created, expires_at, used_at FROM pairing_codes WHERE code_hash=?`, codeHash).
		Scan(&p.Scope, &caps, &p.Created, &p.ExpiresAt, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(caps), &p.Caps)
	if used != 0 {
		return nil, errors.New("this pairing code was already used")
	}
	if p.ExpiresAt < now() {
		return nil, errors.New("this pairing code has expired")
	}
	return &p, nil
}

// CreatePairingCode stores a code's hash (the text is shown to the caller once); createdBy is
// the device that minted it — revoking that device spends the codes it left (they would keep
// pairing new devices, Owner scope included, for up to an hour).
func (s *Store) CreatePairingCode(codeHash, scope string, caps []string, ttl time.Duration, createdBy string) error {
	if caps == nil {
		caps = []string{}
	}
	c, err := json.Marshal(caps)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO pairing_codes(code_hash,scope,caps,created,expires_at,created_by) VALUES(?,?,?,?,?,?)`,
		codeHash, scope, string(c), now(), now()+ttl.Milliseconds(), createdBy)
	return err
}

// UsePairingCode marks a code used by a device (single use).
func (s *Store) UsePairingCode(codeHash, deviceID string) error {
	res, err := s.db.Exec(`UPDATE pairing_codes SET used_at=?, used_by=? WHERE code_hash=? AND used_at=0`, now(), deviceID, codeHash)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("this pairing code was already used")
	}
	return nil
}

// PrunePairingCodes removes codes that expired or were used more than a day ago.
func (s *Store) PrunePairingCodes() {
	_, _ = s.db.Exec(`DELETE FROM pairing_codes WHERE expires_at < ? OR (used_at != 0 AND used_at < ?)`, now(), now()-86400000)
}

// ---------- confirmations ----------

// AuthConfirmation is a high-risk change's confirmation: a request one device made, bound to
// its method, path and body's hash, that another Owner device answers. A confirm token's
// issuance (POST /auth/confirm) is recorded as one too, in the "issued" state: nobody answers
// it and its id runs nothing — only its token does, once.
type AuthConfirmation struct {
	ID         string `json:"id"`
	DeviceID   string `json:"device_id"`
	Purpose    string `json:"purpose"`
	Method     string `json:"method"`
	Path       string `json:"path"`
	BodySHA256 string `json:"body_sha256"`
	Status     string `json:"status"` // pending | issued | approved | denied | expired | used | cancelled
	ExpiresAt  int64  `json:"expires_at"`
	AnsweredBy string `json:"answered_by"`
	AnsweredAt int64  `json:"answered_at"`
	Created    int64  `json:"created"`
}

// CreateAuthConfirmation stores a confirmation request (tokenHash stays "" until approved).
func (s *Store) CreateAuthConfirmation(id, deviceID, purpose, method, path, bodySHA256 string, ttl time.Duration) (*AuthConfirmation, error) {
	_, err := s.db.Exec(`INSERT INTO auth_confirmations(id,device_id,purpose,method,path,body_sha256,status,expires_at,created)
		VALUES(?,?,?,?,?,?,'pending',?,?)`, id, deviceID, purpose, method, path, bodySHA256, now()+ttl.Milliseconds(), now())
	if err != nil {
		return nil, err
	}
	return s.AuthConfirmation(id)
}

// ErrTooManyPending: the device already has the most cards it may have waiting.
var ErrTooManyPending = errors.New("too many pending confirmations")

// RaiseAuthConfirmation is CreateAuthConfirmation for a device that may have at most max cards
// waiting: the count and the insert are one locked step, so requests at once can't pass it.
func (s *Store) RaiseAuthConfirmation(id, deviceID, purpose, method, path, bodySHA256 string, ttl time.Duration, max int) (*AuthConfirmation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM auth_confirmations WHERE device_id=? AND `+livePending, deviceID, now()).Scan(&n); err != nil {
		return nil, err
	}
	if n >= max {
		return nil, ErrTooManyPending
	}
	if _, err := tx.Exec(`INSERT INTO auth_confirmations(id,device_id,purpose,method,path,body_sha256,status,expires_at,created)
		VALUES(?,?,?,?,?,?,'pending',?,?)`, id, deviceID, purpose, method, path, bodySHA256, now()+ttl.Milliseconds(), now()); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.AuthConfirmation(id)
}

// AuthConfirmation is one confirmation by id.
func (s *Store) AuthConfirmation(id string) (*AuthConfirmation, error) {
	var c AuthConfirmation
	err := s.db.QueryRow(`SELECT id,device_id,purpose,method,path,body_sha256,status,expires_at,answered_by,answered_at,created
		FROM auth_confirmations WHERE id=?`, id).
		Scan(&c.ID, &c.DeviceID, &c.Purpose, &c.Method, &c.Path, &c.BodySHA256, &c.Status, &c.ExpiresAt, &c.AnsweredBy, &c.AnsweredAt, &c.Created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &c, err
}

// AuthConfirmations lists confirmations, newest first (the requester's own and the open ones),
// the latest 100 of them. status filters them first: "pending" lists the ones still waiting
// (all of them: capped per device), "expired" pending ones past due, any other a stored status.
func (s *Store) AuthConfirmations(status string) ([]AuthConfirmation, error) {
	where, args := "", []any{}
	switch status {
	case "":
	case "pending":
		where, args = `WHERE `+livePending, []any{now()}
	case "expired":
		where, args = `WHERE status='pending' AND expires_at<=?`, []any{now()}
	default:
		where, args = `WHERE status=?`, []any{status}
	}
	limit := ` LIMIT 100`
	if status == "pending" {
		limit = ""
	}
	q := `SELECT id,device_id,purpose,method,path,body_sha256,status,expires_at,answered_by,answered_at,created
		FROM auth_confirmations ` + where + ` ORDER BY created DESC` + limit
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuthConfirmation
	for rows.Next() {
		var c AuthConfirmation
		if err := rows.Scan(&c.ID, &c.DeviceID, &c.Purpose, &c.Method, &c.Path, &c.BodySHA256, &c.Status, &c.ExpiresAt, &c.AnsweredBy, &c.AnsweredAt, &c.Created); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// IssueConfirmation records a confirm token's issuance (POST /auth/confirm) and stores the
// token's hash, in one transaction: the card is "issued" — not answerable, not runnable by
// its id (only the token runs the request, once), cancellable by its issuer — and it expires
// with the token (2 minutes), so it is never shown as waiting for anyone.
func (s *Store) IssueConfirmation(id, deviceID, purpose, method, path, bodySHA256, tokenHash string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	t := now()
	if _, err := tx.Exec(`INSERT INTO auth_confirmations(id,device_id,purpose,method,path,body_sha256,status,expires_at,answered_by,answered_at,created)
		VALUES(?,?,?,?,?,?,'issued',?,?,?,?)`, id, deviceID, purpose, method, path, bodySHA256, t+confirmTTLMs, deviceID, t, t); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO auth_confirm_tokens(token_hash,confirmation_id,device_id,method,path,body_sha256,created,expires_at)
		VALUES(?,?,?,?,?,?,?,?)`, tokenHash, id, deviceID, method, path, bodySHA256, t, t+confirmTTLMs); err != nil {
		return err
	}
	return tx.Commit()
}

// AnswerAuthConfirmation approves or denies a pending confirmation: the approving device's
// id is recorded (the API refuses the raising device answering its own). An approved
// confirmation lets the raising device's own request go on when it carries the id
// (UseAuthConfirmation consumes it); it issues no token of its own.
func (s *Store) AnswerAuthConfirmation(id, answeredBy string, approve bool) (*AuthConfirmation, error) {
	c, err := s.AuthConfirmation(id)
	if err != nil {
		return nil, err
	}
	if c.Status == "issued" {
		return nil, errors.New("this confirmation was issued as a confirm token: there is nothing to answer")
	}
	if c.Status != "pending" {
		return nil, fmt.Errorf("this confirmation was already %s", c.Status)
	}
	if c.ExpiresAt < now() {
		_, _ = s.db.Exec(`UPDATE auth_confirmations SET status='expired' WHERE id=? AND status='pending'`, id)
		return nil, errors.New("this confirmation has expired")
	}
	status := "denied"
	if approve {
		status = "approved"
	}
	res, err := s.db.Exec(`UPDATE auth_confirmations SET status=?, answered_by=?, answered_at=? WHERE id=? AND status='pending'`,
		status, answeredBy, now(), id)
	if err != nil {
		return nil, err
	}
	// the status is in the WHERE: a card answered twice (two Owners at once) is answered once
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, errors.New("this confirmation was already answered")
	}
	return s.AuthConfirmation(id)
}

// CancelAuthConfirmation cancels a pending confirmation, or an issued confirm token's card
// (its token dies with it): the device that raised or issued it, or any Owner for one the
// bootstrap secret issued (its card belongs to no device). A card another device raised is
// answered (denied) on that device's route instead, not cancelled.
func (s *Store) CancelAuthConfirmation(id, deviceID string) error {
	c, err := s.AuthConfirmation(id)
	if err != nil {
		return err
	}
	if c.Status != "pending" && c.Status != "issued" {
		return fmt.Errorf("this confirmation was already %s", c.Status)
	}
	if c.DeviceID != "" && c.DeviceID != deviceID {
		return errors.New("only the device that raised it can cancel it")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`UPDATE auth_confirmations SET status='cancelled' WHERE id=? AND status IN ('pending','issued')`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("this confirmation was already answered")
	}
	// a cancelled card's confirm token dies with it: cancelling stops the request the card
	// was shown for, not only the card
	if _, err := s.db.Exec(`DELETE FROM auth_confirm_tokens WHERE confirmation_id=?`, id); err != nil {
		return err
	}
	return nil
}

// ConfirmTokenInfo reads a confirm token's record without consuming it (ok false: no such
// token): the guard checks who issued it, its expiry and the request it is bound to before it
// reads (and hashes) the request's body — a device that checks whether a token is its own
// must not lose the token by asking, and a token for another request costs no upload.
func (s *Store) ConfirmTokenInfo(tokenHash string) (t *ConfirmToken, ok bool, err error) {
	var c ConfirmToken
	err = s.db.QueryRow(`SELECT confirmation_id, device_id, method, path, body_sha256, expires_at
		FROM auth_confirm_tokens WHERE token_hash=?`, tokenHash).Scan(
		&c.ConfirmationID, &c.DeviceID, &c.Method, &c.Path, &c.BodySHA256, &c.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return &c, true, nil
}

// UseAuthConfirmation marks an approved confirmation used — the guarded request ran once.
// The status and the expiry are in the UPDATE, so two requests carrying the same card can't
// both get it, and a stale approval can't run the action. It reports whether it consumed the
// card.
func (s *Store) UseAuthConfirmation(id string) (bool, error) {
	res, err := s.db.Exec(`UPDATE auth_confirmations SET status='used' WHERE id=? AND status='approved' AND expires_at>?`, id, now())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// DeleteAuthConfirmTokens removes the confirm tokens a device issued (deviceID ""), which is
// also how the bootstrap secret's tokens are called: revoking a device or rotating the secret
// ends the confirmations it gave out.
func (s *Store) DeleteAuthConfirmTokens(deviceID string) error {
	_, err := s.db.Exec(`DELETE FROM auth_confirm_tokens WHERE device_id=?`, deviceID)
	return err
}

// ConfirmToken is a confirm token's record: single use, bound to its device, method, path and
// body's hash.
type ConfirmToken struct {
	ConfirmationID string
	DeviceID       string
	Method         string
	Path           string
	BodySHA256     string
	ExpiresAt      int64
}

// confirmTTLMs is how long a confirm token is valid (2 minutes).
const confirmTTLMs = 2 * 60 * 1000

// ConsumeConfirmToken checks a confirm token (by its hash) against the request it guards and
// marks it used: single use, and only for the method, target (path and query) and body hash it
// was bound to. Spending a token spends the card it was issued with — the confirmation is one,
// and the request runs once whether it rode the token or the card — and a card another device
// denied or cancelled stops the request even while its token is still valid.
func (s *Store) ConsumeConfirmToken(tokenHash, method, target, bodySHA256 string) (*ConfirmToken, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var t ConfirmToken
	err := s.db.QueryRow(`SELECT confirmation_id, device_id, method, path, body_sha256, expires_at
		FROM auth_confirm_tokens WHERE token_hash=?`, tokenHash).Scan(
		&t.ConfirmationID, &t.DeviceID, &t.Method, &t.Path, &t.BodySHA256, &t.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errors.New("this confirmation is not valid")
	}
	if err != nil {
		return nil, err
	}
	if t.ExpiresAt < now() {
		_, _ = s.db.Exec(`DELETE FROM auth_confirm_tokens WHERE token_hash=?`, tokenHash)
		return nil, errors.New("this confirmation has expired")
	}
	if t.Method != method || t.Path != target {
		return nil, errors.New("this confirmation is bound to another request")
	}
	if t.BodySHA256 != bodySHA256 {
		return nil, errors.New("this confirmation's request changed: confirm it again")
	}
	// the card goes with the token (one confirmation, one run): the status and the expiry are
	// in the UPDATE, so a card answered or spent meanwhile stops the request
	res, err := s.db.Exec(`UPDATE auth_confirmations SET status='used' WHERE id=? AND status IN ('issued','pending','approved') AND expires_at>?`, t.ConfirmationID, now())
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		c, cerr := s.AuthConfirmation(t.ConfirmationID)
		if cerr != nil {
			return nil, errors.New("this confirmation is not valid")
		}
		switch c.Status {
		case "denied":
			return nil, errors.New("another Owner device denied this change")
		case "cancelled":
			return nil, errors.New("this confirmation was cancelled")
		case "used":
			return nil, errors.New("this confirmation was already used")
		}
		return nil, errors.New("this confirmation has expired")
	}
	if _, err := s.db.Exec(`DELETE FROM auth_confirm_tokens WHERE token_hash=?`, tokenHash); err != nil {
		return nil, err
	}
	return &t, nil
}

// RevokeAllDevices revokes every device that hasn't been revoked, ending the pairing codes and
// the confirmations alive on them (swbctl auth recover: all devices lost, claim again), in one
// transaction and through the same endDeviceAccess a single revoke uses. The confirm tokens
// go with them (the bootstrap secret rotates too). It returns how many devices it revoked.
// (A running server's open streams notice within their re-check interval: recover runs in
// another process, and the streams re-check their caller's token on a timer.)
func (s *Store) RevokeAllDevices() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	ids := []string{}
	rows, err := tx.Query(`SELECT id FROM client_devices WHERE revoked_at=0`)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, id := range ids {
		if _, err := tx.Exec(`UPDATE client_devices SET revoked_at=? WHERE id=? AND revoked_at=0`, now(), id); err != nil {
			return 0, err
		}
		if _, err := endDeviceAccess(tx, id); err != nil {
			return 0, err
		}
	}
	if _, err := tx.Exec(`DELETE FROM auth_confirm_tokens`); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return len(ids), nil
}

// PruneAuthConfirmations removes confirmations and tokens that expired or were answered long
// ago.
func (s *Store) PruneAuthConfirmations() {
	_, _ = s.db.Exec(`DELETE FROM auth_confirmations WHERE (status IN ('pending','issued','approved','cancelled') AND expires_at < ?) OR (status IN ('approved','denied','used') AND answered_at < ?)`,
		now(), now()-86400000)
	_, _ = s.db.Exec(`DELETE FROM auth_confirm_tokens WHERE expires_at < ?`, now()-86400000)
}

// PruneAuthAudit keeps the audit bounded: the newest 2000 events, none older than 90 days. A
// burst of refused claims appends too (its failures are recorded), and unpruned it would push
// the real events out of the view the Owner reads.
func (s *Store) PruneAuthAudit() {
	_, _ = s.db.Exec(`DELETE FROM auth_audit WHERE id NOT IN (SELECT id FROM auth_audit ORDER BY id DESC LIMIT 2000) OR ts < ?`,
		now()-90*86400000)
}

// ---------- the audit ----------

// AuthAuditEntry is one recorded auth event.
type AuthAuditEntry struct {
	TS       int64  `json:"ts"`
	DeviceID string `json:"device_id"`
	Action   string `json:"action"`
	Target   string `json:"target"`
	Outcome  string `json:"outcome"`
	IP       string `json:"ip"`
}

// LogAuthAudit records what happened (action, target, outcome, the device and the IP).
func (s *Store) LogAuthAudit(deviceID, action, target, outcome, ip string) {
	_, _ = s.db.Exec(`INSERT INTO auth_audit(ts,device_id,action,target,outcome,ip) VALUES(?,?,?,?,?,?)`,
		now(), deviceID, action, target, outcome, ip)
}

// AuthAudit lists the audit, newest first.
func (s *Store) AuthAudit(limit int) ([]AuthAuditEntry, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.db.Query(`SELECT ts, device_id, action, target, outcome, ip FROM auth_audit ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuthAuditEntry
	for rows.Next() {
		var a AuthAuditEntry
		if err := rows.Scan(&a.TS, &a.DeviceID, &a.Action, &a.Target, &a.Outcome, &a.IP); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ---------- auth state reset (a restore) ----------

// ResetAuthState clears the paired devices, pairing codes and confirmations and the auth
// settings, so a restored server starts locked and its devices pair again (the bootstrap
// secret is minted anew at the next start). The mode is set to locked rather than deleted:
// InitAuth infers only when no mode is stored at all, and a restored database always has
// content — inferring would call it an upgraded server and serve every unpaired caller. The
// audit stays: it is the record of what happened.
func (s *Store) ResetAuthState() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{
		`DELETE FROM client_devices`,
		`DELETE FROM pairing_codes`,
		`DELETE FROM auth_confirmations`,
		`DELETE FROM auth_confirm_tokens`,
		`DELETE FROM settings WHERE key IN ('` + AuthGraceUntilKey + `','` + AuthBootstrapKey + `','` + AuthBootstrapHashK + `')`,
		`INSERT OR REPLACE INTO settings(key,value) VALUES('` + AuthModeKey + `','locked')`,
	} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	return tx.Commit()
}
