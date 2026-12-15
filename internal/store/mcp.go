package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

// ---------- connected tools (remote MCP servers) ----------

// The control plane is the MCP client. A server is global (project_id '': every project may
// use it; global_on is its switch for all of them) or one project's own (project_id: that
// project only). mcp_project_servers holds a project's own choice for a global server (1 on,
// 0 off; no row: the global switch decides) and a project-only server's switch. Policies are
// per project and tool. The client registration and the credential (OAuth
// tokens, or a header's value) are sealed like every other secret and never leave the
// control plane. mcp_calls is the audit log; its rows follow their chat's retention.

const mcpSchema = `
CREATE TABLE IF NOT EXISTS mcp_servers(
  id TEXT PRIMARY KEY, name TEXT NOT NULL, slug TEXT NOT NULL UNIQUE, url TEXT NOT NULL,
  preset TEXT NOT NULL DEFAULT '', auth TEXT NOT NULL, status TEXT NOT NULL,
  status_detail TEXT NOT NULL DEFAULT '', account TEXT NOT NULL DEFAULT '', era TEXT NOT NULL DEFAULT '',
  issuer TEXT NOT NULL DEFAULT '', scope TEXT NOT NULL DEFAULT '', client TEXT NOT NULL DEFAULT '',
  credential TEXT NOT NULL DEFAULT '', tools TEXT NOT NULL DEFAULT '[]', tools_fetched INTEGER NOT NULL DEFAULT 0,
  last_refresh INTEGER NOT NULL DEFAULT 0, timeout_s INTEGER NOT NULL DEFAULT 60,
  created INTEGER NOT NULL, updated INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS mcp_project_servers(
  project_id TEXT NOT NULL, server_id TEXT NOT NULL, enabled INTEGER NOT NULL DEFAULT 1, created INTEGER NOT NULL,
  PRIMARY KEY(project_id, server_id));
CREATE TABLE IF NOT EXISTS mcp_tool_policy(
  project_id TEXT NOT NULL, server_id TEXT NOT NULL, tool TEXT NOT NULL, policy TEXT NOT NULL, def_hash TEXT NOT NULL,
  PRIMARY KEY(project_id, server_id, tool));
CREATE TABLE IF NOT EXISTS mcp_calls(
  id INTEGER PRIMARY KEY AUTOINCREMENT, ts INTEGER NOT NULL, project_id TEXT NOT NULL, thread_id TEXT NOT NULL,
  server_id TEXT NOT NULL, tool TEXT NOT NULL, policy TEXT NOT NULL, approval_id TEXT NOT NULL DEFAULT '',
  outcome TEXT NOT NULL, ms INTEGER NOT NULL, req_bytes INTEGER NOT NULL, resp_bytes INTEGER NOT NULL, args_sha TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS mcp_calls_project ON mcp_calls(project_id, id);
CREATE INDEX IF NOT EXISTS mcp_calls_thread ON mcp_calls(thread_id, id);
`

// McpServer is one connected tool server. Client and Credential are the unsealed JSON
// (never serialised); Tools is the sanitised tool list as stored.
type McpServer struct {
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	Slug         string          `json:"slug"`
	URL          string          `json:"url"`
	Preset       string          `json:"preset"`
	Auth         string          `json:"auth"`   // oauth | header | none
	Status       string          `json:"status"` // new | connected | needs_auth | error
	StatusDetail string          `json:"status_detail"`
	Account      string          `json:"account"`
	Era          string          `json:"era"` // modern | legacy | ""
	Issuer       string          `json:"issuer"`
	Scope        string          `json:"scope"`      // (the OAuth scopes it was granted)
	ProjectID    string          `json:"project_id"` // "" global; else the one project it belongs to
	GlobalOn     bool            `json:"global_on"`  // global: on for every project without its own choice
	Client       string          `json:"-"`
	Credential   string          `json:"-"`
	Tools        json.RawMessage `json:"-"`
	ToolsFetched int64           `json:"tools_fetched"`
	LastRefresh  int64           `json:"last_refresh"`
	TimeoutS     int             `json:"timeout_s"`
	Created      int64           `json:"created"`
	Updated      int64           `json:"updated"`
}

const mcpServerCols = `id,name,slug,url,preset,auth,status,status_detail,account,era,issuer,scope,client,credential,tools,tools_fetched,last_refresh,timeout_s,created,updated,project_id,global_on`

func (s *Store) scanMcpServer(sc interface{ Scan(...any) error }) (*McpServer, error) {
	var x McpServer
	var tools string
	var on int
	err := sc.Scan(&x.ID, &x.Name, &x.Slug, &x.URL, &x.Preset, &x.Auth, &x.Status, &x.StatusDetail, &x.Account, &x.Era, &x.Issuer, &x.Scope,
		&x.Client, &x.Credential, &tools, &x.ToolsFetched, &x.LastRefresh, &x.TimeoutS, &x.Created, &x.Updated, &x.ProjectID, &on)
	x.GlobalOn = on == 1
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if x.Client, err = s.unseal("mcp_servers.client", x.Client); err != nil {
		return nil, err
	}
	if x.Credential, err = s.unseal("mcp_servers.credential", x.Credential); err != nil {
		return nil, err
	}
	if tools == "" {
		tools = "[]"
	}
	x.Tools = json.RawMessage(tools)
	return &x, nil
}

// CreateMcpServer stores a new server (its ID is made here unless given).
func (s *Store) CreateMcpServer(x *McpServer) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.credentialsChanged()
	if x.ID == "" {
		x.ID = NewID("ms_")
	}
	x.Created, x.Updated = now(), now()
	if len(x.Tools) == 0 {
		x.Tools = json.RawMessage("[]")
	}
	if x.TimeoutS == 0 {
		x.TimeoutS = 60
	}
	if x.ProjectID != "" {
		x.GlobalOn = false // (a project's own server has its switch in mcp_project_servers)
	}
	// (a project's own: only while the project exists, so one deleted meanwhile leaves none behind)
	res, err := s.db.Exec(`INSERT INTO mcp_servers(`+mcpServerCols+`) SELECT ?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?
		WHERE ?21 = '' OR EXISTS (SELECT 1 FROM projects WHERE id=?21)`,
		x.ID, x.Name, x.Slug, x.URL, x.Preset, x.Auth, x.Status, x.StatusDetail, x.Account, x.Era, x.Issuer, x.Scope,
		s.seal("mcp_servers.client", x.Client), s.seal("mcp_servers.credential", x.Credential), string(x.Tools),
		x.ToolsFetched, x.LastRefresh, x.TimeoutS, x.Created, x.Updated, x.ProjectID, b2i(x.GlobalOn))
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return ErrConflict
	}
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound // its project is gone
	}
	return nil
}

// McpServerRef is where a server is used, without its secrets or tools (cheap to read for
// every tool call).
type McpServerRef = McpServer

// McpServerRefs lists every server's id, project and global switch, oldest first; nothing
// else is read (no unsealing).
func (s *Store) McpServerRefs() ([]McpServerRef, error) {
	rows, err := s.db.Query(`SELECT id, project_id, global_on FROM mcp_servers ORDER BY created`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []McpServerRef{}
	for rows.Next() {
		var x McpServerRef
		var on int
		if err := rows.Scan(&x.ID, &x.ProjectID, &on); err != nil {
			return nil, err
		}
		x.GlobalOn = on == 1
		out = append(out, x)
	}
	return out, rows.Err()
}

func (s *Store) McpServer(id string) (*McpServer, error) {
	return s.scanMcpServer(s.db.QueryRow(`SELECT `+mcpServerCols+` FROM mcp_servers WHERE id=?`, id))
}

// McpServerBySlug finds a server by the name agents type.
func (s *Store) McpServerBySlug(slug string) (*McpServer, error) {
	return s.scanMcpServer(s.db.QueryRow(`SELECT `+mcpServerCols+` FROM mcp_servers WHERE slug=?`, slug))
}

func (s *Store) McpServers() ([]McpServer, error) {
	rows, err := s.db.Query(`SELECT ` + mcpServerCols + ` FROM mcp_servers ORDER BY created`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []McpServer{}
	for rows.Next() {
		x, err := s.scanMcpServer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *x)
	}
	return out, rows.Err()
}

// UpdateMcpServer changes a server in one step: f sees the current row (read under the
// store's lock) and changes it; everything but the id, creation time and where it's
// available (project_id, global_on: SetMcpGlobalOn) is written back.
// Concurrent changes (a token refresh beside a rename) can't undo each other.
func (s *Store) UpdateMcpServer(id string, f func(*McpServer) error) (*McpServer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	x, err := s.scanMcpServer(s.db.QueryRow(`SELECT `+mcpServerCols+` FROM mcp_servers WHERE id=?`, id))
	if err != nil {
		return nil, err
	}
	client, cred := x.Client, x.Credential
	if err := f(x); err != nil {
		return nil, err
	}
	if x.Client != client || x.Credential != cred { // (a sign-in or a token refresh, not a rename)
		defer s.credentialsChanged()
	}
	x.Updated = now()
	if len(x.Tools) == 0 {
		x.Tools = json.RawMessage("[]")
	}
	_, err = s.db.Exec(`UPDATE mcp_servers SET name=?,slug=?,url=?,preset=?,auth=?,status=?,status_detail=?,account=?,era=?,issuer=?,scope=?,
		client=?,credential=?,tools=?,tools_fetched=?,last_refresh=?,timeout_s=?,updated=? WHERE id=?`,
		x.Name, x.Slug, x.URL, x.Preset, x.Auth, x.Status, x.StatusDetail, x.Account, x.Era, x.Issuer, x.Scope,
		s.seal("mcp_servers.client", x.Client), s.seal("mcp_servers.credential", x.Credential), string(x.Tools),
		x.ToolsFetched, x.LastRefresh, x.TimeoutS, x.Updated, x.ID)
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return nil, ErrConflict
	}
	return x, err
}

// SetMcpGlobalOn switches a global server on or off for every project without a choice of
// its own (ErrNotFound for a project's own server: it has no global switch).
func (s *Store) SetMcpGlobalOn(id string, on bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`UPDATE mcp_servers SET global_on=?, updated=? WHERE id=? AND project_id=''`, b2i(on), now(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteMcpServer removes a server with its attachments and tool policies (its call log
// stays with the chats that made the calls).
func (s *Store) DeleteMcpServer(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.credentialsChanged()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`DELETE FROM mcp_servers WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	for _, q := range []string{`DELETE FROM mcp_project_servers WHERE server_id=?`, `DELETE FROM mcp_tool_policy WHERE server_id=?`} {
		if _, err := tx.Exec(q, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// McpAttachment is a project's own choice for a server: on or off for a global server
// (without one, the server's global switch decides), the switch of a project's own server.
type McpAttachment struct {
	ProjectID string `json:"project_id"`
	ServerID  string `json:"server_id"`
	Enabled   bool   `json:"enabled"`
	Created   int64  `json:"created"`
}

// AttachMcp records a project's choice for a server (on or off).
func (s *Store) AttachMcp(projectID, serverID string, enabled bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO mcp_project_servers(project_id,server_id,enabled,created) VALUES(?,?,?,?)
		ON CONFLICT(project_id,server_id) DO UPDATE SET enabled=excluded.enabled`, projectID, serverID, b2i(enabled), now())
	return err
}

// ClearMcpChoice forgets a project's on/off choice for a server, keeping its tool policies
// (the server follows its global switch again).
func (s *Store) ClearMcpChoice(projectID, serverID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`DELETE FROM mcp_project_servers WHERE project_id=? AND server_id=?`, projectID, serverID)
	return err
}

// DetachMcp forgets a project's choice for a server, with its policies for the server's tools.
func (s *Store) DetachMcp(projectID, serverID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{`DELETE FROM mcp_project_servers WHERE project_id=? AND server_id=?`,
		`DELETE FROM mcp_tool_policy WHERE project_id=? AND server_id=?`} {
		if _, err := tx.Exec(q, projectID, serverID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// McpAttachments lists a project's choices ("" for every project's).
func (s *Store) McpAttachments(projectID string) ([]McpAttachment, error) {
	q, args := `SELECT project_id,server_id,enabled,created FROM mcp_project_servers ORDER BY created`, []any{}
	if projectID != "" {
		q, args = `SELECT project_id,server_id,enabled,created FROM mcp_project_servers WHERE project_id=? ORDER BY created`, []any{projectID}
	}
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []McpAttachment{}
	for rows.Next() {
		var a McpAttachment
		var en int
		if err := rows.Scan(&a.ProjectID, &a.ServerID, &en, &a.Created); err != nil {
			return nil, err
		}
		a.Enabled = en == 1
		out = append(out, a)
	}
	return out, rows.Err()
}

// McpAttachment reads one choice (ErrNotFound when the project made none).
func (s *Store) McpAttachment(projectID, serverID string) (*McpAttachment, error) {
	var a McpAttachment
	var en int
	err := s.db.QueryRow(`SELECT project_id,server_id,enabled,created FROM mcp_project_servers WHERE project_id=? AND server_id=?`, projectID, serverID).
		Scan(&a.ProjectID, &a.ServerID, &en, &a.Created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	a.Enabled = en == 1
	return &a, err
}

// McpPolicy is a project's choice for one tool, and the definition it was made against.
type McpPolicy struct {
	Policy  string `json:"policy"` // allow | ask | off
	DefHash string `json:"def_hash"`
}

// McpPolicies are a project's choices for one server's tools, by tool name.
func (s *Store) McpPolicies(projectID, serverID string) (map[string]McpPolicy, error) {
	rows, err := s.db.Query(`SELECT tool,policy,def_hash FROM mcp_tool_policy WHERE project_id=? AND server_id=?`, projectID, serverID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]McpPolicy{}
	for rows.Next() {
		var tool string
		var p McpPolicy
		if err := rows.Scan(&tool, &p.Policy, &p.DefHash); err != nil {
			return nil, err
		}
		out[tool] = p
	}
	return out, rows.Err()
}

// SetMcpPolicies records choices for a server's tools in a project, in one transaction.
func (s *Store) SetMcpPolicies(projectID, serverID string, ps map[string]McpPolicy) error {
	if len(ps) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for tool, p := range ps {
		if _, err := tx.Exec(`INSERT INTO mcp_tool_policy(project_id,server_id,tool,policy,def_hash) VALUES(?,?,?,?,?)
			ON CONFLICT(project_id,server_id,tool) DO UPDATE SET policy=excluded.policy, def_hash=excluded.def_hash`,
			projectID, serverID, tool, p.Policy, p.DefHash); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// AddMcpPolicies records starting choices for a server's tools in a project: a choice made
// already is kept.
func (s *Store) AddMcpPolicies(projectID, serverID string, ps map[string]McpPolicy) error {
	if len(ps) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for tool, p := range ps {
		if _, err := tx.Exec(`INSERT INTO mcp_tool_policy(project_id,server_id,tool,policy,def_hash) VALUES(?,?,?,?,?)
			ON CONFLICT(project_id,server_id,tool) DO NOTHING`, projectID, serverID, tool, p.Policy, p.DefHash); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// McpCall is one line of the connected-tools audit log.
type McpCall struct {
	ID         int64  `json:"id"`
	TS         int64  `json:"ts"`
	ProjectID  string `json:"project_id"`
	ThreadID   string `json:"thread_id"`
	ServerID   string `json:"server_id"`
	Tool       string `json:"tool"`
	Policy     string `json:"policy"` // allow | ask | automation
	ApprovalID string `json:"approval_id"`
	Outcome    string `json:"outcome"` // ok | tool_error | refused | declined | failed | unknown | stale
	MS         int64  `json:"ms"`
	ReqBytes   int64  `json:"req_bytes"`
	RespBytes  int64  `json:"resp_bytes"`
	ArgsSHA    string `json:"args_sha"`
}

func (s *Store) AddMcpCall(c *McpCall) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.TS == 0 {
		c.TS = now()
	}
	res, err := s.db.Exec(`INSERT INTO mcp_calls(ts,project_id,thread_id,server_id,tool,policy,approval_id,outcome,ms,req_bytes,resp_bytes,args_sha)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, c.TS, c.ProjectID, c.ThreadID, c.ServerID, c.Tool, c.Policy, c.ApprovalID, c.Outcome, c.MS, c.ReqBytes, c.RespBytes, c.ArgsSHA)
	if err == nil {
		c.ID, _ = res.LastInsertId()
	}
	return err
}

// McpCalls lists a project's calls, newest first (before > 0: older than that id).
func (s *Store) McpCalls(projectID string, limit int, before int64) ([]McpCall, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	q, args := `SELECT id,ts,project_id,thread_id,server_id,tool,policy,approval_id,outcome,ms,req_bytes,resp_bytes,args_sha FROM mcp_calls WHERE project_id=?`, []any{projectID}
	if before > 0 {
		q += ` AND id<?`
		args = append(args, before)
	}
	rows, err := s.db.Query(q+` ORDER BY id DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []McpCall{}
	for rows.Next() {
		var c McpCall
		if err := rows.Scan(&c.ID, &c.TS, &c.ProjectID, &c.ThreadID, &c.ServerID, &c.Tool, &c.Policy, &c.ApprovalID, &c.Outcome, &c.MS, &c.ReqBytes, &c.RespBytes, &c.ArgsSHA); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// PendingMcpAuth finds an open sign-in item for a server in a project ("" when there's none).
func (s *Store) PendingMcpAuth(projectID, serverID string) string {
	var id string
	_ = s.db.QueryRow(`SELECT id FROM inbox WHERE project_id=? AND kind='mcp_auth' AND answered=0 AND json_valid(body)
		AND json_extract(body,'$.server_id')=? LIMIT 1`, projectID, serverID).Scan(&id)
	return id
}

// CloseMcpAuth answers a server's open sign-in items (it is connected again, or gone); it
// returns the ids it closed.
func (s *Store) CloseMcpAuth(serverID string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT id FROM inbox WHERE kind='mcp_auth' AND answered=0 AND json_valid(body) AND json_extract(body,'$.server_id')=?`, serverID)
	if err != nil {
		return nil
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		_, _ = s.db.Exec(`UPDATE inbox SET answer='closed', answered=? WHERE id=?`, now(), id)
	}
	return ids
}

// PendingMcpApprovals lists a chat's unanswered connected-tool approvals.
func (s *Store) PendingMcpApprovals(threadID string) ([]InboxItem, error) {
	rows, err := s.db.Query(`SELECT id,project_id,thread_id,kind,body,answer,created,answered FROM inbox WHERE thread_id=? AND answered=0
		AND kind='approval' AND json_valid(body) AND json_extract(body,'$.action')='mcp_call'`, threadID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InboxItem
	for rows.Next() {
		var it InboxItem
		if err := rows.Scan(&it.ID, &it.ProjectID, &it.ThreadID, &it.Kind, &it.Body, &it.Answer, &it.Created, &it.Answered); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// ClearMcpPolicies forgets every project's choices for a server's tools (its address
// changed: they were made for another server's tools). Attachments stay.
func (s *Store) ClearMcpPolicies(serverID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`DELETE FROM mcp_tool_policy WHERE server_id=?`, serverID)
	return err
}
