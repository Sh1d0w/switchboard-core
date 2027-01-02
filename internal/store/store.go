// Package store is Switchboard's durable state: one SQLite database (WAL) plus
// blob files on disk. Everything provider-neutral lives here: providers, projects,
// threads, the append-only event log, mailboxes, todos, artifacts and the inbox.
package store

import (
	"cmp"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

var ErrNotFound = errors.New("not found")
var ErrConflict = errors.New("version conflict")

const schema = `
CREATE TABLE IF NOT EXISTS providers(
  id TEXT PRIMARY KEY, name TEXT NOT NULL, base_url TEXT NOT NULL, api_key TEXT NOT NULL DEFAULT '',
  created INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS models(
  id TEXT PRIMARY KEY, provider_id TEXT NOT NULL, name TEXT NOT NULL,
  caps TEXT NOT NULL DEFAULT '{}', tested INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS projects(
  id TEXT PRIMARY KEY, name TEXT NOT NULL, repos TEXT NOT NULL DEFAULT '[]',
  bootstrap TEXT NOT NULL DEFAULT '', start_hook TEXT NOT NULL DEFAULT '',
  env TEXT NOT NULL DEFAULT '{}', default_model TEXT NOT NULL DEFAULT '',
  network TEXT NOT NULL DEFAULT 'open', allow TEXT NOT NULL DEFAULT '[]',
  image TEXT NOT NULL DEFAULT '', image_hash TEXT NOT NULL DEFAULT '',
  build_status TEXT NOT NULL DEFAULT 'none', build_log TEXT NOT NULL DEFAULT '',
  created INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS secrets(
  project_id TEXT NOT NULL, name TEXT NOT NULL, value TEXT NOT NULL, scope TEXT NOT NULL,
  PRIMARY KEY(project_id, name));
CREATE TABLE IF NOT EXISTS threads(
  id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT NOT NULL DEFAULT '',
  kind TEXT NOT NULL, role TEXT NOT NULL DEFAULT '', title TEXT NOT NULL DEFAULT '',
  model_id TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT 'idle',
  branch TEXT NOT NULL DEFAULT '', session_id TEXT NOT NULL DEFAULT '',
  created INTEGER NOT NULL, updated INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS threads_project ON threads(project_id);
CREATE TABLE IF NOT EXISTS events(
  id INTEGER PRIMARY KEY AUTOINCREMENT, project_id TEXT NOT NULL, thread_id TEXT NOT NULL,
  type TEXT NOT NULL, payload TEXT NOT NULL, ts INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS events_thread ON events(thread_id, id);
CREATE INDEX IF NOT EXISTS events_thread_type ON events(thread_id, type, id);
CREATE INDEX IF NOT EXISTS events_project ON events(project_id, id);
CREATE TABLE IF NOT EXISTS mailbox(
  id INTEGER PRIMARY KEY AUTOINCREMENT, thread_id TEXT NOT NULL, from_thread TEXT NOT NULL,
  kind TEXT NOT NULL, body TEXT NOT NULL, created INTEGER NOT NULL, delivered INTEGER NOT NULL DEFAULT 0,
  lines INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS mailbox_thread ON mailbox(thread_id, delivered, id);
CREATE INDEX IF NOT EXISTS mailbox_recv ON mailbox(thread_id, id); -- (ThreadMail: newest mail of a chat)
CREATE INDEX IF NOT EXISTS mailbox_from ON mailbox(from_thread, id); -- (ThreadMail: newest mail it sent)
CREATE INDEX IF NOT EXISTS mailbox_waiting ON mailbox(id) WHERE delivered=0; -- (every chat's waiting mail: QueuedEvents)
-- (mail waiting or in flight (-2, mailInFlight), the few rows of all: PendingMailCounts)
CREATE INDEX IF NOT EXISTS mailbox_open ON mailbox(thread_id, delivered, kind) WHERE delivered IN (0, -2);
CREATE TABLE IF NOT EXISTS todos(thread_id TEXT PRIMARY KEY, items TEXT NOT NULL, updated INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS artifacts(
  id TEXT PRIMARY KEY, project_id TEXT NOT NULL, thread_id TEXT NOT NULL, kind TEXT NOT NULL,
  title TEXT NOT NULL, version INTEGER NOT NULL, created INTEGER NOT NULL, updated INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS artifact_versions(
  artifact_id TEXT NOT NULL, version INTEGER NOT NULL, content TEXT NOT NULL, author TEXT NOT NULL,
  ts INTEGER NOT NULL, PRIMARY KEY(artifact_id, version));
CREATE TABLE IF NOT EXISTS blobs(
  sha TEXT PRIMARY KEY, mime TEXT NOT NULL, size INTEGER NOT NULL, name TEXT NOT NULL,
  project_id TEXT NOT NULL, created INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS uploads(
  thread_id TEXT NOT NULL, sha TEXT NOT NULL, name TEXT NOT NULL, created INTEGER NOT NULL,
  sent INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(thread_id, sha));
CREATE TABLE IF NOT EXISTS grants(
  thread_id TEXT PRIMARY KEY, push INTEGER NOT NULL, pr INTEGER NOT NULL,
  active INTEGER NOT NULL DEFAULT 0, created INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS grant_mail(
  thread_id TEXT NOT NULL, mail_id INTEGER NOT NULL,
  push INTEGER NOT NULL DEFAULT 0, pr INTEGER NOT NULL DEFAULT 0,
  ask TEXT NOT NULL DEFAULT '', mentions TEXT NOT NULL DEFAULT '', user_turn INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY(thread_id, mail_id));
CREATE TABLE IF NOT EXISTS grant_base(
  thread_id TEXT PRIMARY KEY, mentions TEXT NOT NULL DEFAULT '', used TEXT NOT NULL DEFAULT '', created INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS connections(
  id TEXT PRIMARY KEY, kind TEXT NOT NULL, name TEXT NOT NULL, base_url TEXT NOT NULL,
  account TEXT NOT NULL DEFAULT '', secret TEXT NOT NULL, created INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS inbox(
  id TEXT PRIMARY KEY, project_id TEXT NOT NULL, thread_id TEXT NOT NULL, kind TEXT NOT NULL,
  body TEXT NOT NULL, answer TEXT NOT NULL DEFAULT '', created INTEGER NOT NULL, answered INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS usage(
  id INTEGER PRIMARY KEY, project_id TEXT NOT NULL, thread_id TEXT NOT NULL, model_id TEXT NOT NULL,
  input INTEGER NOT NULL, output INTEGER NOT NULL, cached INTEGER NOT NULL DEFAULT 0, ts INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS usage_ts ON usage(ts);
CREATE INDEX IF NOT EXISTS usage_thread ON usage(thread_id);
CREATE INDEX IF NOT EXISTS usage_no_project ON usage(ts) WHERE project_id = '';
CREATE TABLE IF NOT EXISTS schedules(
  id TEXT PRIMARY KEY, project_id TEXT NOT NULL, name TEXT NOT NULL, cron TEXT NOT NULL,
  task TEXT NOT NULL, enabled INTEGER NOT NULL DEFAULT 1, last_run INTEGER NOT NULL DEFAULT 0,
  last_thread TEXT NOT NULL DEFAULT '', last_error TEXT NOT NULL DEFAULT '', created INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS automation_runs(
  id INTEGER PRIMARY KEY AUTOINCREMENT, automation_id TEXT NOT NULL, project_id TEXT NOT NULL,
  thread_id TEXT NOT NULL DEFAULT '', trigger TEXT NOT NULL, started INTEGER NOT NULL, ended INTEGER NOT NULL DEFAULT 0,
  status TEXT NOT NULL, error TEXT NOT NULL DEFAULT '', attempts INTEGER NOT NULL DEFAULT 0, answered INTEGER NOT NULL DEFAULT 0,
  repeats INTEGER NOT NULL DEFAULT 1);
CREATE INDEX IF NOT EXISTS automation_runs_auto ON automation_runs(automation_id, id);
CREATE INDEX IF NOT EXISTS automation_runs_thread ON automation_runs(thread_id);
CREATE TABLE IF NOT EXISTS settings(key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE VIRTUAL TABLE IF NOT EXISTS memory_fts USING fts5(
  project_id UNINDEXED, path UNINDEXED, line UNINDEXED, hash UNINDEXED, heading, body, tokenize='porter unicode61');
CREATE TABLE IF NOT EXISTS memory_vectors(
  hash TEXT NOT NULL, model TEXT NOT NULL, vec BLOB NOT NULL, PRIMARY KEY(hash, model));
CREATE TABLE IF NOT EXISTS machines(
  id TEXT PRIMARY KEY, name TEXT NOT NULL, token_hash TEXT NOT NULL UNIQUE, labels TEXT NOT NULL DEFAULT '[]',
  capacity INTEGER NOT NULL DEFAULT 4, state TEXT NOT NULL DEFAULT 'active', info TEXT NOT NULL DEFAULT '{}',
  created INTEGER NOT NULL, last_seen INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS removed_machines(
  token_hash TEXT PRIMARY KEY, id TEXT NOT NULL, name TEXT NOT NULL, removed INTEGER NOT NULL);
`

// Each migration adds a column or a table (add fails once it's applied: a duplicate column, a
// table that exists); its optional follow-up runs once, when it is new, in the same
// transaction, and so does its fill (Go), if it has one. SchemaVersion counts them: append
// only.
var migrations = []struct{ add, then string }{
	{`ALTER TABLE mailbox ADD COLUMN grant_push INTEGER NOT NULL DEFAULT 0`, ""},
	{`ALTER TABLE mailbox ADD COLUMN grant_pr INTEGER NOT NULL DEFAULT 0`, ""},
	{`ALTER TABLE providers ADD COLUMN kind TEXT NOT NULL DEFAULT 'openai-compatible'`, ""},
	{`ALTER TABLE projects ADD COLUMN permission TEXT NOT NULL DEFAULT 'auto'`, ""},
	{`ALTER TABLE schedules ADD COLUMN since INTEGER NOT NULL DEFAULT 0`, ""},
	{`ALTER TABLE threads ADD COLUMN machine_id TEXT NOT NULL DEFAULT ''`, ""},
	{`ALTER TABLE projects ADD COLUMN machine_labels TEXT NOT NULL DEFAULT '[]'`, ""},
	{`ALTER TABLE projects ADD COLUMN fallback_model TEXT NOT NULL DEFAULT ''`, ""},
	{`ALTER TABLE projects ADD COLUMN advisor TEXT NOT NULL DEFAULT ''`, ""},
	{`ALTER TABLE inbox ADD COLUMN ask TEXT NOT NULL DEFAULT ''`, ""},
	{`ALTER TABLE usage ADD COLUMN cache_write INTEGER NOT NULL DEFAULT 0`, ""},
	{`ALTER TABLE usage ADD COLUMN cost REAL NOT NULL DEFAULT 0`, ""},
	{`ALTER TABLE threads ADD COLUMN archived INTEGER NOT NULL DEFAULT 0`,
		`UPDATE threads SET archived=1 WHERE parent_id!='' AND status='done'`},
	{`ALTER TABLE threads ADD COLUMN done_by TEXT NOT NULL DEFAULT ''`, ""},
	// Archived chats a machine held were dropped there without a check before disk states
	// existed: they count as freed (the sweep checks the rest before freeing them).
	{`ALTER TABLE threads ADD COLUMN disk TEXT NOT NULL DEFAULT ''`,
		`UPDATE threads SET disk='freed' WHERE archived=1 AND machine_id NOT IN ('', 'local') AND status NOT IN ('running','starting') AND updated < (CAST(strftime('%s','now') AS INTEGER) - 600) * 1000`},
	// A version's page is a design canvas the server built (Artifact.Canvas). The pages saved
	// before the column existed are taken at their word once, by the marks the server's build
	// leaves (a v2 canvas meta and the artboards' start); from then on only a save that built
	// the page sets it.
	{`ALTER TABLE artifact_versions ADD COLUMN canvas INTEGER NOT NULL DEFAULT 0`,
		`UPDATE artifact_versions SET canvas=2 WHERE instr(content, '<meta name="switchboard-canvas" content="2">') > 0 AND instr(content, '<!--sb-artboards-->') > 0 AND artifact_id IN (SELECT id FROM artifacts WHERE kind='html')`},
	// (that first ran without the status condition: a chat working then wasn't freed. Runs
	// at every start: cheap, and it only ever has the sweep look again.)
	{`UPDATE threads SET disk='' WHERE disk='freed' AND status IN ('running','starting') AND done_by=''`, ""},
	{`ALTER TABLE mailbox ADD COLUMN attachments TEXT NOT NULL DEFAULT ''`, ""},
	{`ALTER TABLE grants ADD COLUMN user_turn INTEGER NOT NULL DEFAULT 0`, ""},
	{`ALTER TABLE machines ADD COLUMN price REAL NOT NULL DEFAULT 0`, ""},
	// schedules became automations (automations.go): the defaults keep what a schedule did
	{`ALTER TABLE schedules ADD COLUMN tz TEXT NOT NULL DEFAULT ''`, ""},
	{`ALTER TABLE schedules ADD COLUMN repos TEXT NOT NULL DEFAULT '[]'`, ""},
	{`ALTER TABLE schedules ADD COLUMN model TEXT NOT NULL DEFAULT ''`, ""},
	{`ALTER TABLE schedules ADD COLUMN mode TEXT NOT NULL DEFAULT 'helper'`, ""},
	{`ALTER TABLE schedules ADD COLUMN notify TEXT NOT NULL DEFAULT 'attention'`, ""},
	{`ALTER TABLE schedules ADD COLUMN after TEXT NOT NULL DEFAULT 'archive'`, ""},
	{`ALTER TABLE schedules ADD COLUMN created_by TEXT NOT NULL DEFAULT 'user'`, ""},
	{`ALTER TABLE schedules ADD COLUMN rev INTEGER NOT NULL DEFAULT 0`, ""},
	{`ALTER TABLE schedules ADD COLUMN once_at INTEGER NOT NULL DEFAULT 0`, ""},
	{`ALTER TABLE schedules ADD COLUMN allow_push INTEGER NOT NULL DEFAULT 0`, ""},
	{`ALTER TABLE schedules ADD COLUMN allow_pr INTEGER NOT NULL DEFAULT 0`, ""},
	{`ALTER TABLE schedules ADD COLUMN approved_at INTEGER NOT NULL DEFAULT 0`, ""},
	{`ALTER TABLE schedules ADD COLUMN updated INTEGER NOT NULL DEFAULT 0`, ""},
	// rows from before automations: the app shows a one-time note where they went
	{`ALTER TABLE schedules ADD COLUMN legacy INTEGER NOT NULL DEFAULT 1`, ""},
	// a chat an automation started (it never gets the automation tools) and the repositories
	// it checks out ("" all; a JSON list of names otherwise)
	{`ALTER TABLE threads ADD COLUMN automation TEXT NOT NULL DEFAULT ''`, ""},
	{`ALTER TABLE threads ADD COLUMN repos TEXT NOT NULL DEFAULT ''`, ""},
	// consecutive skipped runs share one row (so they don't push real runs out of the 50)
	{`ALTER TABLE automation_runs ADD COLUMN repeats INTEGER NOT NULL DEFAULT 1`, ""},
	// an automation's runs may use connected tools set to Ask without asking (the user's switch)
	{`ALTER TABLE schedules ADD COLUMN allow_mcp_ask INTEGER NOT NULL DEFAULT 0`, ""},
	// connected tools: global (project_id '') or one project's own; a global one's switch for
	// every project. Servers from before are global and off: the projects that attached them
	// keep them (their rows say on), the others don't get them (mcp.go)
	{`ALTER TABLE mcp_servers ADD COLUMN project_id TEXT NOT NULL DEFAULT ''`, ""},
	{`ALTER TABLE mcp_servers ADD COLUMN global_on INTEGER NOT NULL DEFAULT 0`, ""},
	// OpenRouter's service tier for a provider's requests ("": OpenRouter's own default)
	{`ALTER TABLE providers ADD COLUMN service_tier TEXT NOT NULL DEFAULT ''`, ""},
	// reasoning effort: a chat's own ("" none) and a project's default for its chats
	{`ALTER TABLE threads ADD COLUMN effort TEXT NOT NULL DEFAULT ''`, ""},
	{`ALTER TABLE projects ADD COLUMN default_effort TEXT NOT NULL DEFAULT ''`, ""},
	// the user's Yes to a question about one pull request (AskedPR as JSON): on the answer
	// that carries it, and on the turn that answer starts
	{`ALTER TABLE mailbox ADD COLUMN grant_ask TEXT NOT NULL DEFAULT ''`, ""},
	{`ALTER TABLE grants ADD COLUMN ask TEXT NOT NULL DEFAULT ''`, ""},
	// the model agents start on unless one is named ("": the model of the chat that starts them)
	{`ALTER TABLE projects ADD COLUMN default_agent_model TEXT NOT NULL DEFAULT ''`, ""},
	// a report's run line: Switchboard's own words on what the agent ran, read apart from the
	// agent's (core/runledger.go)
	{`ALTER TABLE mailbox ADD COLUMN run_line TEXT NOT NULL DEFAULT ''`, ""},
	// the user_message event a user's message made: the apps show that bubble "Queued" until
	// the agent takes the message (Store.QueuedEvents)
	{`ALTER TABLE mailbox ADD COLUMN event_id INTEGER NOT NULL DEFAULT 0`, ""},
	// a consult agent's state ("" for any other chat): core/consult.go
	{`ALTER TABLE threads ADD COLUMN consult TEXT NOT NULL DEFAULT ''`, ""},
	// the blob ids each text mentions, recorded as it's written (uploads.go): what keeps a blob
	// is a lookup, not a scan of every transcript. The rows from before are read once.
	{blobRefsTable, blobRefsSchema},
	// an artifact's latest version's size in bytes, kept with it (lists sort and show it
	// without reading the content)
	{`ALTER TABLE artifacts ADD COLUMN size INTEGER NOT NULL DEFAULT 0`,
		`UPDATE artifacts SET size = COALESCE((SELECT length(CAST(v.content AS BLOB)) FROM artifact_versions v WHERE v.artifact_id = artifacts.id AND v.version = artifacts.version), 0)`},
	// documents' previews: the PDF the apps draw a .docx, .pptx or .pdf's pages from
	// (previews.go, core/previews.go)
	{blobPreviewsTable, blobPreviewsIndex},
	// big files: chunked uploads, and the blobs a runner streamed out held until a call names
	// them (bigfiles.go)
	{pendingUploadsTable, pendingUploadsIndex},
	{blobHoldsTable, blobHoldsSchema},
	// the machine that built a project's image last (images are built on the machines that run
	// them: core/workerbuilds.go), how long that took, and why it isn't built ("no_machine":
	// none was online to build it)
	{`ALTER TABLE projects ADD COLUMN build_machine TEXT NOT NULL DEFAULT ''`, ""},
	{`ALTER TABLE projects ADD COLUMN build_machine_name TEXT NOT NULL DEFAULT ''`, ""},
	{`ALTER TABLE projects ADD COLUMN build_seconds INTEGER NOT NULL DEFAULT 0`, ""},
	{`ALTER TABLE projects ADD COLUMN build_reason TEXT NOT NULL DEFAULT ''`, ""},
	// Docker for agents: "off" turns it off for the project's chats ("": on, the default)
	{`ALTER TABLE projects ADD COLUMN docker TEXT NOT NULL DEFAULT ''`, ""},
	// Docker without a VM (the compose tier) on a machine without KVM: its owner's choice, off
	// by default
	{`ALTER TABLE machines ADD COLUMN docker_no_vm INTEGER NOT NULL DEFAULT 0`, ""},
	// Android devices for agents: "on" lets the project's agents start one ("": off, the
	// default), of this API level and shape (0, "": the server's defaults; internal/chatdev)
	{`ALTER TABLE projects ADD COLUMN android TEXT NOT NULL DEFAULT ''`, ""},
	{`ALTER TABLE projects ADD COLUMN android_api INTEGER NOT NULL DEFAULT 0`, ""},
	{`ALTER TABLE projects ADD COLUMN android_profile TEXT NOT NULL DEFAULT ''`, ""},
	// Docker for agents: how much the machine's registry cache keeps, in bytes (0: the
	// default, 20 GiB)
	{`ALTER TABLE machines ADD COLUMN docker_cache_max INTEGER NOT NULL DEFAULT 0`, ""},
	// Agents' browser: "on" or "off" set for the project ("": the server's default,
	// BrowserDefaultKey), the default shape and the software WebGL switch (internal/chatweb)
	{`ALTER TABLE projects ADD COLUMN browser TEXT NOT NULL DEFAULT ''`, ""},
	{`ALTER TABLE projects ADD COLUMN browser_shape TEXT NOT NULL DEFAULT ''`, ""},
	{`ALTER TABLE projects ADD COLUMN browser_webgl INTEGER NOT NULL DEFAULT 0`, ""},
	// the models the user @mentioned in a message to the coordinator (ids, JSON): taken with
	// it, they are the chat's open mentions (mentions.go)
	{`ALTER TABLE mailbox ADD COLUMN mentions TEXT NOT NULL DEFAULT ''`, ""},
	// who posted a feed item: "" an agent, "operator" Operator (feed.go)
	{`ALTER TABLE feed_items ADD COLUMN from_kind TEXT NOT NULL DEFAULT ''`, ""},
	// Operator: its conversations, transcript, model messages, queue, the records each tool
	// result came from, its proposals and their audit (operator.go)
	{opConversationsTable, opConversationsIndex},
	{opEventsTable, opEventsIndex},
	{opMessagesTable, opMessagesIndex},
	{opQueueTable, opQueueIndex},
	{opRefsTable, opRefsIndex},
	{opProposalsTable, opProposalsIndex},
	{opAuditTable, opAuditIndex},
	// the image build a chat's start needed and the end of its log (buildattempts.go), so a
	// start's build — failed, or on a pool machine — stays readable after the fact
	{buildAttemptsTable, buildAttemptsSchema},
	// how an approval's answer ended: an approval whose answer is recorded but whose outcome
	// never is was cut short by the server stopping (bootstrap_tools.go settles them at a start).
	// The backfill runs once, as the column is added: answered rows from before it existed
	// ended (or were cut short) under the code then running — reconcile settling them would
	// wake long-finished chats with messages that aren't true.
	{`ALTER TABLE inbox ADD COLUMN outcome TEXT NOT NULL DEFAULT ''`,
		`UPDATE inbox SET outcome='pre-upgrade' WHERE kind='approval' AND answered!=0 AND json_valid(body) AND json_extract(body,'$.action')='bootstrap_save'`},
	// machine token rotation (protocol 6): when a machine's token was issued (90 days from
	// then it must rotate; 0 until its first hello under the new scheme), the token it
	// replaced and until when it still works (the 10-minute rotation window), and the newest
	// token, sealed, for a rotation's retries to get the same one
	{`ALTER TABLE machines ADD COLUMN token_issued INTEGER NOT NULL DEFAULT 0;
ALTER TABLE machines ADD COLUMN token_prev TEXT NOT NULL DEFAULT '';
ALTER TABLE machines ADD COLUMN token_prev_until INTEGER NOT NULL DEFAULT 0;
ALTER TABLE machines ADD COLUMN token_pending TEXT NOT NULL DEFAULT '';
ALTER TABLE machines ADD COLUMN token_pending_at INTEGER NOT NULL DEFAULT 0`, ""},
	// the rotation's retry is bound to the id the machine's rotation started with (a token
	// replaced minutes ago can't collect the pending one from a caller that didn't ask for it)
	{`ALTER TABLE machines ADD COLUMN token_pending_nonce TEXT NOT NULL DEFAULT ''`, ""},
	// device auth (this build): the pairing codes' minter, so revoking a device spends the
	// codes it minted (they would keep pairing new devices until they expired)
	{`ALTER TABLE pairing_codes ADD COLUMN created_by TEXT NOT NULL DEFAULT ''`, ""},
	// the replaced token's rotation-window lookup (MachineByToken's second query) is indexed
	{`CREATE INDEX machines_token_prev ON machines(token_prev)`, ""},
	// when a provider's key was saved (ms): a Claude subscription's token runs out a year
	// after (Provider.Expires); providers from before count from when they were made
	{`ALTER TABLE providers ADD COLUMN key_set INTEGER NOT NULL DEFAULT 0`, `UPDATE providers SET key_set=created`},
	// the body's line count, kept at write time (mail notice budgets and handovers read it
	// without the body); rows from before are counted once here (a trailing newline ends a
	// line without starting another, as MailLines counts)
	{`ALTER TABLE mailbox ADD COLUMN lines INTEGER NOT NULL DEFAULT 0`,
		`UPDATE mailbox SET lines = CASE
			WHEN length(body)=0 THEN 0
			WHEN substr(body,-1,1)=char(10) THEN length(body)-length(replace(body,char(10),''))
			ELSE length(body)-length(replace(body,char(10),''))+1 END`},
	// which mail in the current turn's grant gave its permission/mentions: UndeliverMail
	// lowers the turn's grant when a handed-over message is put back to waiting
	{`CREATE TABLE IF NOT EXISTS grant_mail(thread_id TEXT NOT NULL, mail_id INTEGER NOT NULL,
		push INTEGER NOT NULL DEFAULT 0, pr INTEGER NOT NULL DEFAULT 0,
		ask TEXT NOT NULL DEFAULT '', mentions TEXT NOT NULL DEFAULT '', user_turn INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY(thread_id, mail_id))`, ""},
	// the open mentions at the turn's start (ConfirmMail): an undo removes only what the
	// undone message added, never mentions the user left open from an earlier turn
	{`CREATE TABLE IF NOT EXISTS grant_base(thread_id TEXT PRIMARY KEY, mentions TEXT NOT NULL DEFAULT '', used TEXT NOT NULL DEFAULT '', created INTEGER NOT NULL DEFAULT 0)`, ""},
	// a Claude subscription's latest plan limits, as Anthropic reported them (PlanReading; '': none)
	{`ALTER TABLE providers ADD COLUMN plan_limits TEXT NOT NULL DEFAULT ''`, ""},
	// requests older than the usage table keeps, summed (FoldUsage): day is when it started (ms)
	{`CREATE TABLE usage_daily(day INTEGER NOT NULL, project_id TEXT NOT NULL, model_id TEXT NOT NULL, operator INTEGER NOT NULL,
		input INTEGER NOT NULL, output INTEGER NOT NULL, cached INTEGER NOT NULL, cache_write INTEGER NOT NULL,
		cost REAL NOT NULL, requests INTEGER NOT NULL, PRIMARY KEY(day, project_id, model_id, operator)) WITHOUT ROWID`, ""},
	// the models a chat's folded requests used (an export picks chats by them)
	{`CREATE TABLE usage_models(thread_id TEXT NOT NULL, model_id TEXT NOT NULL, PRIMARY KEY(thread_id, model_id)) WITHOUT ROWID`, ""},
	// a project's stage agents (Stages, JSON). It takes over the advisor column, which nothing
	// reads any more; the server's default advisor is gone, so a project that followed it has none
	{`ALTER TABLE projects ADD COLUMN stages TEXT NOT NULL DEFAULT '{}'`,
		`UPDATE projects SET stages=json_object('advisor', json_object('model', advisor, 'effort', '')) WHERE advisor NOT IN ('', 'off');
DELETE FROM settings WHERE key='advisor_model'`},
	// the reasoning effort of a project's agent model
	{`ALTER TABLE projects ADD COLUMN default_agent_effort TEXT NOT NULL DEFAULT ''`, ""},
	// a chat's folded requests, summed per model (ChatUsage). folded_before: a fold from before
	// these columns dropped some of them, so the sums are short
	{`ALTER TABLE usage_models ADD COLUMN input INTEGER NOT NULL DEFAULT 0;
ALTER TABLE usage_models ADD COLUMN output INTEGER NOT NULL DEFAULT 0;
ALTER TABLE usage_models ADD COLUMN cached INTEGER NOT NULL DEFAULT 0;
ALTER TABLE usage_models ADD COLUMN cache_write INTEGER NOT NULL DEFAULT 0;
ALTER TABLE usage_models ADD COLUMN cost REAL NOT NULL DEFAULT 0;
ALTER TABLE usage_models ADD COLUMN requests INTEGER NOT NULL DEFAULT 0;
ALTER TABLE usage_models ADD COLUMN folded_before INTEGER NOT NULL DEFAULT 0`, `UPDATE usage_models SET folded_before=1`},
	// a chat's agents, for the walk down its tree (ChatUsage) and Children
	{`CREATE INDEX threads_parent ON threads(parent_id)`, ""},
	// Operator as one conversation over every project (operator.go): the project an older app
	// opened it from, the turns its followed chats started since the user last spoke, the notes
	// that start them, and the chats it follows
	{`ALTER TABLE op_conversations ADD COLUMN origin TEXT NOT NULL DEFAULT '';
ALTER TABLE op_conversations ADD COLUMN wakes INTEGER NOT NULL DEFAULT 0;
ALTER TABLE op_queue ADD COLUMN wake INTEGER NOT NULL DEFAULT 0;
ALTER TABLE op_proposals ADD COLUMN chat TEXT NOT NULL DEFAULT ''`, ""},
	{opFollowsTable, opFollowsIndex},
	// files the user sends Operator
	{`ALTER TABLE op_queue ADD COLUMN attachments TEXT NOT NULL DEFAULT ''`, ""},
	// the ChatGPT plan's sign-in, but for its access token, the provider's key (chatgptplan.go)
	{`ALTER TABLE providers ADD COLUMN credential TEXT NOT NULL DEFAULT ''`, ""},
	{`CREATE UNIQUE INDEX providers_one_chatgpt_plan ON providers(kind) WHERE kind='chatgpt-plan'`, ""},
	{`CREATE UNIQUE INDEX providers_one_grok_plan ON providers(kind) WHERE kind='grok-plan'`, ""},
}

type Store struct {
	db   *sql.DB
	path string
	// credentials encryption (vault.go), published atomically: readers (unseal) don't hold
	// s.mu, and a rotation swaps the cipher mid-flight. prevAEAD keeps the cipher a rotation
	// retired, so a read that straddles the re-seal's commit still opens. vaultKey is the
	// key in use (the export and the rotation work from it, not from the file on disk),
	// guarded by s.mu.
	aead     atomic.Pointer[vaultCipher]
	prevAEAD atomic.Pointer[vaultCipher]
	// prevAEDSince is when prevAEAD was stored (ms; 0: none): the retired cipher is for reads
	// straddling the re-seal's commit, and a bounded time after the rotation it goes (vault.go)
	prevAEDSince atomic.Int64
	vaultKey     []byte
	mu           sync.Mutex // serialises writes; SQLite has one writer anyway
	// creds: CredentialsVersion (vault.go)
	creds atomic.Uint64
}

// Durable makes every commit so far survive a power cut (synchronous NORMAL leaves the last
// ones to the next checkpoint): before something outside the database is undone for good on
// their word, such as a blob's file removed once its row is gone. A committed frame is in the
// WAL, synced here, or already checkpointed into the database, which the checkpoint synced.
func (s *Store) Durable() error {
	f, err := os.Open(s.path + "-wal")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func Open(path string) (*Store, error) {
	// secure_delete: replaced and deleted values (secrets) are overwritten on disk, on every
	// pooled connection. synchronous NORMAL: with WAL, a commit is not synced to disk on its
	// own (the WAL is, at each checkpoint): a process crash loses nothing, a power cut or OS
	// crash may lose the last commits, never the database's consistency; what acts outside
	// the database on a commit's word calls Durable first. (SQLite's default, FULL, synced
	// every event: 1.5 ms each.) _txlock immediate: a transaction takes the write lock as it
	// begins, where busy_timeout waits for it; one that reads first and then writes would fail
	// at once with SQLITE_BUSY when another connection writes meanwhile.
	db, err := sql.Open("sqlite", "file:"+path+"?_txlock=immediate&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=secure_delete(on)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	if err := checkSchemaVersion(db); err != nil { // a database from a newer Switchboard
		db.Close()
		return nil, err
	}
	if _, err := db.Exec(schema); err != nil {
		return nil, fmt.Errorf("schema: %w", err)
	}
	if _, err := db.Exec(reviewSchema); err != nil {
		return nil, fmt.Errorf("review schema: %w", err)
	}
	if _, err := db.Exec(pullsSchema); err != nil { // pull requests chats opened (pulls.go)
		return nil, fmt.Errorf("pull requests schema: %w", err)
	}
	if _, err := db.Exec(todoLinksSchema); err != nil { // todo items' agents (todolinks.go)
		return nil, fmt.Errorf("todo links schema: %w", err)
	}
	if _, err := db.Exec(mcpSchema); err != nil { // connected tools (mcp.go)
		return nil, fmt.Errorf("connected tools schema: %w", err)
	}
	if _, err := db.Exec(mentionsSchema); err != nil { // models the user mentioned, open (mentions.go)
		return nil, fmt.Errorf("open mentions schema: %w", err)
	}
	if _, err := db.Exec(pendingSchema); err != nil { // spawns refused at the agent limit (pending.go)
		return nil, fmt.Errorf("pending spawns schema: %w", err)
	}
	if _, err := db.Exec(timerSchema); err != nil { // chats' timers (timers.go)
		return nil, fmt.Errorf("timers schema: %w", err)
	}
	if _, err := db.Exec(feedSchema); err != nil { // the project's feed (feed.go)
		return nil, fmt.Errorf("feed schema: %w", err)
	}
	if _, err := db.Exec(workSchema); err != nil { // Work cards' read marks (work.go)
		return nil, fmt.Errorf("work schema: %w", err)
	}
	if _, err := db.Exec(netGrantSchema); err != nil { // network requests' chat grants and their audit (netgrant.go)
		return nil, fmt.Errorf("net grants schema: %w", err)
	}
	if _, err := db.Exec(authSchema); err != nil { // device auth: devices, pairing codes, confirmations, audit (auth.go)
		return nil, fmt.Errorf("auth schema: %w", err)
	}
	if _, err := db.Exec(vaultKeysSchema); err != nil { // vault keys kept from rotations (vault.go)
		return nil, fmt.Errorf("vault keys schema: %w", err)
	}
	for _, f := range []string{path, path + "-wal", path + "-shm"} { // transcripts: this user's only
		if err := os.Chmod(f, 0o600); err != nil && !os.IsNotExist(err) {
			return nil, err
		}
	}
	for _, m := range migrations {
		if err := migrate(db, m.add, m.then); err != nil {
			return nil, err
		}
	}
	if _, err := db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, SchemaVersion())); err != nil {
		return nil, err
	}
	// Devices and their tokens are gone: whatever reaches the server may use it.
	if _, err := db.Exec(`DROP TABLE IF EXISTS devices`); err != nil {
		return nil, err
	}
	// Once: usage recorded before costs were (or before the model had prices) is priced at
	// the model's prices now.
	var done string
	if db.QueryRow(`SELECT value FROM settings WHERE key='usage_backfilled'`).Scan(&done) != nil {
		if _, err := db.Exec(`UPDATE usage SET cost = (
				(usage.input + usage.cache_write) * json_extract(m.caps, '$.price_in')
				+ usage.cached * COALESCE(NULLIF(json_extract(m.caps, '$.price_cached'), 0), json_extract(m.caps, '$.price_in'))
				+ usage.output * json_extract(m.caps, '$.price_out')) / 1e6
			FROM models m WHERE usage.model_id = m.id AND usage.cost = 0
				AND json_extract(m.caps, '$.price_in') IS NOT NULL AND json_extract(m.caps, '$.price_out') IS NOT NULL`); err != nil {
			return nil, fmt.Errorf("pricing old usage: %w", err)
		}
		if _, err := db.Exec(`INSERT OR REPLACE INTO settings(key,value) VALUES('usage_backfilled','1')`); err != nil {
			return nil, err
		}
	}
	// Once: html artifacts' titles stored with their entities ("mobile &amp; desktop") are decoded.
	if n, err := unescapeArtifactTitles(db); err != nil {
		return nil, fmt.Errorf("artifact titles: %w", err)
	} else if n > 0 {
		log.Printf("store: decoded the entities in %d artifact titles", n)
	}
	if err := uniqueProviderNames(db); err != nil {
		return nil, err
	}
	return &Store{db: db, path: path}, nil
}

// uniqueProviderNames runs once, in one transaction: provider names became unique (case
// aside), so a name used twice gets " (2)", " (3)"… by creation order, skipping names taken.
func uniqueProviderNames(db *sql.DB) error {
	var done string
	if db.QueryRow(`SELECT value FROM settings WHERE key='provider_names_unique'`).Scan(&done) == nil {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	all, err := loadProviderNames(tx)
	if err != nil {
		return err
	}
	for i, r := range all {
		if !all[:i].taken(r.name, "") {
			continue
		}
		name := all.free(strings.TrimSpace(r.name))
		all[i].name = name
		if _, err := tx.Exec(`UPDATE providers SET name=? WHERE id=?`, name, r.id); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT OR REPLACE INTO settings(key,value) VALUES('provider_names_unique','1')`); err != nil {
		return err
	}
	return tx.Commit()
}

// providerNames are the providers' ids and names, by creation order. Names compare with
// strings.EqualFold (Unicode case folding; SQLite's lower() only knows ASCII).
type providerNames []struct{ id, name string }

func loadProviderNames(q interface {
	Query(string, ...any) (*sql.Rows, error)
}) (providerNames, error) {
	rows, err := q.Query(`SELECT id,name FROM providers ORDER BY created, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out providerNames
	for rows.Next() {
		var r struct{ id, name string }
		if err := rows.Scan(&r.id, &r.name); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// taken: a provider other than except has that name, case aside.
func (ns providerNames) taken(name, except string) bool {
	for _, n := range ns {
		if n.id != except && strings.EqualFold(strings.TrimSpace(n.name), strings.TrimSpace(name)) {
			return true
		}
	}
	return false
}

// free is name, or the first of "name (2)", "name (3)"… no provider has.
func (ns providerNames) free(name string) string {
	if !ns.taken(name, "") {
		return name
	}
	for i := 2; ; i++ {
		if n := fmt.Sprintf("%s (%d)", name, i); !ns.taken(n, "") {
			return n
		}
	}
}

// migrate applies one migration and its follow-up in a single transaction.
func migrate(db *sql.DB, add, then string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(add); err != nil {
		if msg := err.Error(); strings.Contains(msg, "duplicate column") || strings.Contains(msg, "already exists") {
			return nil // already applied
		}
		return fmt.Errorf("migration %q: %w", add, err)
	}
	start, rows := time.Now(), int64(0)
	if then != "" {
		r, err := tx.Exec(then)
		if err != nil {
			return fmt.Errorf("migration %q: %w", then, err)
		}
		rows, _ = r.RowsAffected()
	}
	fill := migrationFills[add]
	if fill != nil {
		n, err := fill(tx)
		if err != nil {
			return fmt.Errorf("migration %.80q: %w", add, err)
		}
		rows += n
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// (applied now, once: what it was, how many rows its follow-ups changed and how long it took)
	if then != "" || fill != nil {
		log.Printf("store: migrated: %.80s (%d rows, %s)", add, rows, time.Since(start).Round(time.Millisecond))
	}
	return nil
}

// migrationFills: the Go follow-ups of migrations (by their add), for what SQL can't do.
var migrationFills = map[string]func(*sql.Tx) (int64, error){
	blobRefsTable: backfillBlobRefs,
}

func (s *Store) Close() error { return s.db.Close() }

func NewID(prefix string) string {
	b := make([]byte, 5)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

func now() int64 { return time.Now().UnixMilli() }

// ---------- providers & models ----------

type Provider struct {
	ID      string `json:"id"`
	Name    string `json:"name"` // unique among providers, case aside
	Kind    string `json:"kind"` // openai-compatible | anthropic | openai | google
	BaseURL string `json:"base_url"`
	APIKey  string `json:"-"`
	HasKey  bool   `json:"has_key"`
	Created int64  `json:"created"`
	// ServiceTier: OpenRouter's service_tier sent with every request ("" sends none: the
	// workspace's default). Set by the user only; agents can't choose it.
	ServiceTier string `json:"service_tier"`
	// KeySet: when the key was saved (ms: made, or replaced)
	KeySet int64 `json:"key_set"`
	// Expires: when the key runs out (ms), for a kind whose keys do (keyLife); absent otherwise
	Expires int64 `json:"expires,omitempty"`
	// ChatGPTPlan, GrokPlan: the account and state of that plan (the engine fills it; nil otherwise)
	ChatGPTPlan *PlanStatus `json:"chatgpt_plan,omitempty"`
	GrokPlan    *PlanStatus `json:"grok_plan,omitempty"`
}

// keyLife is how long a kind's keys last (ms): a Claude subscription's `claude setup-token`
// token a year (Anthropic's docs; counted from when it was saved here, as the token's own date
// can't be read). Kinds not listed keep theirs until the vendor revokes them.
var keyLife = map[string]int64{"claude-subscription": 365 * 24 * 60 * 60 * 1000}

func (p *Provider) setExpires() {
	if life := keyLife[p.Kind]; life > 0 && p.KeySet > 0 && p.APIKey != "" { // (no key: nothing runs out)
		p.Expires = p.KeySet + life
	}
}

// ErrNameTaken: another provider has that name. It reads as a conflict (409).
type ErrNameTaken struct{ Name string }

func (e *ErrNameTaken) Error() string {
	return fmt.Sprintf("a connection named %q already exists", e.Name)
}
func (e *ErrNameTaken) Is(err error) bool { return err == ErrConflict }

// nameTaken: a provider other than id is named name (case aside). Callers hold s.mu.
func (s *Store) nameTaken(name, id string) (bool, error) {
	ns, err := loadProviderNames(s.db)
	return err == nil && ns.taken(name, id), err
}

// FreeProviderName is name, or "name (2)", "name (3)"… when it's taken.
func (s *Store) FreeProviderName(name string) (string, error) {
	ns, err := loadProviderNames(s.db)
	if err != nil {
		return "", err
	}
	return ns.free(strings.TrimSpace(name)), nil
}

type Caps struct {
	Tools   *bool  `json:"tools,omitempty"`
	Vision  *bool  `json:"vision,omitempty"`
	Context int    `json:"context,omitempty"`
	Reason  *bool  `json:"reasoning,omitempty"`
	Note    string `json:"note,omitempty"`
	// Prices in USD per million tokens, set by the user (0: free or unknown). Cache reads
	// cost PriceCached (PriceIn when unset); cache writes are priced as input.
	PriceIn     float64 `json:"price_in,omitempty"`
	PriceOut    float64 `json:"price_out,omitempty"`
	PriceCached float64 `json:"price_cached,omitempty"`
	// The user's context size for the model, over what the endpoint reports (Context).
	ContextUser int `json:"context_user,omitempty"`
	// The model's display name. Stored: the vendor's ("Claude Opus 5.5"), when it gives one,
	// refreshed with the model list. Read (Model, Models): the user's LabelUser when they gave
	// one, else the vendor's: what every app and message shows.
	Label string `json:"label,omitempty"`
	// LabelUser: the user's own display name for the model ("": none), kept through refreshes.
	LabelUser string `json:"label_user,omitempty"`
	// Priced: the prices come from the vendor's catalog (OpenRouter) and follow it on every
	// refresh, rather than being set by the user.
	Priced bool `json:"priced,omitempty"`
	// Efforts: the reasoning effort levels the model takes, low to high (a subset of
	// minimal low medium high xhigh max); none: no choice. DefaultEffort: the vendor's
	// default, "" when it doesn't say. A listing that knows sets Efforts non-nil, even empty.
	Efforts       []string `json:"efforts,omitempty"`
	DefaultEffort string   `json:"default_effort"`
	// Params are the vendor's own settings a Grok plan sends with the model, and EffortParam the
	// one that takes the effort (set together with Efforts).
	Params      []ModelParam `json:"params,omitempty"`
	EffortParam string       `json:"effort_param,omitempty"`
}

type ModelParam struct {
	ID    string `json:"id"`
	Value string `json:"value"`
}

// HasEffort: the model takes that effort level.
func (c Caps) HasEffort(level string) bool {
	for _, l := range c.Efforts {
		if l == level {
			return true
		}
	}
	return false
}

// DefaultContext is assumed when neither the endpoint nor the user gives a model's context
// size. Agents compact their conversation as it nears the limit, so too small only
// compacts early, while unknown would never compact at all.
const DefaultContext = 128000

// ContextLimit is the context size agents work with, and whether it is known.
func (c Caps) ContextLimit() (int, bool) {
	switch {
	case c.ContextUser > 0:
		return c.ContextUser, true
	case c.Context > 0:
		return c.Context, true
	}
	return DefaultContext, false
}

type Model struct {
	ID         string `json:"id"` // provider_id/name
	ProviderID string `json:"provider_id"`
	Name       string `json:"name"`
	Caps       Caps   `json:"caps"`
	Tested     int64  `json:"tested"`
	// Untested: a self-hosted model whose capability test hasn't run yet. Nothing has said
	// what it can do, so chats treat it as text-only (no images) until it is tested.
	Untested bool `json:"untested,omitempty"`
	// Testing: its capability test is running now (filled by the engine, not stored).
	Testing bool `json:"testing,omitempty"`
}

// modelCols are a Model's columns; untested is worked out from its provider's kind.
const modelCols = `id,provider_id,name,caps,tested,
	COALESCE(tested=0 AND (SELECT kind FROM providers WHERE providers.id=models.provider_id)='openai-compatible', 0)`

func (s *Store) CreateProvider(name, kind, baseURL, key string) (*Provider, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.credentialsChanged()
	name = strings.TrimSpace(name)
	if taken, err := s.nameTaken(name, ""); err != nil {
		return nil, err
	} else if taken {
		return nil, &ErrNameTaken{name}
	}
	p := &Provider{ID: NewID("pv_"), Name: name, Kind: kind, BaseURL: strings.TrimRight(baseURL, "/"), APIKey: key, Created: now()}
	switch kind {
	case ChatGPTPlanKind:
		p.ID = ChatGPTPlanID
	case GrokPlanKind:
		p.ID = GrokPlanID
	}
	p.KeySet = p.Created
	_, err := s.db.Exec(`INSERT INTO providers(id,name,kind,base_url,api_key,created,key_set) VALUES(?,?,?,?,?,?,?)`, p.ID, p.Name, p.Kind, p.BaseURL, s.seal("providers.api_key", p.APIKey), p.Created, p.KeySet)
	p.HasKey = key != ""
	p.setExpires()
	return p, err
}

func (s *Store) Providers() ([]Provider, error) {
	rows, err := s.db.Query(`SELECT id,name,kind,base_url,api_key,created,service_tier,key_set FROM providers ORDER BY created`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Provider
	for rows.Next() {
		var p Provider
		if err := rows.Scan(&p.ID, &p.Name, &p.Kind, &p.BaseURL, &p.APIKey, &p.Created, &p.ServiceTier, &p.KeySet); err != nil {
			return nil, err
		}
		if p.APIKey, err = s.unseal("providers.api_key", p.APIKey); err != nil {
			return nil, err
		}
		p.HasKey = p.APIKey != ""
		p.setExpires()
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) Provider(id string) (*Provider, error) {
	var p Provider
	err := s.db.QueryRow(`SELECT id,name,kind,base_url,api_key,created,service_tier,key_set FROM providers WHERE id=?`, id).Scan(&p.ID, &p.Name, &p.Kind, &p.BaseURL, &p.APIKey, &p.Created, &p.ServiceTier, &p.KeySet)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err == nil {
		p.APIKey, err = s.unseal("providers.api_key", p.APIKey)
	}
	p.HasKey = p.APIKey != ""
	p.setExpires()
	return &p, err
}

// ProviderKind is a provider's kind (its key isn't read).
func (s *Store) ProviderKind(id string) (string, error) {
	var kind string
	err := s.db.QueryRow(`SELECT kind FROM providers WHERE id=?`, id).Scan(&kind)
	return kind, err
}

// HasProviderKind: a provider of this kind is set up (its keys aren't read).
func (s *Store) HasProviderKind(kind string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM providers WHERE kind=?`, kind).Scan(&n)
	return n > 0, err
}

// SetProviderKey replaces a provider's API key (reconnecting an account). It may be another
// account's, so the plan limits read with the old one go.
func (s *Store) SetProviderKey(id, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.credentialsChanged()
	res, err := s.db.Exec(`UPDATE providers SET api_key=?,key_set=?,plan_limits='' WHERE id=?`, s.seal("providers.api_key", key), now(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// RenameProvider gives a provider a new name, refused when another has it (case aside).
func (s *Store) RenameProvider(id, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	name = strings.TrimSpace(name)
	if taken, err := s.nameTaken(name, id); err != nil {
		return err
	} else if taken {
		return &ErrNameTaken{name}
	}
	return s.updateProvider(`UPDATE providers SET name=? WHERE id=?`, name, id)
}

// SetProviderTier records the service tier sent with the provider's requests ("": none).
func (s *Store) SetProviderTier(id, tier string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.updateProvider(`UPDATE providers SET service_tier=? WHERE id=?`, tier, id)
}

func (s *Store) updateProvider(q string, args ...any) error {
	res, err := s.db.Exec(q, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) DeleteProvider(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.credentialsChanged()
	if _, err := s.db.Exec(`DELETE FROM models WHERE provider_id=?`, id); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM providers WHERE id=?`, id)
	return err
}

// SyncModels makes the provider's model list match names. What the endpoint reports about a
// model (initial) is applied to new and known models alike; test results and prices stay.
func (s *Store) SyncModels(providerID string, names []string, initial map[string]Caps) error {
	_, _, err := s.syncModels(providerID, names, initial, true)
	return err
}

// AddModels is SyncModels for a listing nobody asked for: a model it leaves out stays (it may be
// in use, and its server away only for now). It says how many models are new, and whether
// anything changed; ErrNotFound when the provider went meanwhile.
func (s *Store) AddModels(providerID string, names []string, initial map[string]Caps) (added int, changed bool, err error) {
	return s.syncModels(providerID, names, initial, false)
}

func (s *Store) syncModels(providerID string, names []string, initial map[string]Caps, drop bool) (added int, changed bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var there int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM providers WHERE id=?`, providerID).Scan(&there); err != nil {
		return 0, false, err
	} else if there == 0 { // (removed while its models were listed)
		return 0, false, ErrNotFound
	}
	keep := map[string]bool{}
	for _, n := range names {
		id := providerID + "/" + n
		keep[id] = true
		var caps string
		err := s.db.QueryRow(`SELECT caps FROM models WHERE id=?`, id).Scan(&caps)
		if errors.Is(err, sql.ErrNoRows) {
			b, _ := json.Marshal(initial[n])
			if _, err := s.db.Exec(`INSERT INTO models(id,provider_id,name,caps) VALUES(?,?,?,?)`, id, providerID, n, string(b)); err != nil {
				return added, changed, err
			}
			added, changed = added+1, true
			continue
		} else if err != nil {
			return added, changed, err
		}
		var c Caps
		_ = json.Unmarshal([]byte(caps), &c)
		in := initial[n]
		if in.Context > 0 {
			c.Context = in.Context
		}
		for _, f := range []struct{ dst, src **bool }{{&c.Tools, &in.Tools}, {&c.Vision, &in.Vision}, {&c.Reason, &in.Reason}} {
			if *f.src != nil {
				*f.dst = *f.src
			}
		}
		if in.Label != "" {
			c.Label = in.Label
		}
		if in.Efforts != nil { // (the vendor said: even none)
			c.Efforts, c.DefaultEffort = in.Efforts, in.DefaultEffort
			c.Params, c.EffortParam = in.Params, in.EffortParam
		}
		if in.Priced { // the vendor's catalog prices follow the vendor
			c.PriceIn, c.PriceOut, c.PriceCached, c.Priced = in.PriceIn, in.PriceOut, in.PriceCached, true
		}
		b, _ := json.Marshal(c)
		if string(b) == caps {
			continue
		}
		if _, err := s.db.Exec(`UPDATE models SET caps=? WHERE id=?`, string(b), id); err != nil {
			return added, changed, err
		}
		changed = true
	}
	if !drop {
		return added, changed, nil
	}
	rows, err := s.db.Query(`SELECT id FROM models WHERE provider_id=?`, providerID)
	if err != nil {
		return added, changed, err
	}
	var gone []string
	for rows.Next() {
		var id string
		_ = rows.Scan(&id)
		if !keep[id] {
			gone = append(gone, id)
		}
	}
	rows.Close()
	for _, id := range gone {
		if _, err := s.db.Exec(`DELETE FROM models WHERE id=?`, id); err != nil {
			return added, changed, err
		}
		changed = true
	}
	return added, changed, nil
}

// UpdateModelTest records a capability test's results: test changes the caps as they are
// now (not as they were when the test started, so the user's context size or prices set
// meanwhile stay), and the model counts as tested from now.
func (s *Store) UpdateModelTest(id string, test func(*Caps)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var raw string
	if err := s.db.QueryRow(`SELECT caps FROM models WHERE id=?`, id).Scan(&raw); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	var c Caps
	_ = json.Unmarshal([]byte(raw), &c)
	test(&c)
	b, _ := json.Marshal(c)
	_, err := s.db.Exec(`UPDATE models SET caps=?, tested=? WHERE id=?`, string(b), now(), id)
	return err
}

// SetModelNote records a note about the model (why its test failed) without counting it as
// tested.
func (s *Store) SetModelNote(id, note string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE models SET caps=json_set(caps, '$.note', ?) WHERE id=?`, note, id)
	return err
}

// SetModelLabel records the user's display name for a model ("" goes back to the vendor's).
func (s *Store) SetModelLabel(id, label string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	q, args := `UPDATE models SET caps=json_set(caps, '$.label_user', ?) WHERE id=?`, []any{label, id}
	if label == "" {
		q, args = `UPDATE models SET caps=json_remove(caps, '$.label_user') WHERE id=?`, []any{id}
	}
	res, err := s.db.Exec(q, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetModelContext records the user's context size for a model (0: what the endpoint says).
func (s *Store) SetModelContext(id string, tokens int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE models SET caps=json_set(caps, '$.context_user', ?) WHERE id=?`, tokens, id)
	return err
}

// SetModelEfforts records a model's effort levels without touching the rest of its caps or
// when it was tested.
func (s *Store) SetModelEfforts(id string, efforts []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if efforts == nil {
		efforts = []string{}
	}
	b, _ := json.Marshal(efforts)
	_, err := s.db.Exec(`UPDATE models SET caps=json_set(caps, '$.efforts', json(?)) WHERE id=?`, string(b), id)
	return err
}

// SetModelPrices records the user's prices without touching the test results.
func (s *Store) SetModelPrices(id string, in, out, cached float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE models SET caps=json_set(caps, '$.price_in', ?, '$.price_out', ?, '$.price_cached', ?) WHERE id=?`, in, out, cached, id)
	return err
}

func (s *Store) Models() ([]Model, error) {
	rows, err := s.db.Query(`SELECT ` + modelCols + ` FROM models ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Model
	for rows.Next() {
		var m Model
		var caps string
		if err := rows.Scan(&m.ID, &m.ProviderID, &m.Name, &caps, &m.Tested, &m.Untested); err != nil {
			return nil, err
		}
		m.Caps = readCaps(caps)
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) Model(id string) (*Model, error) {
	var m Model
	var caps string
	err := s.db.QueryRow(`SELECT `+modelCols+` FROM models WHERE id=?`, id).Scan(&m.ID, &m.ProviderID, &m.Name, &caps, &m.Tested, &m.Untested)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	m.Caps = readCaps(caps)
	return &m, err
}

// readCaps reads a model's stored caps as they're shown: its label the user's, when they gave
// one. (What changes caps reads them as stored, so the vendor's label stays there.)
func readCaps(raw string) Caps {
	var c Caps
	_ = json.Unmarshal([]byte(raw), &c)
	if c.LabelUser != "" {
		c.Label = c.LabelUser
	}
	return c
}

// ---------- projects & secrets ----------

// Repo is one repository attached to a project. URL may be an https:// or ssh:// URL or a
// local path, as the repository policy allows (core/repopolicy.go); the server clones it
// (never inside containers) with a connection's credentials or none.
type Repo struct {
	Name   string `json:"name"`
	URL    string `json:"url"`
	Branch string `json:"branch,omitempty"`
	Conn   string `json:"conn,omitempty"` // connection (GitHub/GitLab) that grants access
}

type Project struct {
	ID           string            `json:"id"`
	Name         string            `json:"name"`
	Repos        []Repo            `json:"repos"`
	Bootstrap    string            `json:"bootstrap"`
	StartHook    string            `json:"start_hook"`
	Env          map[string]string `json:"env"`
	DefaultModel string            `json:"default_model"`
	Network      string            `json:"network"`    // open | restricted | none
	Permission   string            `json:"permission"` // auto (the container is the sandbox) | ask (commands and edits wait for the user)
	// MachineLabels: chats run only on machines that have all of these labels (none: any).
	MachineLabels []string `json:"machine_labels"`
	// FallbackModel: chats switch to it when their provider keeps limiting requests ("": wait).
	FallbackModel string `json:"fallback_model"`
	// Stages: the models that plan, advise, test and review its agents' work. In JSON, also
	// "advisor": the advisor slot's model, "off" for none (MarshalJSON: apps before level 3).
	Stages Stages `json:"stages"`
	// DefaultEffort: the reasoning effort its chats use when they set none ("": the model's
	// default), for models that take that level.
	DefaultEffort string `json:"default_effort"`
	// DefaultAgentModel: the model agents start on when spawn_agent names none ("": the
	// model of the chat that starts them).
	DefaultAgentModel string `json:"default_agent_model"`
	// DefaultAgentEffort: the reasoning effort of agents on DefaultAgentModel ("": none of their
	// own); a level that model takes, and "" without one.
	DefaultAgentEffort string `json:"default_agent_effort"`
	// Docker: "off" when its agents may not run Docker, "on" when set on ("": on, the default; internal/chatvm).
	// In JSON: "on" or "off", with docker_default (MarshalJSON)
	Docker string `json:"docker"`
	// Android: "on" when its agents may start an Android device ("": off; internal/chatdev),
	// AndroidAPI and AndroidProfile the device they get (0, "": the defaults)
	Android        string `json:"android"`
	AndroidAPI     int    `json:"android_api"`
	AndroidProfile string `json:"android_profile"`
	// Browser: "on" or "off" when the project set its agents' browser, "" when it follows the
	// server's default (BrowserDefaultKey: on unless turned off). In JSON: "on" or "off", with
	// browser_default (MarshalJSON). BrowserShape its browsers' shape ("": desktop);
	// BrowserWebGL software WebGL in them (internal/chatweb).
	Browser      string `json:"browser"`
	BrowserShape string `json:"browser_shape"`
	BrowserWebGL bool   `json:"browser_webgl"`
	// browserDefaultOff: the server's default was off when the store read the project (what
	// browser reads as while it's "")
	browserDefaultOff bool
	Allow             []string `json:"allow"` // restricted: domains, *.wildcards, or @presets
	Image             string   `json:"image"`
	ImageHash         string   `json:"image_hash"`
	BuildStatus       string   `json:"build_status"`
	BuildLog          string   `json:"build_log,omitempty"`
	// BuildMachine (its id) and BuildMachineName: the machine that built the image last; with
	// BuildSeconds, how long that took (0: not known, or it was there already)
	BuildMachine     string `json:"build_machine,omitempty"`
	BuildMachineName string `json:"build_machine_name,omitempty"`
	BuildSeconds     int    `json:"build_seconds,omitempty"`
	// BuildReason: why the image isn't built, with build_status "none": "no_machine" (no machine
	// was online to build it; it's built when one comes online, or at the next chat's start)
	BuildReason string `json:"build_reason,omitempty"`
	Created     int64  `json:"created"`
}

const projectCols = `id,name,repos,bootstrap,start_hook,env,default_model,network,allow,image,image_hash,build_status,build_log,created,permission,machine_labels,fallback_model,stages,default_effort,default_agent_model,default_agent_effort,build_machine,build_machine_name,build_seconds,build_reason,docker,android,android_api,android_profile,browser,browser_shape,browser_webgl`

// BrowserDefaultKey is the server's default for its projects' browser ("0": off; anything
// else, or none: on).
const BrowserDefaultKey = "resources_browser_on"

// BrowserOn: the project's agents get a browser (its own switch, else the server's default as
// the store read it).
func (p *Project) BrowserOn() bool {
	if p.Browser == "" {
		return !p.browserDefaultOff
	}
	return p.Browser == "on"
}

// SetBrowserDefault records the server's default for a project read elsewhere (on: true).
func (p *Project) SetBrowserDefault(on bool) { p.browserDefaultOff = !on }

// MarshalJSON writes the project with its effective Docker and browser settings: "on" or
// "off", and docker_default and browser_default when it's the default (the apps show it
// without guessing); browser_shape "" as desktop.
func (p Project) MarshalJSON() ([]byte, error) {
	type plain Project
	def := p.Docker == ""
	if def {
		p.Docker = "on"
	}
	bdef := p.Browser == ""
	if bdef {
		p.Browser = map[bool]string{true: "on", false: "off"}[!p.browserDefaultOff]
	}
	if p.BrowserShape == "" {
		p.BrowserShape = "desktop"
	}
	return json.Marshal(struct {
		plain
		Advisor        string `json:"advisor"`
		DockerDefault  bool   `json:"docker_default"`
		BrowserDefault bool   `json:"browser_default"`
	}{plain(p), cmp.Or(p.Stages.Advisor.Model, "off"), def, bdef})
}

// UnmarshalJSON reads what MarshalJSON writes: "on" with docker_default is the default's
// stored "", "on" without it an explicit on.
func (p *Project) UnmarshalJSON(b []byte) error {
	type plain Project
	var x struct {
		plain
		DockerDefault  bool `json:"docker_default"`
		BrowserDefault bool `json:"browser_default"`
	}
	if err := json.Unmarshal(b, &x); err != nil {
		return err
	}
	if x.Docker == "on" && x.DockerDefault {
		x.Docker = ""
	}
	if x.BrowserDefault {
		x.browserDefaultOff = x.Browser == "off"
		x.Browser = ""
	}
	*p = Project(x.plain)
	return nil
}

func scanProject(sc interface{ Scan(...any) error }) (*Project, error) {
	var p Project
	var env, repos, allow, labels, stages string
	if err := sc.Scan(&p.ID, &p.Name, &repos, &p.Bootstrap, &p.StartHook, &env, &p.DefaultModel, &p.Network, &allow, &p.Image, &p.ImageHash, &p.BuildStatus, &p.BuildLog, &p.Created, &p.Permission, &labels, &p.FallbackModel, &stages, &p.DefaultEffort, &p.DefaultAgentModel, &p.DefaultAgentEffort,
		&p.BuildMachine, &p.BuildMachineName, &p.BuildSeconds, &p.BuildReason, &p.Docker, &p.Android, &p.AndroidAPI, &p.AndroidProfile,
		&p.Browser, &p.BrowserShape, &p.BrowserWebGL); err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(stages), &p.Stages)
	_ = json.Unmarshal([]byte(labels), &p.MachineLabels)
	if p.MachineLabels == nil {
		p.MachineLabels = []string{}
	}
	p.Env = map[string]string{}
	_ = json.Unmarshal([]byte(env), &p.Env)
	_ = json.Unmarshal([]byte(repos), &p.Repos)
	_ = json.Unmarshal([]byte(allow), &p.Allow)
	if p.Repos == nil {
		p.Repos = []Repo{}
	}
	if p.Allow == nil {
		p.Allow = []string{}
	}
	return &p, nil
}

func (s *Store) CreateProject(p *Project) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.ID == "" {
		p.ID = NewID("pj_")
	}
	if p.Env == nil {
		p.Env = map[string]string{}
	}
	if p.Network == "" {
		p.Network = "open"
	}
	if p.Permission == "" {
		p.Permission = "auto"
	}
	p.BuildStatus = "none"
	p.Created = now()
	env, _ := json.Marshal(p.Env)
	repos, _ := json.Marshal(nonNilRepos(p.Repos))
	allow, _ := json.Marshal(nonNilStrings(p.Allow))
	labels, _ := json.Marshal(nonNilStrings(p.MachineLabels))
	stages, _ := json.Marshal(p.Stages)
	_, err := s.db.Exec(`INSERT INTO projects(`+projectCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		p.ID, p.Name, string(repos), p.Bootstrap, p.StartHook, string(env), p.DefaultModel, p.Network, string(allow), p.Image, p.ImageHash, p.BuildStatus, p.BuildLog, p.Created, p.Permission, string(labels), p.FallbackModel, string(stages), p.DefaultEffort, p.DefaultAgentModel, p.DefaultAgentEffort,
		p.BuildMachine, p.BuildMachineName, p.BuildSeconds, p.BuildReason, p.Docker, p.Android, p.AndroidAPI, p.AndroidProfile, p.Browser, p.BrowserShape, p.BrowserWebGL)
	p.browserDefaultOff = s.browserDefaultOffLocked()
	return err
}

func (s *Store) UpdateProject(p *Project) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	env, _ := json.Marshal(p.Env)
	repos, _ := json.Marshal(nonNilRepos(p.Repos))
	allow, _ := json.Marshal(nonNilStrings(p.Allow))
	labels, _ := json.Marshal(nonNilStrings(p.MachineLabels))
	stages, _ := json.Marshal(p.Stages)
	_, err := s.db.Exec(`UPDATE projects SET name=?,repos=?,bootstrap=?,start_hook=?,env=?,default_model=?,network=?,allow=?,image=?,image_hash=?,build_status=?,build_log=?,permission=?,machine_labels=?,fallback_model=?,stages=?,default_effort=?,default_agent_model=?,default_agent_effort=?,docker=?,android=?,android_api=?,android_profile=?,browser=?,browser_shape=?,browser_webgl=? WHERE id=?`,
		p.Name, string(repos), p.Bootstrap, p.StartHook, string(env), p.DefaultModel, p.Network, string(allow), p.Image, p.ImageHash, p.BuildStatus, p.BuildLog, p.Permission, string(labels), p.FallbackModel, string(stages), p.DefaultEffort, p.DefaultAgentModel, p.DefaultAgentEffort, p.Docker, p.Android, p.AndroidAPI, p.AndroidProfile,
		p.Browser, p.BrowserShape, p.BrowserWebGL, p.ID)
	return err
}

// SetProjectBuild records a project's image build (image, its hash, status, log, where it was
// built) without touching the rest of the row: a build can take minutes, and the project may
// change meanwhile.
func (s *Store) SetProjectBuild(p *Project) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE projects SET image=?,image_hash=?,build_status=?,build_log=?,build_machine=?,build_machine_name=?,build_seconds=?,build_reason=? WHERE id=?`,
		p.Image, p.ImageHash, p.BuildStatus, p.BuildLog, p.BuildMachine, p.BuildMachineName, p.BuildSeconds, p.BuildReason, p.ID)
	return err
}

// ImageBuild is a build of a project's image: its status ("ready", or "none" with Reason when
// it isn't built yet), the image, its hash, and the machine that built it, in how long.
type ImageBuild struct {
	Status, Reason                    string
	Image, Hash, Machine, MachineName string
	Seconds                           int
}

// SetProjectBootstrap sets the bootstrap script, and the image built for it, only while ok
// accepts the current script (ErrConflict otherwise).
func (s *Store) SetProjectBootstrap(id, script string, b ImageBuild, ok func(cur string) bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var cur string
	if err := s.db.QueryRow(`SELECT bootstrap FROM projects WHERE id=?`, id).Scan(&cur); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	if !ok(cur) {
		return ErrConflict
	}
	_, err := s.db.Exec(`UPDATE projects SET bootstrap=?,image=?,image_hash=?,build_status=?,build_machine=?,build_machine_name=?,build_seconds=?,build_reason=? WHERE id=?`,
		script, b.Image, b.Hash, b.Status, b.Machine, b.MachineName, b.Seconds, b.Reason, id)
	return err
}

// PendingInboxItems are a chat's unanswered inbox items whose body has action.
func (s *Store) PendingInboxItems(threadID, action string) ([]string, error) {
	rows, err := s.db.Query(`SELECT id FROM inbox WHERE thread_id=? AND answered=0 AND json_valid(body) AND json_extract(body,'$.action')=?`, threadID, action)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func nonNilRepos(r []Repo) []Repo {
	if r == nil {
		return []Repo{}
	}
	return r
}

func nonNilStrings(r []string) []string {
	if r == nil {
		return []string{}
	}
	return r
}

func (s *Store) Project(id string) (*Project, error) {
	p, err := scanProject(s.db.QueryRow(`SELECT `+projectCols+` FROM projects WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if p != nil {
		p.browserDefaultOff = s.Setting(BrowserDefaultKey) == "0"
	}
	return p, err
}

// browserDefaultOffLocked is the server's browser default (s.mu held: read without it).
func (s *Store) browserDefaultOffLocked() bool {
	var v string
	_ = s.db.QueryRow(`SELECT value FROM settings WHERE key=?`, BrowserDefaultKey).Scan(&v)
	return v == "0"
}

func (s *Store) Projects() ([]Project, error) {
	off := s.Setting(BrowserDefaultKey) == "0" // before the rows: a second connection while they're open can deadlock the pool
	rows, err := s.db.Query(`SELECT ` + projectCols + ` FROM projects ORDER BY created`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Project
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		p.BuildLog, p.browserDefaultOff = "", off
		out = append(out, *p)
	}
	return out, rows.Err()
}

type Secret struct {
	Name  string `json:"name"`
	Scope string `json:"scope"` // chat | start | build
	Value string `json:"-"`
}

func (s *Store) PutSecret(projectID, name, value, scope string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.credentialsChanged()
	_, err := s.db.Exec(`INSERT INTO secrets(project_id,name,value,scope) VALUES(?,?,?,?)
	  ON CONFLICT(project_id,name) DO UPDATE SET value=excluded.value, scope=excluded.scope`, projectID, name, s.seal("secrets.value", value), scope)
	return err
}

func (s *Store) DeleteSecret(projectID, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.credentialsChanged()
	_, err := s.db.Exec(`DELETE FROM secrets WHERE project_id=? AND name=?`, projectID, name)
	return err
}

// SecretNames lists the names of a project's secrets of one scope, sorted (values stay sealed).
func (s *Store) SecretNames(projectID, scope string) ([]string, error) {
	rows, err := s.db.Query(`SELECT name FROM secrets WHERE project_id=? AND scope=? ORDER BY name`, projectID, scope)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (s *Store) Secrets(projectID string) ([]Secret, error) {
	return s.secrets(`SELECT name,value,scope FROM secrets WHERE project_id=? ORDER BY name`, projectID)
}

// AllSecrets lists every project's secrets, registry logins too (what the server's own log is
// masked with).
func (s *Store) AllSecrets() ([]Secret, error) {
	return s.secrets(`SELECT name,value,scope FROM secrets ORDER BY project_id, name`)
}

func (s *Store) secrets(q string, args ...any) ([]Secret, error) {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Secret
	for rows.Next() {
		var x Secret
		if err := rows.Scan(&x.Name, &x.Value, &x.Scope); err != nil {
			return nil, err
		}
		if x.Value, err = s.unseal("secrets.value", x.Value); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// ---------- threads ----------

type Thread struct {
	ID        string `json:"id"`
	ProjectID string `json:"project_id"`
	ParentID  string `json:"parent_id"`
	Kind      string `json:"kind"` // orchestrator | sub | chat
	Role      string `json:"role"`
	Title     string `json:"title"`
	ModelID   string `json:"model_id"`
	Status    string `json:"status"` // idle | starting | running | done | stopped | error
	Branch    string `json:"branch"`
	SessionID string `json:"session_id"`
	Created   int64  `json:"created"`
	Updated   int64  `json:"updated"`
	Archived  bool   `json:"archived"`
	MachineID string `json:"machine_id"` // where its container runs (or last ran)
	DoneBy    string `json:"done_by"`    // marked done (and its disk freed) by "user" or an agent's chat id; "" when not
	Disk      string `json:"disk"`       // an archived chat's disk: "", "done:<by>"/"discard:<by>" (Done waits for its turn), "kept", "freed"
	Pending   int    `json:"pending"`    // undelivered mailbox messages (filled by the API, not stored)
	// Queued: the user_message events of the user's messages the agent hasn't taken yet, oldest
	// first (filled by the API, not stored): the apps mark those bubbles "Queued"
	Queued []int64 `json:"queued,omitempty"`
	// Automation: the automation that started this chat (automations.go), "" for any other.
	// Set when it's made, never changed: such a chat never gets the automation tools.
	Automation string `json:"automation,omitempty"`
	// Repos: the only repositories its workspace checks out (an automation's choice); nil: all.
	Repos []string `json:"repos,omitempty"`
	// Effort: the reasoning effort chosen for this chat ("": none; the project's default
	// applies). Always a level its model takes.
	Effort string `json:"effort"`
	// Consult: a consult agent's state ("" for any other chat): "handover" (waiting for the
	// summary of the chat that asked it), "working" (its runner was started in that chat's
	// container) or "ended" (freed; the chat is a read-only archive). core/consult.go
	Consult string `json:"consult,omitempty"`
	// ModelWait: the chat waits for its model, which couldn't be reached, and carries on by
	// itself when it answers (filled by the API, not stored: core/modelwait.go); nil otherwise
	ModelWait *ModelWait `json:"model_wait,omitempty"`
	// Resources: the chat's resources that aren't stopped (kind and state), for the places
	// that show them without asking (filled by the API and on thread events, not stored:
	// core/resources.go); none: absent
	Resources []ResourceSummary `json:"resources,omitempty"`
}

// ResourceSummary is one of a chat's resources on its row: kind ("docker") and state.
type ResourceSummary struct {
	Kind  string `json:"kind"`
	State string `json:"state"`
}

// ModelWait: since when a chat waits for its model (ms), and the error it failed with.
type ModelWait struct {
	Since int64  `json:"since"`
	Error string `json:"error"`
}

const threadCols = `id,project_id,parent_id,kind,role,title,model_id,status,branch,session_id,created,updated,archived,machine_id,done_by,disk,automation,repos,effort,consult`

func scanThread(sc interface{ Scan(...any) error }) (*Thread, error) {
	var t Thread
	var archived int
	var repos string
	err := sc.Scan(&t.ID, &t.ProjectID, &t.ParentID, &t.Kind, &t.Role, &t.Title, &t.ModelID, &t.Status, &t.Branch, &t.SessionID, &t.Created, &t.Updated, &archived, &t.MachineID, &t.DoneBy, &t.Disk, &t.Automation, &repos, &t.Effort, &t.Consult)
	t.Role = CleanRole(t.Role) // (stored as an agent wrote it, before roles were cleaned)
	t.Archived = archived == 1
	if repos != "" {
		_ = json.Unmarshal([]byte(repos), &t.Repos)
		if t.Repos == nil { // a subset recorded empty still means none of the others
			t.Repos = []string{}
		}
	}
	return &t, err
}

func (s *Store) CreateThread(t *Thread) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t.ID == "" {
		t.ID = NewID("t")
	}
	t.Created, t.Updated = now(), now()
	if t.Status == "" {
		t.Status = "idle"
	}
	repos := ""
	if t.Repos != nil {
		b, _ := json.Marshal(t.Repos)
		repos = string(b)
	}
	_, err := s.db.Exec(`INSERT INTO threads(`+threadCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		t.ID, t.ProjectID, t.ParentID, t.Kind, t.Role, t.Title, t.ModelID, t.Status, t.Branch, t.SessionID, t.Created, t.Updated, b2i(t.Archived), t.MachineID, t.DoneBy, t.Disk, t.Automation, repos, t.Effort, t.Consult)
	return err
}

func (s *Store) Thread(id string) (*Thread, error) {
	t, err := scanThread(s.db.QueryRow(`SELECT `+threadCols+` FROM threads WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return t, err
}

func (s *Store) Threads(projectID string) ([]Thread, error) {
	q := `SELECT ` + threadCols + ` FROM threads`
	var args []any
	if projectID != "" {
		q += ` WHERE project_id=?`
		args = append(args, projectID)
	}
	rows, err := s.db.Query(q+` ORDER BY created`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Thread
	for rows.Next() {
		t, err := scanThread(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

func (s *Store) Children(parentID string) ([]Thread, error) {
	rows, err := s.db.Query(`SELECT `+threadCols+` FROM threads WHERE parent_id=? ORDER BY created`, parentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Thread
	for rows.Next() {
		t, err := scanThread(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

func (s *Store) SetThreadStatus(id, status string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE threads SET status=?, updated=? WHERE id=?`, status, now(), id)
	return err
}

// SetArchived moves a chat into (or out of) its project's archive. Either way, what was
// known of its disk (and a done mark) no longer holds.
func (s *Store) SetArchived(id string, archived bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE threads SET archived=?, disk='', done_by='', updated=? WHERE id=?`, b2i(archived), now(), id)
	return err
}

// SetThreadDisk records an archived chat's disk state; false if it isn't archived (any more).
func (s *Store) SetThreadDisk(id, disk string) (bool, error) {
	return s.updateArchived(`UPDATE threads SET disk=? WHERE id=? AND archived=1`, disk, id)
}

// SetThreadDone records that a chat was marked done and freed; false if it isn't archived.
func (s *Store) SetThreadDone(id, by string) (bool, error) {
	return s.updateArchived(`UPDATE threads SET disk='freed', done_by=?, updated=? WHERE id=? AND archived=1`, by, now(), id)
}

// ResetThreadDisk forgets a chat's disk state and done mark (its container started: its
// workspace is in use again), except a Done request waiting for the turn to end.
func (s *Store) ResetThreadDisk(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE threads SET done_by='', disk=CASE WHEN disk LIKE 'done:%' OR disk LIKE 'discard:%' THEN disk ELSE '' END
		WHERE id=? AND (done_by!='' OR disk IN ('kept','freed'))`, id)
	return err
}

// ForgetDiskOnTurn: a turn started, so neither unsaved work found earlier ("kept") nor the
// user's choice to discard what was there ("discard:") still holds.
func (s *Store) ForgetDiskOnTurn(id string) (bool, error) {
	return s.updateArchived(`UPDATE threads SET disk='' WHERE id=? AND (disk='kept' OR disk LIKE 'discard:%')`, id)
}

func (s *Store) updateArchived(q string, args ...any) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(q, args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (s *Store) SetThreadField(id, field, value string) error {
	switch field {
	case "model_id", "title", "session_id", "branch", "effort", "consult":
	default:
		return fmt.Errorf("bad field %q", field)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE threads SET `+field+`=?, updated=? WHERE id=?`, value, now(), id)
	return err
}

// ---------- usage ----------

// Usage is tokens and cost, per model request when stored and summed per project and model
// when reported. Input excludes cache reads (Cached); CacheWrite is input written to cache.
// Cost is fixed when recorded, from the model's prices then.
type Usage struct {
	ProjectID  string  `json:"project_id"`
	ThreadID   string  `json:"-"`
	ProviderID string  `json:"provider_id"` // (when reported: ModelID's account)
	ModelID    string  `json:"model_id"`
	Input      int64   `json:"input"`
	Output     int64   `json:"output"`
	Cached     int64   `json:"cached"`
	CacheWrite int64   `json:"cache_write"`
	Cost       float64 `json:"cost"`
	Requests   int64   `json:"requests"`
	// Tokens is every token: Input + CacheWrite + Cached + Output
	Tokens int64 `json:"tokens"`
	// Operator: these are Operator's own requests (thread op_…, no project): the usage report's
	// "Operator" row
	Operator bool `json:"operator,omitempty"`
}

func (s *Store) AddUsage(u Usage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO usage(project_id,thread_id,model_id,input,output,cached,cache_write,cost,ts) VALUES(?,?,?,?,?,?,?,?,?)`,
		u.ProjectID, u.ThreadID, u.ModelID, u.Input, u.Output, u.Cached, u.CacheWrite, u.Cost, now())
	return err
}

// RequestUsage is one model request's usage (a chat's, as the gateway metered it).
type RequestUsage struct {
	TS         int64   `json:"ts"`
	ModelID    string  `json:"model_id"`
	Input      int64   `json:"input"`
	Output     int64   `json:"output"`
	Cached     int64   `json:"cached"`
	CacheWrite int64   `json:"cache_write"`
	Cost       float64 `json:"cost"`
}

// ThreadUsage is a chat's requests, oldest first (the newest limit of them).
func (s *Store) ThreadUsage(threadID string, limit int) ([]RequestUsage, error) {
	rows, err := s.db.Query(`SELECT ts, model_id, input, output, cached, cache_write, cost FROM
		(SELECT rowid, ts, model_id, input, output, cached, cache_write, cost FROM usage WHERE thread_id=? ORDER BY rowid DESC LIMIT ?)
		ORDER BY rowid`, threadID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []RequestUsage{}
	for rows.Next() {
		var u RequestUsage
		if err := rows.Scan(&u.TS, &u.ModelID, &u.Input, &u.Output, &u.Cached, &u.CacheWrite, &u.Cost); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// ModelUsage is what a chat and its agents used of one model.
type ModelUsage struct {
	ModelID    string  `json:"model_id"`
	Input      int64   `json:"input"`
	Output     int64   `json:"output"`
	Cached     int64   `json:"cached"`
	CacheWrite int64   `json:"cache_write"`
	Cost       float64 `json:"cost"`
	Requests   int64   `json:"requests"`
	// Tokens is every token: Input + CacheWrite + Cached + Output
	Tokens int64 `json:"tokens"`
	// AgentsTokens is the part of Tokens the chat's agents used, at any depth
	AgentsTokens int64 `json:"agents_tokens"`
}

// ChatUsage is what a chat and every chat under it used, since they were created.
type ChatUsage struct {
	Agents int64 // how many chats are under it
	// Partial: some requests were folded before their sums were kept, and aren't in Models
	Partial bool
	Models  []ModelUsage // the most tokens first
}

// chatTree is a chat (its id is the one argument) and every chat under it.
const chatTree = `WITH RECURSIVE tree(id) AS (SELECT ? UNION SELECT t.id FROM threads t JOIN tree ON t.parent_id = tree.id) `

// ChatUsage sums the requests of a chat and its agents per model: the ones still kept one by
// one and the folded ones.
func (s *Store) ChatUsage(rootID string) (*ChatUsage, error) {
	tx, err := s.db.Begin() // (one snapshot: the count and the sums are of the same chats)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	u := &ChatUsage{Models: []ModelUsage{}}
	if err := tx.QueryRow(chatTree+`SELECT COUNT(*) - 1 FROM tree`, rootID).Scan(&u.Agents); err != nil {
		return nil, err
	}
	rows, err := tx.Query(chatTree+`SELECT model_id, SUM(input), SUM(output), SUM(cached), SUM(cache_write), SUM(cost), SUM(requests),
		SUM(input+cache_write+cached+output) AS tokens, SUM(CASE WHEN thread_id = ? THEN 0 ELSE input+cache_write+cached+output END), MAX(folded_before) FROM (
			SELECT thread_id, model_id, input, output, cached, cache_write, cost, 1 AS requests, 0 AS folded_before
			FROM tree CROSS JOIN usage ON thread_id = tree.id
			UNION ALL
			SELECT thread_id, model_id, input, output, cached, cache_write, cost, requests, folded_before
			FROM tree CROSS JOIN usage_models ON thread_id = tree.id)
		GROUP BY model_id ORDER BY tokens DESC, model_id`, rootID, rootID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var m ModelUsage
		var before bool
		if err := rows.Scan(&m.ModelID, &m.Input, &m.Output, &m.Cached, &m.CacheWrite, &m.Cost, &m.Requests, &m.Tokens, &m.AgentsTokens, &before); err != nil {
			return nil, err
		}
		u.Partial = u.Partial || before
		if m.Requests > 0 { // (0: only the name of a model whose sums weren't kept)
			u.Models = append(u.Models, m)
		}
	}
	return u, rows.Err()
}

// UsageSince sums usage per project and model since a time (unix ms).
func (s *Store) UsageSince(since int64) ([]Usage, error) {
	rows, err := s.UsageIn([]Span{{since, math.MaxInt64}})
	var out []Usage
	for _, r := range rows {
		out = append(out, r.Usage)
	}
	return out, err
}

// Span is a stretch of time, From (included) to To (not), in unix ms.
type Span struct{ From, To int64 }

// SpanUsage is one project's use of one model in the Bucket-th of the spans asked for.
type SpanUsage struct {
	Bucket int `json:"bucket"`
	Usage
}

// isOperator is whether a usage row is one of Operator's own requests.
const isOperator = `project_id='' AND thread_id LIKE 'op\_%' ESCAPE '\'`

// UsageIn sums usage per project and model in each span (they may overlap), the spans in order
// and the most tokens first in each. A day already folded counts whole, in the span it starts in.
func (s *Store) UsageIn(spans []Span) ([]SpanUsage, error) {
	if len(spans) == 0 {
		return nil, nil
	}
	args := make([]any, 0, 3*len(spans))
	for i, sp := range spans {
		args = append(args, i, sp.From, sp.To)
	}
	// (CROSS JOIN: SQLite keeps this order, a search of usage_ts per span)
	rows, err := s.db.Query(`WITH span(i, a, b) AS (VALUES `+strings.TrimSuffix(strings.Repeat("(?,?,?),", len(spans)), ",")+`)
		SELECT i, project_id, model_id, SUM(input), SUM(output), SUM(cached), SUM(cache_write), SUM(cost), SUM(requests),
		SUM(input+cache_write+cached+output) AS tokens, operator FROM (
			SELECT i, project_id, model_id, input, output, cached, cache_write, cost, 1 AS requests, `+isOperator+` AS operator
			FROM span CROSS JOIN usage ON ts >= a AND ts < b
			UNION ALL
			SELECT i, project_id, model_id, input, output, cached, cache_write, cost, requests, operator
			FROM span CROSS JOIN usage_daily ON day >= a AND day < b)
		GROUP BY i, project_id, model_id, operator ORDER BY i, tokens DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SpanUsage
	for rows.Next() {
		var u SpanUsage
		if err := rows.Scan(&u.Bucket, &u.ProjectID, &u.ModelID, &u.Input, &u.Output, &u.Cached, &u.CacheWrite, &u.Cost, &u.Requests, &u.Tokens, &u.Operator); err != nil {
			return nil, err
		}
		u.ProviderID, _, _ = strings.Cut(u.ModelID, "/")
		out = append(out, u)
	}
	return out, rows.Err()
}

// FirstUsage is when the oldest usage kept was recorded (unix ms; 0: there is none).
func (s *Store) FirstUsage() (int64, error) {
	var ts int64
	err := s.db.QueryRow(`SELECT COALESCE(MIN(t), 0) FROM (SELECT MIN(ts) AS t FROM usage UNION ALL SELECT MIN(day) FROM usage_daily)`).Scan(&ts)
	return ts, err
}

// FirstRequest is when the oldest request still kept one by one was made (unix ms; 0: none is).
func (s *Store) FirstRequest() (int64, error) {
	var ts int64
	err := s.db.QueryRow(`SELECT COALESCE(MIN(ts), 0) FROM usage`).Scan(&ts)
	return ts, err
}

// FoldUsage puts a day's totals, per project and model and per chat and model, in its requests' place. A day without
// requests is an error: whoever folds day by day would otherwise never get past it.
func (s *Store) FoldUsage(day Span) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO usage_daily(day, project_id, model_id, operator, input, output, cached, cache_write, cost, requests)
		SELECT ?, project_id, model_id, `+isOperator+` AS op, SUM(input), SUM(output), SUM(cached), SUM(cache_write), SUM(cost), COUNT(*)
		FROM usage WHERE ts >= ? AND ts < ? GROUP BY project_id, model_id, op
		ON CONFLICT DO UPDATE SET input=input+excluded.input, output=output+excluded.output, cached=cached+excluded.cached,
			cache_write=cache_write+excluded.cache_write, cost=cost+excluded.cost, requests=requests+excluded.requests`, day.From, day.From, day.To); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO usage_models(thread_id, model_id, input, output, cached, cache_write, cost, requests)
		SELECT thread_id, model_id, SUM(input), SUM(output), SUM(cached), SUM(cache_write), SUM(cost), COUNT(*)
		FROM usage WHERE ts >= ? AND ts < ? AND thread_id IN (SELECT id FROM threads) GROUP BY thread_id, model_id
		ON CONFLICT DO UPDATE SET input=input+excluded.input, output=output+excluded.output, cached=cached+excluded.cached,
			cache_write=cache_write+excluded.cache_write, cost=cost+excluded.cost, requests=requests+excluded.requests`, day.From, day.To); err != nil {
		return err
	}
	res, err := tx.Exec(`DELETE FROM usage WHERE ts >= ? AND ts < ?`, day.From, day.To)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return cmp.Or(err, fmt.Errorf("no usage to fold between %d and %d", day.From, day.To))
	}
	return tx.Commit()
}

// PurgeUsage deletes the daily totals of the days that started before a time (unix ms).
func (s *Store) PurgeUsage(before int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`DELETE FROM usage_daily WHERE day < ?`, before)
	return err
}

// ---------- events ----------

type Event struct {
	ID        int64           `json:"id"`
	ProjectID string          `json:"project_id"`
	ThreadID  string          `json:"thread_id"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
	TS        int64           `json:"ts"`
	Ephemeral bool            `json:"ephemeral,omitempty"`
	// Wire: the event as JSON, encoded once by the hub (core.Hub.SubscribeWire) for every
	// event stream that sends it; nil until then, and for events read from the store.
	Wire []byte `json:"-"`
}

func (s *Store) AppendEvent(e *Event) error {
	return s.AppendEvents([]*Event{e})
}

// AppendEvents stores events in one transaction, in order, and sets their ids (none is
// stored if one fails).
func (s *Store) AppendEvents(evs []*Event) error {
	if len(evs) == 0 {
		return nil
	}
	tokens := make([][]string, len(evs))
	for i, e := range evs {
		tokens[i] = blobTokens(string(e.Payload))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var tx execer = s.db
	if len(evs) > 1 || len(tokens[0]) > 0 { // (one without a blob id: one statement)
		t, err := s.db.Begin()
		if err != nil {
			return err
		}
		defer t.Rollback()
		tx = t
	}
	stored := false
	defer func() {
		if !stored { // (rolled back: no event has an id)
			for _, e := range evs {
				e.ID = 0
			}
		}
	}()
	for i, e := range evs {
		if e.TS == 0 {
			e.TS = now()
		}
		if len(e.Payload) == 0 {
			e.Payload = json.RawMessage("{}")
		}
		res, err := tx.Exec(`INSERT INTO events(project_id,thread_id,type,payload,ts) VALUES(?,?,?,?,?)`, e.ProjectID, e.ThreadID, e.Type, string(e.Payload), e.TS)
		if err != nil {
			return err
		}
		if e.ID, err = res.LastInsertId(); err != nil {
			return err
		}
		if err := addRefs(tx, refEvent, strconv.FormatInt(e.ID, 10), tokens[i]); err != nil {
			return err
		}
	}
	if t, ok := tx.(*sql.Tx); ok {
		if err := t.Commit(); err != nil {
			return err
		}
	}
	stored = true
	return nil
}

// ToolCallIDs returns the ids of a thread's newest n tool calls, oldest first (without their
// payloads: a replayed call is told by its id).
func (s *Store) ToolCallIDs(threadID string, n int) ([]string, error) {
	rows, err := s.db.Query(`SELECT COALESCE(id_,'') FROM (SELECT id, json_extract(payload,'$.id') AS id_ FROM events WHERE thread_id=? AND type='tool_call'
		AND json_valid(payload) ORDER BY id DESC LIMIT ?) ORDER BY id`, threadID, n)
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
		if id != "" {
			out = append(out, id)
		}
	}
	return out, rows.Err()
}

// RecentEvents returns the newest n events of the given types for a thread, oldest first.
func (s *Store) RecentEvents(threadID string, types []string, n int) ([]Event, error) {
	q := `SELECT id,project_id,thread_id,type,payload,ts FROM events WHERE thread_id=? AND type IN (` +
		strings.TrimSuffix(strings.Repeat("?,", len(types)), ",") + `) ORDER BY id DESC LIMIT ?`
	args := []any{threadID}
	for _, t := range types {
		args = append(args, t)
	}
	args = append(args, n)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var p string
		if err := rows.Scan(&e.ID, &e.ProjectID, &e.ThreadID, &e.Type, &p, &e.TS); err != nil {
			return nil, err
		}
		e.Payload = json.RawMessage(p)
		out = append(out, e)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 { // (oldest first)
		out[i], out[j] = out[j], out[i]
	}
	return out, rows.Err()
}

// LastActivity is when each open chat of a project last had a message, an answer, an approval that
// was decided or expired, or a turn that started or ended. (A chat's updated also moves when it's renamed or its container starts or stops.)
func (s *Store) LastActivity(projectID string) (map[string]int64, error) {
	latest := func(typ string) string { // (a seek per type: a long turn has thousands of other events)
		return `ifnull((SELECT ts FROM events WHERE thread_id=t.id AND type='` + typ + `' ORDER BY id DESC LIMIT 1),0)`
	}
	rows, err := s.db.Query(`SELECT id, max(created,`+latest("user_message")+`,`+latest("answer")+`,`+latest("approval_resolved")+`,`+latest("agent_message")+`,`+latest("run_started")+`,`+latest("run_finished")+`)
		FROM threads t WHERE project_id=? AND archived=0`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var id string
		var at int64
		if err := rows.Scan(&id, &at); err != nil {
			return nil, err
		}
		out[id] = at
	}
	return out, rows.Err()
}

// LatestEventWith is a chat's newest event of a type whose payload has these top-level string
// fields (nil: none). For what a bounded RecentEvents scan may miss: an agent's report from
// long ago.
func (s *Store) LatestEventWith(threadID, typ string, fields map[string]string) (*Event, error) {
	q := `SELECT id,project_id,thread_id,type,payload,ts FROM events WHERE thread_id=? AND type=?`
	args := []any{threadID, typ}
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		q += ` AND json_extract(payload, ?)=?`
		args = append(args, "$."+k, fields[k])
	}
	var e Event
	var p string
	err := s.db.QueryRow(q+` ORDER BY id DESC LIMIT 1`, args...).Scan(&e.ID, &e.ProjectID, &e.ThreadID, &e.Type, &p, &e.TS)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	e.Payload = json.RawMessage(p)
	return &e, nil
}

// EventBefore is a chat's newest event of a type older than the event before.
func (s *Store) EventBefore(threadID, typ string, before int64) (*Event, error) {
	return s.oneEvent(`thread_id=? AND type=? AND id<? ORDER BY id DESC`, threadID, typ, before)
}

// EventAfter is a chat's oldest event of a type newer than the event after.
func (s *Store) EventAfter(threadID, typ string, after int64) (*Event, error) {
	return s.oneEvent(`thread_id=? AND type=? AND id>? ORDER BY id`, threadID, typ, after)
}

func (s *Store) oneEvent(where string, args ...any) (*Event, error) {
	rows, err := s.db.Query(`SELECT id,project_id,thread_id,type,payload,ts FROM events WHERE `+where+` LIMIT 1`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	evs, err := scanEvents(rows)
	if err != nil {
		return nil, err
	}
	if len(evs) == 0 {
		return nil, ErrNotFound
	}
	return &evs[0], nil
}

// LastEventID is the newest event id of a project, or of everything when projectID is "".
func (s *Store) LastEventID(projectID string) (int64, error) {
	var id sql.NullInt64
	var err error
	if projectID == "" {
		err = s.db.QueryRow(`SELECT MAX(id) FROM events`).Scan(&id)
	} else {
		err = s.db.QueryRow(`SELECT MAX(id) FROM events WHERE project_id=?`, projectID).Scan(&id)
	}
	return id.Int64, err
}

// Events returns events after `since`, filtered by project or thread (one must be set).
func (s *Store) Events(projectID, threadID string, since int64, limit int) ([]Event, error) {
	return s.events(projectID, threadID, since, limit, false)
}

// StreamEvents is Events for a stream of one project: with the events that belong to no
// project (a project_deleted), as the live stream sends them.
func (s *Store) StreamEvents(projectID string, since int64, limit int) ([]Event, error) {
	return s.events(projectID, "", since, limit, true)
}

func (s *Store) events(projectID, threadID string, since int64, limit int, global bool) ([]Event, error) {
	if limit <= 0 || limit > 5000 {
		limit = 5000
	}
	q := `SELECT id,project_id,thread_id,type,payload,ts FROM events WHERE id>?`
	args := []any{since}
	if threadID != "" {
		q += ` AND thread_id=?`
		args = append(args, threadID)
	} else if projectID != "" && global { // (two index-ordered reads, merged: an OR would sort all that's left of the project)
		q = `SELECT * FROM (SELECT id,project_id,thread_id,type,payload,ts FROM events WHERE id>? AND project_id=? ORDER BY id LIMIT ?)
			UNION ALL SELECT * FROM (SELECT id,project_id,thread_id,type,payload,ts FROM events WHERE id>? AND project_id='' ORDER BY id LIMIT ?)`
		args = append(args, projectID, limit, since, limit)
	} else if projectID != "" {
		q += ` AND project_id=?`
		args = append(args, projectID)
	}
	q += ` ORDER BY id LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var p string
		if err := rows.Scan(&e.ID, &e.ProjectID, &e.ThreadID, &e.Type, &p, &e.TS); err != nil {
			return nil, err
		}
		e.Payload = json.RawMessage(p)
		out = append(out, e)
	}
	return out, rows.Err()
}

// EventsQuery picks a chat's events for ThreadEvents: those after Since, at most 5000; or,
// with Last, the newest Last (at most 5000) with an id below Before (0: no bound). Lean drops
// what the apps' tidy view never shows: tool calls' output and reasoning's text.
type EventsQuery struct {
	Since  int64
	Last   int
	Before int64
	Lean   bool
}

// eventsPage: how many events ThreadEvents reads at a time (a transcript is sent as it's read,
// not held whole, and no read stays open while a page is written to a slow client).
const eventsPage = 500

// leanPayload is the payload for EventsQuery.Lean, made by SQLite (keys stay in their order;
// a payload that isn't JSON is sent as it is).
const leanPayload = `CASE WHEN type='tool_call' AND json_valid(payload) THEN json_remove(payload, '$.output')
	WHEN type='reasoning' AND json_valid(payload) THEN json_remove(payload, '$.text') ELSE payload END`

// ThreadEvents calls page with a chat's events, oldest first, a page at a time.
func (s *Store) ThreadEvents(threadID string, q EventsQuery, page func([]Event) error) error {
	payload := "payload"
	if q.Lean {
		payload = leanPayload
	}
	from, to, left := q.Since, int64(math.MaxInt64), 5000
	if q.Last > 0 {
		before := q.Before
		if before <= 0 {
			before = math.MaxInt64
		}
		left = min(q.Last, 5000)
		// the window: its oldest and newest ids, now (later events aren't in it)
		var lo, hi sql.NullInt64
		if err := s.db.QueryRow(`SELECT MIN(id), MAX(id) FROM (SELECT id FROM events WHERE thread_id=? AND id<? ORDER BY id DESC LIMIT ?)`,
			threadID, before, left).Scan(&lo, &hi); err != nil {
			return err
		}
		if !lo.Valid {
			return page(nil)
		}
		from, to = lo.Int64-1, hi.Int64
	}
	for first := true; ; first = false {
		rows, err := s.db.Query(`SELECT id,project_id,thread_id,type,`+payload+`,ts FROM events WHERE thread_id=? AND id>? AND id<=? ORDER BY id LIMIT ?`,
			threadID, from, to, min(left, eventsPage))
		if err != nil {
			return err
		}
		var out []Event
		for rows.Next() {
			var e Event
			var p string
			if err := rows.Scan(&e.ID, &e.ProjectID, &e.ThreadID, &e.Type, &p, &e.TS); err != nil {
				rows.Close()
				return err
			}
			e.Payload = json.RawMessage(p)
			out = append(out, e)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(out) > 0 || first {
			if err := page(out); err != nil {
				return err
			}
		}
		left -= len(out)
		if len(out) < eventsPage || left <= 0 {
			return nil
		}
		from = out[len(out)-1].ID
	}
}

// ---------- mailbox ----------

type Mail struct {
	ID         int64  `json:"id"`
	ThreadID   string `json:"thread_id"`
	FromThread string `json:"from_thread"`
	Kind       string `json:"kind"` // user | agent | report | answer | system
	Body       string `json:"body"`
	Created    int64  `json:"created"`
	Grant      Grant  `json:"-"` // permission the user's message carries (user mail only)
	// PassedOn: Grant is the user's, passed on by the coordinator to a helper it starts or
	// messages during the turn the user's message gave it (the engine checks that)
	PassedOn bool `json:"-"`
	// Files the user sent with the message (user mail only).
	Attachments []Attachment `json:"attachments,omitempty"`
	// RunLine: on a report, Switchboard's line on what its agent ran after its last file
	// change, kept apart from the agent's words (Body)
	RunLine string `json:"run_line,omitempty"`
	// EventID: the user_message event the user's message made (0: none), so the apps can tell
	// which bubble the agent took (QueuedEvents, and the interjected event)
	EventID int64 `json:"-"`
	// Mentions: the models the user @mentioned in a message to the coordinator (their ids; the
	// user's own mail only). Taken, they are the chat's open mentions (mentions.go).
	Mentions []string `json:"-"`
	// Bytes: the stored body's length, when the body itself wasn't read (mail left waiting by
	// a handover or a turn's take: InterjectMailInline, TakeMailBudget).
	Bytes int `json:"-"`
	// Behind: left waiting only to keep its sender's order, behind an earlier message of the
	// same sender that was too long for the handover (InterjectMailInline).
	Behind bool `json:"-"`
	// Lines: the body's line count; Cost: mailCost (body + run line + files + frame slack).
	// Kept with the row so a handover can budget without reading every body (pendingMeta).
	Lines int `json:"-"`
	Cost  int `json:"-"`
	// Delivered: the row's state as MailByID read it (MailState's values).
	Delivered int64 `json:"-"`
}

// Attachment is a file the user sent with a message: a blob, under the name they gave it.
type Attachment struct {
	SHA  string `json:"sha"`
	Name string `json:"name"`
	Mime string `json:"mime"`
	Size int64  `json:"size"`
	W    int    `json:"w,omitempty"` // an image's size in pixels, for the apps to make room before it loads
	H    int    `json:"h,omitempty"`
	// a document's preview as it was when the message was sent (the server's; ignored in a
	// client's refs): the apps draw its pages from it (previews.go)
	Preview *Preview `json:"preview,omitempty"`
	// Note: why Operator can't open it, on an upload's answer (operatorfiles.go)
	Note string `json:"note,omitempty"`
}

func attachmentsJSON(a []Attachment) string {
	if len(a) == 0 {
		return ""
	}
	b, _ := json.Marshal(a)
	return string(b)
}

func parseAttachments(s string) []Attachment {
	var a []Attachment
	if s != "" {
		_ = json.Unmarshal([]byte(s), &a)
	}
	return a
}

func (s *Store) PutMail(m *Mail) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m.Created = now()
	if m.Kind != "user" {
		// an agent's mail carries only files granted to its recipient (GrantUpload): the
		// user's, passed on
		var keep []Attachment
		for _, a := range m.Attachments {
			var one int
			if s.db.QueryRow(`SELECT 1 FROM uploads WHERE thread_id=? AND sha=? AND sent=1`, m.ThreadID, a.SHA).Scan(&one) == nil {
				keep = append(keep, a)
			}
		}
		m.Attachments = keep
		if !m.PassedOn && m.Kind != OperatorMail {
			m.Grant = Grant{Ask: m.Grant.Ask} // only the user's own words grant anything
		}
		m.Grant.User = false // (not stored: a turn is the user's by who wrote its messages)
	}
	// An answer permission belongs to the user's answer alone: never to an agent's message,
	// and never to what a coordinator passes on (it is one agent's question, answered).
	if !fromUser(m.FromThread, m.Kind) || m.PassedOn {
		m.Grant.Ask = nil
		m.Mentions = nil // (the user's @ names a model in their own words only)
	}
	atts := attachmentsJSON(m.Attachments)
	tokens := blobTokens(m.Body, atts)
	var tx execer = s.db
	if len(tokens) > 0 { // (the message and the files it keeps, together)
		t, err := s.db.Begin()
		if err != nil {
			return err
		}
		defer t.Rollback()
		tx = t
	}
	res, err := tx.Exec(`INSERT INTO mailbox(thread_id,from_thread,kind,body,created,grant_push,grant_pr,attachments,grant_ask,run_line,event_id,mentions,lines) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		m.ThreadID, m.FromThread, m.Kind, m.Body, m.Created, b2i(m.Grant.Push), b2i(m.Grant.PR), atts, askJSON(m.Grant.Ask), m.RunLine, m.EventID, mentionsJSON(m.Mentions), MailLines(m.Body))
	if err != nil {
		return err
	}
	id, _ := res.LastInsertId()
	if t, ok := tx.(*sql.Tx); ok {
		if err := addRefs(t, refMail, strconv.FormatInt(id, 10), tokens); err != nil {
			return err
		}
		if err := t.Commit(); err != nil {
			return err
		}
	}
	m.ID = id
	return nil
}

// Mailbox states: 0 pending, -2 in flight (handed to the runner, not yet confirmed),
// -1 dropped, >0 delivered (timestamp).
const mailInFlight = -2

// MailInFlight is MailState's in-flight state.
const MailInFlight = mailInFlight

// MailState is a message's state: 0 pending, MailInFlight, -1 dropped, >0 delivered (when).
func (s *Store) MailState(id int64) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var d int64
	err := s.db.QueryRow(`SELECT delivered FROM mailbox WHERE id=?`, id).Scan(&d)
	if errors.Is(err, sql.ErrNoRows) {
		return -1, nil // (gone with its chat)
	}
	return d, err
}

// takeOrderBy: of more waiting messages than one take holds (a count, or a byte budget:
// TakeMailBudget, InterjectMailInline), those that start a turn go first (a backlog of notes
// and relays never crowds out the message the turn is for); a take is then put back in the
// order the messages came (sortMail).
const takeOrderBy = ` ORDER BY kind IN ('` + NoteMail + `', '` + RelayMail + `', '` + HeldMail + `'), id`

func sortMail(ms []Mail) { slices.SortFunc(ms, func(a, b Mail) int { return cmp.Compare(a.ID, b.ID) }) }

// TakeMail returns up to n pending messages (n <= 0: all of them). With inFlight, they stay
// recoverable until ConfirmMail (the runner started a turn with them) or RequeueMail.
func (s *Store) TakeMail(threadID string, n int, inFlight bool) ([]Mail, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := `SELECT id,thread_id,from_thread,kind,body,created,attachments,run_line,event_id,grant_push,grant_pr FROM mailbox WHERE thread_id=? AND delivered=0` + takeOrderBy
	args := []any{threadID}
	if n > 0 {
		q += ` LIMIT ?`
		args = append(args, n)
	}
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	var out []Mail
	for rows.Next() {
		var m Mail
		var atts string
		var push, pr int
		if err := rows.Scan(&m.ID, &m.ThreadID, &m.FromThread, &m.Kind, &m.Body, &m.Created, &atts, &m.RunLine, &m.EventID, &push, &pr); err != nil {
			rows.Close()
			return nil, err
		}
		m.Grant = shownGrant(m.Kind, push, pr)
		m.Attachments = parseAttachments(atts)
		out = append(out, m)
	}
	rows.Close()
	sortMail(out)
	state := now()
	if inFlight {
		state = mailInFlight
	}
	err = s.inTx(func(tx *sql.Tx) error {
		for _, m := range out {
			if _, err := tx.Exec(`UPDATE mailbox SET delivered=? WHERE id=?`, state, m.ID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// TakeMailBudget is TakeMail for a turn's prompt: up to n messages whose bodies (with run
// line, files and a frame's slack: mailCost) total at most maxBytes, the first always (a
// message is never too long to start a turn with). It stops at the first that doesn't fit,
// so what's taken keeps takeOrderBy's order; the rest stay waiting and come back in left
// without their bodies (Bytes set), for the prompt's notice.
func (s *Store) TakeMailBudget(threadID string, n, maxBytes int, inFlight bool) (taken, left []Mail, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	all, err := s.pendingMeta(threadID)
	if err != nil || len(all) == 0 {
		return nil, nil, err
	}
	total := 0
	for i, x := range all {
		if i > 0 && (len(taken) >= n || total+x.cost > maxBytes) {
			for _, y := range all[i:] {
				left = append(left, y.m)
			}
			break
		}
		if x.m.Body, err = s.mailBody(x.m.ID); err != nil {
			return nil, nil, err
		}
		total += x.cost
		taken = append(taken, x.m)
	}
	sortMail(taken)
	sortMail(left)
	state := now()
	if inFlight {
		state = mailInFlight
	}
	err = s.inTx(func(tx *sql.Tx) error {
		for _, m := range taken {
			if _, err := tx.Exec(`UPDATE mailbox SET delivered=? WHERE id=?`, state, m.ID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return taken, left, nil
}

// shownGrant is the permission a message read back carries: Operator's says it to its agent, any
// other's is only counted (ConfirmMail).
func shownGrant(kind string, push, pr int) Grant {
	if kind != OperatorMail {
		return Grant{}
	}
	return Grant{Push: push == 1, PR: pr == 1}
}

// pendingMail is a waiting message's row without its body (pendingMeta).
type pendingMail struct {
	m     Mail
	p, r  int
	ask   string
	ms    string
	cost  int // body + run line + attachments JSON + frame slack
	bytes int // the body's
}

// pendingMeta reads a chat's waiting mail in takeOrderBy's order without the bodies: their
// lengths come from octet_length, which SQLite answers from the record's header without
// reading the text (SQLite 3.43+; the bundled one is newer). The caller holds s.mu.
func (s *Store) pendingMeta(threadID string) ([]pendingMail, error) {
	rows, err := s.db.Query(`SELECT id,thread_id,from_thread,kind,created,grant_push,grant_pr,attachments,grant_ask,run_line,event_id,mentions,octet_length(body),lines FROM mailbox WHERE thread_id=? AND delivered=0`+takeOrderBy, threadID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []pendingMail
	for rows.Next() {
		var x pendingMail
		var atts, ms string
		if err := rows.Scan(&x.m.ID, &x.m.ThreadID, &x.m.FromThread, &x.m.Kind, &x.m.Created, &x.p, &x.r, &atts, &x.ask, &x.m.RunLine, &x.m.EventID, &ms, &x.bytes, &x.m.Lines); err != nil {
			return nil, err
		}
		x.m.Grant = shownGrant(x.m.Kind, x.p, x.r)
		x.m.Attachments = parseAttachments(atts)
		x.m.Mentions = parseMentions(ms)
		x.ms = ms
		x.m.Bytes = x.bytes
		x.cost = mailCost(x.bytes, len(x.m.RunLine), len(atts))
		x.m.Cost = x.cost
		all = append(all, x)
	}
	return all, rows.Err()
}

// mailCost is what a message takes of a handover's or a prompt's budget: its body, run line
// and files, and slack for the frame it's put in.
func mailCost(body, runLine, atts int) int { return body + runLine + atts + 256 }

// mailBody reads one body (the caller holds s.mu, or needs no lock: a read).
func (s *Store) mailBody(id int64) (string, error) {
	var body string
	err := s.db.QueryRow(`SELECT body FROM mailbox WHERE id=?`, id).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return body, err
}

// inTx runs f in one transaction, committed if f succeeds (the caller holds s.mu): a
// writer of several statements commits once, and all or nothing.
func (s *Store) inTx(f func(*sql.Tx) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// ConfirmMail marks in-flight messages as delivered: a turn started with them. The turn's
// permission becomes exactly what those messages granted (nothing carries over).
func (s *Store) ConfirmMail(threadID string, ids []int64) (Grant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var g Grant
	err := s.inTx(func(tx *sql.Tx) error {
		g = Grant{}
		if _, err := tx.Exec(`DELETE FROM grant_mail WHERE thread_id=?`, threadID); err != nil {
			return err
		}
		var mentioned []string // (the user's own messages only: PutMail)
		userWrote := false
		level := 0 // userTurnOf, the largest
		asked := 0 // answers about a request among these messages: two different ones cancel out
		for _, id := range ids {
			var p, r int
			var created int64
			var from, kind, ask, ms string
			err := tx.QueryRow(`SELECT grant_push, grant_pr, from_thread, kind, created, grant_ask, mentions FROM mailbox WHERE id=? AND thread_id=? AND delivered=?`, id, threadID, mailInFlight).Scan(&p, &r, &from, &kind, &created, &ask, &ms)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			} else if err != nil {
				return err
			}
			if stale(created) {
				p, r, ask = 0, 0, ""
			}
			if a := parseAsked(ask); a != nil {
				if asked == 0 || sameAsked(g.Ask, a) {
					g.Ask, asked = a, asked+1
				} else {
					g.Ask = nil // two different requests: the user's Yes is no longer unambiguous
				}
			}
			g.Push, g.PR = g.Push || p == 1, g.PR || r == 1
			mentioned = addMentions(mentioned, parseMentions(ms)) // (not a permission: an old message's still names its model)
			userWrote = userWrote || kind == "user"
			lvl := userTurnOf(from, kind)
			level = max(level, lvl)
			if _, err := tx.Exec(`UPDATE mailbox SET delivered=? WHERE id=?`, now(), id); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT OR REPLACE INTO grant_mail(thread_id,mail_id,push,pr,ask,mentions,user_turn) VALUES(?,?,?,?,?,?,?)`,
				threadID, id, p, r, ask, ms, lvl); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(`DELETE FROM grants WHERE thread_id=?`, threadID); err != nil {
			return err
		}
		g.User, g.Wrote = level > 0, level > 1
		if g.Push || g.PR || g.User || g.Ask != nil {
			if _, err := tx.Exec(`INSERT INTO grants(thread_id,push,pr,user_turn,active,created,ask) VALUES(?,?,?,?,1,?,?)`, threadID, b2i(g.Push), b2i(g.PR), level, now(), askJSON(g.Ask)); err != nil {
				return err
			}
		}
		if userWrote { // (a new message from the user: its mentions, or none, replace those left open)
			if err := putMentions(tx, threadID, mentioned, true); err != nil {
				return err
			}
		}
		return s.snapshotBaseMentions(tx, threadID)
	})
	return g, err
}

// snapshotBaseMentions records the open mentions as a turn starts, so UndeliverMail lowers
// them only by what an undone message added (mentions the user left open from an earlier
// turn stay).
func (s *Store) snapshotBaseMentions(tx *sql.Tx, threadID string) error {
	var ids, used string
	var created int64
	err := tx.QueryRow(`SELECT ids, used, created FROM open_mentions WHERE thread_id=?`, threadID).Scan(&ids, &used, &created)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if errors.Is(err, sql.ErrNoRows) {
		ids, used, created = "", "", 0
	}
	_, err = tx.Exec(`INSERT INTO grant_base(thread_id,mentions,used,created) VALUES(?,?,?,?)
		ON CONFLICT(thread_id) DO UPDATE SET mentions=excluded.mentions, used=excluded.used, created=excluded.created`,
		threadID, ids, used, created)
	return err
}

// ensureBaseMentions snapshots the open mentions before the first mid-turn handover when no
// turn snapshot exists (a chat whose handover came without ConfirmMail).
func (s *Store) ensureBaseMentions(tx *sql.Tx, threadID string) error {
	var one int
	err := tx.QueryRow(`SELECT 1 FROM grant_base WHERE thread_id=?`, threadID).Scan(&one)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return s.snapshotBaseMentions(tx, threadID)
}

// UndeliverMail puts messages InterjectMail handed over back to waiting: the answer that
// carried them never reached the agent (its caller gave up, or the answer had no room). What
// they gave the turn's permission, mentions and user-turn is taken back too: the turn's grant
// is recomputed from the messages still delivered in it (grant_mail), so a message only
// waiting gives nothing (docs: the permission applies once, when delivered).
func (s *Store) UndeliverMail(threadID string, ids []int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inTx(func(tx *sql.Tx) error {
		removed := 0
		for _, id := range ids {
			if _, err := tx.Exec(`UPDATE mailbox SET delivered=0 WHERE thread_id=? AND id=? AND (delivered>0 OR delivered=?)`, threadID, id, mailInFlight); err != nil {
				return err
			}
			res, err := tx.Exec(`DELETE FROM grant_mail WHERE thread_id=? AND mail_id=?`, threadID, id)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				removed++
			}
		}
		if removed == 0 { // (an in-flight message never gave a grant)
			return nil
		}
		return s.recomputeGrant(tx, threadID)
	})
}

// recomputeGrant lowers a turn's permission, mentions and user-turn after UndeliverMail took
// a message back to waiting: it only ever lowers, in place, leaving the grant's created clock
// alone (never reviving an expired grant or extending one), and removes only mentions the
// undone message added (the turn's base mentions stay).
func (s *Store) recomputeGrant(tx *sql.Tx, threadID string) error {
	rows, err := tx.Query(`SELECT push,pr,ask,mentions,user_turn FROM grant_mail WHERE thread_id=? ORDER BY mail_id`, threadID)
	if err != nil {
		return err
	}
	var mentioned []string
	var push, pr bool
	level := 0
	var asked *AskedPR
	askConflict := false
	for rows.Next() {
		var p, r, lvl int
		var ask, ms string
		if err := rows.Scan(&p, &r, &ask, &ms, &lvl); err != nil {
			rows.Close()
			return err
		}
		if a := parseAsked(ask); a != nil {
			if asked != nil && !sameAsked(asked, a) {
				askConflict = true
			}
			asked = a
		}
		mentioned = addMentions(mentioned, parseMentions(ms))
		push, pr, level = push || p == 1, pr || r == 1, max(level, lvl)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	// Mentions: base snapshot at turn start plus those of the mail still delivered, keeping
	// their original expiry and which of them were used.
	var baseMentions, baseUsed string
	var baseCreated int64
	_ = tx.QueryRow(`SELECT mentions, used, created FROM grant_base WHERE thread_id=?`, threadID).Scan(&baseMentions, &baseUsed, &baseCreated)
	final := parseMentions(baseMentions)
	for _, id := range mentioned {
		final = addMentions(final, []string{id})
	}
	var curUsed string
	var curCreated int64
	hasOpen := true
	if err := tx.QueryRow(`SELECT used, created FROM open_mentions WHERE thread_id=?`, threadID).Scan(&curUsed, &curCreated); errors.Is(err, sql.ErrNoRows) {
		hasOpen, curUsed, curCreated = false, baseUsed, baseCreated
	} else if err != nil {
		return err
	}
	if len(final) == 0 {
		if _, err := tx.Exec(`DELETE FROM open_mentions WHERE thread_id=?`, threadID); err != nil {
			return err
		}
	} else {
		var used []string
		for _, u := range parseMentions(curUsed) {
			if slices.Contains(final, u) {
				used = append(used, u)
			}
		}
		created := curCreated
		if baseCreated > 0 && (created == 0 || baseCreated < created) {
			created = baseCreated
		}
		if !hasOpen && created == 0 {
			created = now()
		}
		if _, err := tx.Exec(`INSERT INTO open_mentions(thread_id,ids,used,created) VALUES(?,?,?,?)
			ON CONFLICT(thread_id) DO UPDATE SET ids=excluded.ids, used=excluded.used, created=excluded.created`,
			threadID, mentionsJSON(final), mentionsJSON(used), created); err != nil {
			return err
		}
	}
	// Grants: lower the current row in place; never insert or re-stamp an expired/absent row.
	var curPush, curPR, curUser int
	var curAsk string
	var grantCreated int64
	err = tx.QueryRow(`SELECT push,pr,user_turn,ask,created FROM grants WHERE thread_id=? AND active=1`, threadID).Scan(&curPush, &curPR, &curUser, &curAsk, &grantCreated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if grantCreated <= now()-grantTTL.Milliseconds() { // expired: lowering it can't revive it
		return nil
	}
	newAsk := ""
	if curAsk != "" && !askConflict && asked != nil {
		if cur := parseAsked(curAsk); cur != nil && sameAsked(cur, asked) {
			newAsk = curAsk
		}
	}
	if _, err := tx.Exec(`UPDATE grants SET push=MIN(push,?), pr=MIN(pr,?), user_turn=MIN(user_turn,?), ask=? WHERE thread_id=?`,
		b2i(push), b2i(pr), level, newAsk, threadID); err != nil {
		return err
	}
	return nil
}

// InterjectMail takes up to n messages waiting for a chat in the middle of its turn: they're
// delivered now (handed over with a tool's result). Permission one of them gives is added to
// the turn's, not put in its place. (The engine hands mail over with InterjectMailInline; this
// is its form without budgets, which tests use.)
func (s *Store) InterjectMail(threadID string, n int) ([]Mail, error) {
	inline, _, err := s.InterjectMailInline(threadID, n, 0, 0, 0)
	return inline, err
}

// InterjectMailInline is InterjectMail with budgets for what a tool result can carry: mail
// over maxInline bytes, and mail past n, maxTotal (mailCost) or maxLines body lines, is not
// handed over: it stays waiting (delivered=0) and comes back in deferred without its body
// (Bytes set). Once a sender's message is left waiting for its length or the budget, that
// sender's later ones wait too (Behind), so nobody's words arrive out of order (the user's
// "ignore that" ahead of what it is about). Only inline mail is delivered, and only its
// permission, mentions and user-turn join the turn, once: deferred mail gives theirs when
// it is delivered (a later handover, or the turn it starts: ConfirmMail). maxInline 0: no
// budgets (InterjectMail).
func (s *Store) InterjectMailInline(threadID string, n, maxInline, maxTotal, maxLines int) (inline, deferred []Mail, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	all, err := s.pendingMeta(threadID)
	if err != nil || len(all) == 0 { // (nothing waiting, the usual case after a tool call: no transaction)
		return nil, nil, err
	}
	// Bodies are read only for the mail taken inline; what waits is pointed at by id.
	take := make([]bool, len(all))
	over := make([]bool, len(all)) // cannot fit even alone (blocks its sender's later messages); shared-budget-only waits don't
	totalBytes, totalLines, count := 0, 0, 0
	for i := range all {
		x := &all[i]
		if count >= n {
			continue
		}
		if maxInline > 0 {
			if x.bytes > maxInline || x.cost > maxTotal || (maxLines > 0 && x.m.Lines > maxLines) {
				over[i] = true
				continue
			}
			if totalBytes+x.cost > maxTotal || (maxLines > 0 && totalLines+x.m.Lines > maxLines) {
				continue // only the shared budget of this handover is full: another result delivers it
			}
		}
		body, err := s.mailBody(x.m.ID)
		if err != nil {
			return nil, nil, err
		}
		x.m.Body = body
		take[i] = true
		totalBytes += x.cost
		totalLines += x.m.Lines
		count++
	}
	// In the order the messages came: a sender with one left waiting keeps the later ones too.
	order := make([]int, len(all))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int { return cmp.Compare(all[a].m.ID, all[b].m.ID) })
	waiting := map[string]bool{}
	for _, i := range order {
		x := &all[i]
		who := x.m.FromThread
		if fromUser(x.m.FromThread, x.m.Kind) {
			who = "user"
		}
		if take[i] && waiting[who] {
			take[i], x.m.Body, x.m.Behind = false, "", true
		}
		if !take[i] && (over[i] || x.m.Behind) {
			waiting[who] = true
		}
	}
	var picked []pendingMail
	for i, x := range all {
		if take[i] {
			picked = append(picked, x)
			inline = append(inline, x.m)
		} else {
			deferred = append(deferred, x.m)
		}
	}
	sortMail(inline)
	sortMail(deferred)
	if len(inline) == 0 {
		return nil, deferred, nil
	}
	var mentioned []string
	var push, pr bool
	user := 0 // userTurnOf, the largest
	var asked *AskedPR
	askConflict := false
	for _, x := range picked {
		p, r, ask := x.p, x.r, x.ask
		if stale(x.m.Created) {
			p, r, ask = 0, 0, ""
		}
		if a := parseAsked(ask); a != nil {
			if asked != nil && !sameAsked(asked, a) { // two different requests: neither is granted
				askConflict = true
			}
			asked = a
		}
		mentioned = addMentions(mentioned, x.m.Mentions)
		push, pr, user = push || p == 1, pr || r == 1, max(user, userTurnOf(x.m.FromThread, x.m.Kind))
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	t := now()
	contribution := make(map[int64]pendingMail, len(picked))
	for _, x := range picked {
		contribution[x.m.ID] = x
	}
	for _, m := range inline {
		if _, err := tx.Exec(`UPDATE mailbox SET delivered=? WHERE id=?`, t, m.ID); err != nil {
			return nil, nil, err
		}
		x := contribution[m.ID]
		p, r, ask := x.p, x.r, x.ask
		if stale(x.m.Created) {
			p, r, ask = 0, 0, ""
		}
		if _, err := tx.Exec(`INSERT OR REPLACE INTO grant_mail(thread_id,mail_id,push,pr,ask,mentions,user_turn) VALUES(?,?,?,?,?,?,?)`,
			threadID, m.ID, p, r, ask, x.ms, userTurnOf(x.m.FromThread, x.m.Kind)); err != nil {
			return nil, nil, err
		}
	}
	// The permission a message gives joins the turn's, if that's still in force: an expired
	// one stays expired. The models it mentions join those open (mentions.go).
	newAsk := askJSON(asked)
	if err := s.ensureBaseMentions(tx, threadID); err != nil {
		return nil, nil, err
	}
	if len(mentioned) > 0 {
		if err := putMentions(tx, threadID, mentioned, false); err != nil {
			return nil, nil, err
		}
	}
	if push || pr || user > 0 || newAsk != "" {
		if _, err := tx.Exec(`INSERT INTO grants(thread_id,push,pr,user_turn,active,created,ask) VALUES(?,?,?,?,1,?,?)
			ON CONFLICT(thread_id) DO UPDATE SET
				push = CASE WHEN active=1 AND created>? THEN MAX(push,excluded.push) ELSE excluded.push END,
				pr = CASE WHEN active=1 AND created>? THEN MAX(pr,excluded.pr) ELSE excluded.pr END,
				user_turn = CASE WHEN active=1 AND created>? THEN MAX(user_turn,excluded.user_turn) ELSE excluded.user_turn END,
				ask = CASE WHEN active=1 AND created>?
					THEN CASE WHEN excluded.ask='' THEN ask WHEN ask='' OR ask=excluded.ask THEN excluded.ask ELSE '' END
					ELSE excluded.ask END,
				active=1, created=excluded.created`,
			threadID, b2i(push), b2i(pr), user, t, newAsk,
			t-grantTTL.Milliseconds(), t-grantTTL.Milliseconds(), t-grantTTL.Milliseconds(), t-grantTTL.Milliseconds()); err != nil {
			return nil, nil, err
		}
	}
	if askConflict { // the user said Yes about two different requests: neither is granted
		if _, err := tx.Exec(`UPDATE grants SET ask='' WHERE thread_id=?`, threadID); err != nil {
			return nil, nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return inline, deferred, nil
}

// MailLines counts a body's lines ("" has none).
func MailLines(s string) int {
	if s == "" {
		return 0
	}
	n := 1
	for i := 0; i < len(s)-1; i++ {
		if s[i] == '\n' {
			n++
		}
	}
	return n
}

// MailByID reads one stored message with its whole body, whatever became of its sender
// (a reported consult is archived and its disk freed; its report stays in its parent's mailbox).
func (s *Store) MailByID(id int64) (Mail, error) {
	var m Mail
	var atts string
	var push, pr int
	err := s.db.QueryRow(`SELECT id,thread_id,from_thread,kind,body,created,attachments,run_line,event_id,delivered,grant_push,grant_pr FROM mailbox WHERE id=?`, id).
		Scan(&m.ID, &m.ThreadID, &m.FromThread, &m.Kind, &m.Body, &m.Created, &atts, &m.RunLine, &m.EventID, &m.Delivered, &push, &pr)
	if errors.Is(err, sql.ErrNoRows) {
		return Mail{}, ErrNotFound
	}
	m.Grant = shownGrant(m.Kind, push, pr)
	m.Attachments = parseAttachments(atts)
	return m, err
}

// MailList is what a chat's mailbox holds, newest first, sent and received, without bodies.
type MailList struct {
	ID          int64        `json:"id"`
	ThreadID    string       `json:"thread_id"`
	FromThread  string       `json:"from_thread"`
	Kind        string       `json:"kind"`
	Created     int64        `json:"created"`
	Bytes       int          `json:"bytes"`
	Delivered   int64        `json:"delivered"` // 0 waiting, -2 in flight, -1 dropped, >0 delivered at (ms)
	Attachments []Attachment `json:"attachments,omitempty"`
}

// ThreadMail lists the mail of a chat, received or sent, newest first. It reads no bodies
// (octet_length: their lengths from the records' headers), each side through its own
// (thread_id, id) / (from_thread, id) index, merged and paged by SQLite.
func (s *Store) ThreadMail(threadID string, limit, offset int) ([]MailList, error) {
	const cols = `SELECT id,thread_id,from_thread,kind,created,octet_length(body),delivered,attachments FROM mailbox `
	rows, err := s.db.Query(cols+`WHERE thread_id=? UNION ALL `+cols+`WHERE from_thread=? AND thread_id!=? ORDER BY id DESC LIMIT ? OFFSET ?`,
		threadID, threadID, threadID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []MailList{}
	for rows.Next() {
		var m MailList
		var atts string
		if err := rows.Scan(&m.ID, &m.ThreadID, &m.FromThread, &m.Kind, &m.Created, &m.Bytes, &m.Delivered, &atts); err != nil {
			return nil, err
		}
		m.Attachments = parseAttachments(atts)
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) RequeueMail(threadID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE mailbox SET delivered=0 WHERE thread_id=? AND delivered=?`, threadID, mailInFlight)
	return err
}

// QueuedEvents: the user_message events of each chat's messages from the user (Operator's among them) still waiting
// for its agent (not handed over or in flight), oldest first; threadID "" for every chat.
func (s *Store) QueuedEvents(threadID string) (map[string][]int64, error) {
	q := `SELECT thread_id, event_id FROM mailbox WHERE delivered=0 AND (kind='user' AND from_thread='user' OR kind='` + OperatorMail + `') AND event_id>0`
	args := []any{}
	if threadID != "" {
		q += ` AND thread_id=?`
		args = append(args, threadID)
	}
	rows, err := s.db.Query(q+` ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]int64{}
	for rows.Next() {
		var id string
		var ev int64
		if err := rows.Scan(&id, &ev); err != nil {
			return nil, err
		}
		out[id] = append(out[id], ev)
	}
	return out, rows.Err()
}

// PendingMailCounts is PendingMail for every chat that has any, in one query. It reads only
// the index of open mail (mailbox_open: SQLite uses a partial index only for a query whose
// WHERE has the index's own term, so the states are written out, not bound).
func (s *Store) PendingMailCounts() (map[string]int, error) {
	rows, err := s.db.Query(`SELECT thread_id, COUNT(*) FROM mailbox WHERE `+openMail+` AND `+pendingWhere+` GROUP BY thread_id`, mailInFlight, NoteMail, RelayMail, HeldMail)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

// SetTitleIf renames a chat only if its title is still old (a generated title never
// replaces one set meanwhile).
func (s *Store) SetTitleIf(id, old, title string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`UPDATE threads SET title=?, updated=? WHERE id=? AND title=?`, title, now(), id, old)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// NoteMail is mail that doesn't start a turn by itself (news nothing needs doing about): it
// goes with the next turn's messages, or a tool result in the middle of one. RelayMail (the
// user's words in a helper's chat, passed to the chat that runs its work) waits the same way:
// the helper acts on them, and messages that chat itself when it needs something from it.
// HeldMail is an agent's message to its coordinator sent in the middle of its turn (progress,
// news): it waits the same way, and becomes an "agent" message that starts a turn once the
// agent asks for an answer, its turn ends, or it has waited too long (ReleaseHeldMail).
// OperatorMail is a message Operator wrote and the user approved on its card: it starts a turn
// as the user's own does and carries the push or pull request permission the card showed, but
// the turn isn't the user's (no rule, automation or pull request state changes with it).
const (
	NoteMail  = "note"
	RelayMail = "relay"
	HeldMail  = "held"

	OperatorMail = "operator"
)

// StartingMail counts a chat's waiting mail that starts a turn (all but notes, relays and held).
func (s *Store) StartingMail(threadID string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM mailbox WHERE thread_id=? AND delivered=0 AND kind NOT IN (?, ?, ?)`, threadID, NoteMail, RelayMail, HeldMail).Scan(&n)
	return n, err
}

// ReleaseHeldMail turns waiting held messages into "agent" messages, which start a turn:
// those from the chat from (any chat when ""); with before (ms), all those of a sender whose
// oldest was sent at or before it (they go together). It returns the chats they wait in.
func (s *Store) ReleaseHeldMail(from string, before int64) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	where, args := `kind=? AND delivered=0`, []any{HeldMail}
	if from != "" {
		where, args = where+` AND from_thread=?`, append(args, from)
	}
	if before > 0 {
		where, args = where+` AND from_thread IN (SELECT from_thread FROM mailbox WHERE kind=? AND delivered=0 AND created<=?)`, append(args, HeldMail, before)
	}
	rows, err := s.db.Query(`SELECT DISTINCT thread_id FROM mailbox WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	_, err = s.db.Exec(`UPDATE mailbox SET kind='agent' WHERE `+where, args...)
	return ids, err
}

// WaitingMailFrom counts a chat's mail of a kind from a sender not taken yet.
func (s *Store) WaitingMailFrom(threadID, from, kind string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM mailbox WHERE thread_id=? AND from_thread=? AND kind=? AND delivered=0`, threadID, from, kind).Scan(&n)
	return n, err
}

// KeepNewestWaiting drops a chat's waiting mail of a kind past the newest keep: news that only
// waits for a turn (relays) mustn't pile up without end while that turn doesn't come.
func (s *Store) KeepNewestWaiting(threadID, kind string, keep int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE mailbox SET delivered=-1 WHERE thread_id=? AND kind=? AND delivered=0 AND id NOT IN
		(SELECT id FROM mailbox WHERE thread_id=? AND kind=? AND delivered=0 ORDER BY id DESC LIMIT ?)`, threadID, kind, threadID, kind, keep)
	return err
}

// WaitEndingMail counts a chat's waiting mail that ends a wait for messages: all but relays
// (a note can matter to a waiting chat: "don't wait for that answer").
func (s *Store) WaitEndingMail(threadID string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM mailbox WHERE thread_id=? AND delivered=0 AND kind!=?`, threadID, RelayMail).Scan(&n)
	return n, err
}

// pendingWhere: mail in flight, or waiting to start a turn (notes, relays and held mail waiting for one
// are no work under way: they keep no container up and start none).
const pendingWhere = `(delivered=? OR (delivered=0 AND kind NOT IN (?, ?, ?)))`

// openMail is mailbox_open's term: mail waiting (0) or in flight (mailInFlight, written out;
// TestPendingMailCountsReadsOpenMail checks it).
const openMail = `delivered IN (0, -2)`

// PendingMail counts messages not yet confirmed: in flight, or waiting to start a turn.
func (s *Store) PendingMail(threadID string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM mailbox WHERE thread_id=? AND `+pendingWhere, threadID, mailInFlight, NoteMail, RelayMail, HeldMail).Scan(&n)
	return n, err
}

func (s *Store) DropMail(threadID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE mailbox SET delivered=-1 WHERE thread_id=? AND delivered IN (0, ?)`, threadID, mailInFlight)
	return err
}

// WaitingMail: the thread's messages not delivered yet (waiting, or handed over and in flight),
// oldest first.
func (s *Store) WaitingMail(threadID string) ([]Mail, error) {
	rows, err := s.db.Query(`SELECT id,thread_id,from_thread,kind,body,created,attachments,run_line,event_id FROM mailbox WHERE thread_id=? AND delivered IN (0, ?) ORDER BY id`, threadID, mailInFlight)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Mail
	for rows.Next() {
		var m Mail
		var atts string
		if err := rows.Scan(&m.ID, &m.ThreadID, &m.FromThread, &m.Kind, &m.Body, &m.Created, &atts, &m.RunLine, &m.EventID); err != nil {
			return nil, err
		}
		m.Attachments = parseAttachments(atts)
		out = append(out, m)
	}
	return out, rows.Err()
}

// StopMail is a Stop's share of the mailbox, for the messages up to id upTo (what the engine
// read with WaitingMail: one that comes after the Stop stays as it is). Those in keep become
// notes with the text given (the engine frames an agent's words as before, so a note doesn't
// pass them off as Switchboard's), waiting for the next turn; notes stay, and one handed over
// with the stopped turn waits again; the rest (what the user queued, Switchboard's nudges to
// carry on) is dropped.
func (s *Store) StopMail(threadID string, keep map[int64]string, upTo int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for id, body := range keep {
		res, err := tx.Exec(`UPDATE mailbox SET kind=?, body=?, lines=?, delivered=0 WHERE id=? AND thread_id=? AND delivered IN (0, ?)`,
			NoteMail, body, MailLines(body), id, threadID, mailInFlight)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 { // (its words changed: the blob ids they mention too)
			var atts string
			if err := tx.QueryRow(`SELECT attachments FROM mailbox WHERE id=?`, id).Scan(&atts); err != nil {
				return err
			}
			if err := setRefs(tx, refMail, strconv.FormatInt(id, 10), body, atts); err != nil {
				return err
			}
		}
	}
	if _, err := tx.Exec(`UPDATE mailbox SET delivered=0 WHERE thread_id=? AND delivered=? AND kind=? AND id<=?`, threadID, mailInFlight, NoteMail, upTo); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE mailbox SET delivered=-1 WHERE thread_id=? AND delivered IN (0, ?) AND kind!=? AND id<=?`, threadID, mailInFlight, NoteMail, upTo); err != nil {
		return err
	}
	return tx.Commit()
}

// DropSystemMail drops the thread's pending messages from Switchboard itself whose text
// starts with prefix (a handoff brief that a cleared context must not carry on), whether
// they'd start a turn or wait for one (a note: setModel, StopMail).
func (s *Store) DropSystemMail(threadID, prefix string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE mailbox SET delivered=-1 WHERE thread_id=? AND delivered=0 AND kind IN ('system', ?) AND from_thread='system' AND substr(body,1,?)=?`,
		threadID, NoteMail, len(prefix), prefix)
	return err
}

// ---------- todos ----------

func (s *Store) SetTodos(threadID string, items json.RawMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO todos(thread_id,items,updated) VALUES(?,?,?) ON CONFLICT(thread_id) DO UPDATE SET items=excluded.items, updated=excluded.updated`, threadID, string(items), now())
	return err
}

func (s *Store) Todos(threadID string) (json.RawMessage, error) {
	var items string
	err := s.db.QueryRow(`SELECT items FROM todos WHERE thread_id=?`, threadID).Scan(&items)
	if errors.Is(err, sql.ErrNoRows) {
		return json.RawMessage("[]"), nil
	}
	return json.RawMessage(items), err
}

// ---------- artifacts ----------

type Artifact struct {
	ID        string `json:"id"`
	ProjectID string `json:"project_id"`
	ThreadID  string `json:"thread_id"`
	Kind      string `json:"kind"` // markdown | plan | mermaid | html | code
	Title     string `json:"title"`
	Version   int    `json:"version"`
	Content   string `json:"content,omitempty"`
	Author    string `json:"author,omitempty"` // of this version: a chat id or "user"
	// Canvas: 2 when the server built this version's page as a design canvas (from the agent's
	// source, or rebuilt from the user's edit), 0 otherwise. The apps host the comment bridge
	// only for 2: a page can't claim it, whatever its markup says. Always sent.
	Canvas  int   `json:"canvas"`
	Created int64 `json:"created"`
	Updated int64 `json:"updated"`
	// in lists (ListArtifacts): the latest version's size in bytes, how many versions
	// there are, and a line of its text (where a search matched)
	Size     int64  `json:"size,omitempty"`
	Versions int    `json:"versions,omitempty"`
	Snippet  string `json:"snippet,omitempty"`
}

func (s *Store) CreateArtifact(a *Artifact) error {
	if a.Kind == VideoKind { // (only a delivery writes one: PutVideoVersion)
		return ErrVideoKind
	}
	if len(a.Content) > MaxArtifactSize {
		return errTooBig
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a.ID = NewID("ar_")
	a.Version = 1
	a.Created, a.Updated = now(), now()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO artifacts(id,project_id,thread_id,kind,title,version,created,updated,size) VALUES(?,?,?,?,?,?,?,?,?)`,
		a.ID, a.ProjectID, a.ThreadID, a.Kind, a.Title, a.Version, a.Created, a.Updated, len(a.Content)); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO artifact_versions(artifact_id,version,content,author,ts,canvas) VALUES(?,?,?,?,?,?)`, a.ID, 1, a.Content, a.Author, a.Created, a.Canvas); err != nil {
		return err
	}
	if err := addRefs(tx, refArtifact, artifactOwner(a.ID, 1), blobTokens(a.Content)); err != nil {
		return err
	}
	return tx.Commit()
}

// UpdateArtifact stores a new version. baseVersion must equal the current version.
func (s *Store) UpdateArtifact(id string, baseVersion int, content, author, title string) (*Artifact, error) {
	return s.UpdateArtifactPage(id, baseVersion, content, author, title, 0)
}

// UpdateArtifactPage is UpdateArtifact with the version's Artifact.Canvas (2: a canvas page
// the server built).
func (s *Store) UpdateArtifactPage(id string, baseVersion int, content, author, title string, canvas int) (*Artifact, error) {
	if len(content) > MaxArtifactSize {
		return nil, errTooBig
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var a Artifact
	err = tx.QueryRow(`SELECT id,project_id,thread_id,kind,title,version,created,updated FROM artifacts WHERE id=?`, id).
		Scan(&a.ID, &a.ProjectID, &a.ThreadID, &a.Kind, &a.Title, &a.Version, &a.Created, &a.Updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	if a.Kind == VideoKind { // (only a delivery writes one: PutVideoVersion)
		return &a, ErrVideoKind
	}
	if baseVersion != a.Version {
		return &a, ErrConflict
	}
	a.Version++
	a.Updated = now()
	if title != "" {
		a.Title = title
	}
	if _, err := tx.Exec(`UPDATE artifacts SET version=?, updated=?, title=?, size=? WHERE id=?`, a.Version, a.Updated, a.Title, len(content), a.ID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`INSERT INTO artifact_versions(artifact_id,version,content,author,ts,canvas) VALUES(?,?,?,?,?,?)`, a.ID, a.Version, content, author, a.Updated, canvas); err != nil {
		return nil, err
	}
	if err := addRefs(tx, refArtifact, artifactOwner(a.ID, a.Version), blobTokens(content)); err != nil {
		return nil, err
	}
	a.Content, a.Author, a.Canvas = content, author, canvas
	return &a, tx.Commit()
}

func (s *Store) Artifact(id string, version int) (*Artifact, error) {
	var a Artifact
	err := s.db.QueryRow(`SELECT id,project_id,thread_id,kind,title,version,created,updated FROM artifacts WHERE id=?`, id).
		Scan(&a.ID, &a.ProjectID, &a.ThreadID, &a.Kind, &a.Title, &a.Version, &a.Created, &a.Updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	v := a.Version
	if version > 0 {
		v = version
	}
	err = s.db.QueryRow(`SELECT content,author,canvas FROM artifact_versions WHERE artifact_id=? AND version=?`, id, v).Scan(&a.Content, &a.Author, &a.Canvas)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	a.Version = v
	return &a, err
}

// ArtifactInfo is an artifact without its content: where it belongs, its kind, title and
// current version.
func (s *Store) ArtifactInfo(id string) (*Artifact, error) {
	var a Artifact
	err := s.db.QueryRow(`SELECT id,project_id,thread_id,kind,title,version,created,updated FROM artifacts WHERE id=?`, id).
		Scan(&a.ID, &a.ProjectID, &a.ThreadID, &a.Kind, &a.Title, &a.Version, &a.Created, &a.Updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	return &a, nil
}

// ---------- blobs ----------

type Blob struct {
	SHA       string `json:"sha"`
	Mime      string `json:"mime"`
	Size      int64  `json:"size"`
	Name      string `json:"name"`
	ProjectID string `json:"project_id"`
}

func (s *Store) PutBlob(b *Blob) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT OR IGNORE INTO blobs(sha,mime,size,name,project_id,created) VALUES(?,?,?,?,?,?)`, b.SHA, b.Mime, b.Size, b.Name, b.ProjectID, now())
	return err
}

// ThreadBlobs lists the files a chat keeps while it exists: those shown in it ("media"
// events: files its agent attached) and those the user sent to it.
func (s *Store) ThreadBlobs(threadID string) (map[string]bool, error) {
	rows, err := s.db.Query(`SELECT json_extract(payload,'$.sha') FROM events WHERE thread_id=? AND type='media' AND json_valid(payload)
		UNION SELECT sha FROM uploads WHERE thread_id=? AND sent=1`, threadID, threadID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var sha sql.NullString
		if err := rows.Scan(&sha); err != nil {
			return nil, err
		}
		if sha.Valid {
			out[sha.String] = true
		}
	}
	return out, rows.Err()
}

func (s *Store) Blob(sha string) (*Blob, error) {
	var b Blob
	err := s.db.QueryRow(`SELECT sha,mime,size,name,project_id FROM blobs WHERE sha=?`, sha).Scan(&b.SHA, &b.Mime, &b.Size, &b.Name, &b.ProjectID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &b, err
}

// ---------- grants ----------

// Grant is permission the user gave in their own message ("push it", "open a PR"). It
// holds only for the turn that message started.
type Grant struct {
	Push bool `json:"push"`
	PR   bool `json:"pr"`
	// User: the user spoke in this turn (their message started it or arrived during it, or
	// they answered a question). Never sent by clients; set from the mail itself.
	User bool `json:"-"`
	// Wrote: the user wrote to the chat in this turn (User, but not only an answer to its
	// question): they're working with it, and its coordinator needn't hear how the turn ended.
	Wrote bool `json:"-"`
	// Ask: the user's Yes to a question an agent asked about one pull request (ask_user with
	// pull_request). It permits that one action on that one request, in that one chat, and
	// nothing else — never a push, never another request. Never sent by clients: it is made
	// from the answer itself (core.AnswerInboxAlways).
	Ask *AskedPR `json:"-"`
}

// AskedPR is what the user said Yes to: one pull request of one repository, and the action
// the question named. Merge implies taking it out of draft, since a draft cannot be merged.
type AskedPR struct {
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	Action string `json:"action"` // ready | merge
}

// Covers tells whether this permission reaches an action on a request: the same repository
// and number, and an action the user's Yes named.
func (a *AskedPR) Covers(repo string, num int, action string) bool {
	if a == nil || a.Number <= 0 || a.Number != num || a.Repo == "" || a.Repo != repo {
		return false
	}
	switch action {
	case "ready":
		return a.Action == "ready" || a.Action == "merge"
	case "merge":
		return a.Action == "merge"
	}
	return false
}

func askJSON(a *AskedPR) string {
	if a == nil || a.Number <= 0 || a.Repo == "" || (a.Action != "ready" && a.Action != "merge") {
		return ""
	}
	b, _ := json.Marshal(a)
	return string(b)
}

func parseAsked(s string) *AskedPR {
	if s == "" {
		return nil
	}
	var a AskedPR
	if json.Unmarshal([]byte(s), &a) != nil || a.Number <= 0 || a.Repo == "" {
		return nil
	}
	return &a
}

// sameAsked: two answers about different requests cancel out (neither is granted).
func sameAsked(a, b *AskedPR) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// fromUser tells whether a message is the user's own words: a message or an answer, not an
// approval's notice or anything an agent or the system sent.
func fromUser(from, kind string) bool { return userTurnOf(from, kind) > 0 }

// userTurnOf: how the user spoke in a message, as the grants table keeps it (the larger wins
// within a turn): 2 they wrote to the chat, 1 they only answered its question, 0 not them.
func userTurnOf(from, kind string) int {
	switch {
	case from != "user":
		return 0
	case kind == "user":
		return 2
	case kind == "answer":
		return 1
	}
	return 0
}

// Grant returns the permission of the thread's current turn.
// A grant lasts its turn, and two hours at most: the turn's end is reported from inside
// the container, which a hijacked agent could hold back.
const grantTTL = 2 * time.Hour

// stale: a message too old for the permission it carries to count (it waited past grantTTL).
func stale(created int64) bool { return created <= now()-grantTTL.Milliseconds() }

func (s *Store) Grant(threadID string) Grant {
	var p, r, u int
	var ask string
	_ = s.db.QueryRow(`SELECT push,pr,user_turn,ask FROM grants WHERE thread_id=? AND active=1 AND created>?`, threadID, now()-grantTTL.Milliseconds()).Scan(&p, &r, &u, &ask)
	return Grant{Push: p == 1, PR: r == 1, User: u >= 1, Wrote: u >= 2, Ask: parseAsked(ask)}
}

// UseAskGrant spends the turn's answer permission on one action: it reports whether the
// user's Yes covered it, and the permission is gone once it has (one Yes, one action).
// An action it doesn't cover leaves it untouched.
func (s *Store) UseAskGrant(threadID, repo string, num int, action string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ask string
	if err := s.db.QueryRow(`SELECT ask FROM grants WHERE thread_id=? AND active=1 AND created>?`, threadID, now()-grantTTL.Milliseconds()).Scan(&ask); err != nil {
		return false
	}
	if !parseAsked(ask).Covers(repo, num, action) {
		return false
	}
	_, _ = s.db.Exec(`UPDATE grants SET ask='' WHERE thread_id=?`, threadID)
	// The source mail's Yes is spent: clear it there too so UndeliverMail's recompute can't
	// bring it back.
	_, _ = s.db.Exec(`UPDATE mailbox SET grant_ask='' WHERE thread_id=? AND id IN (SELECT mail_id FROM grant_mail WHERE thread_id=?)`, threadID, threadID)
	_, _ = s.db.Exec(`UPDATE grant_mail SET ask='' WHERE thread_id=?`, threadID)
	return true
}

// EndGrant drops the thread's turn permission (turn finished, stopped, or runner restarted).
func (s *Store) EndGrant(threadID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.db.Exec(`DELETE FROM grants WHERE thread_id=?`, threadID)
	_, _ = s.db.Exec(`DELETE FROM grant_mail WHERE thread_id=?`, threadID)
	// grant_base stays until the next turn's ConfirmMail replaces it: a late undo of a
	// machine-relayed answer still needs the turn's base mentions to lower correctly.
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ---------- connections (GitHub / GitLab) ----------

// Connection is a git host account. Secret is kind-specific JSON (GitHub App credentials and
// installations, or a GitLab token); it never leaves the control plane.
type Connection struct {
	ID      string          `json:"id"`
	Kind    string          `json:"kind"` // github | gitlab
	Name    string          `json:"name"`
	BaseURL string          `json:"base_url"`
	Account string          `json:"account"`
	Secret  json.RawMessage `json:"-"`
	Created int64           `json:"created"`
}

func (s *Store) PutConnection(c *Connection) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.credentialsChanged()
	if c.ID == "" {
		c.ID = NewID("cn_")
		c.Created = now()
	}
	_, err := s.db.Exec(`INSERT INTO connections(id,kind,name,base_url,account,secret,created) VALUES(?,?,?,?,?,?,?)
	  ON CONFLICT(id) DO UPDATE SET name=excluded.name, account=excluded.account, secret=excluded.secret`,
		c.ID, c.Kind, c.Name, c.BaseURL, c.Account, s.seal("connections.secret", string(c.Secret)), c.Created)
	return err
}

// UpdateConnection changes an existing connection's name, account and secret; ErrNotFound when
// it's gone (unlike PutConnection, it never brings a deleted one back).
func (s *Store) UpdateConnection(c *Connection) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.credentialsChanged()
	res, err := s.db.Exec(`UPDATE connections SET name=?, account=?, secret=? WHERE id=?`,
		c.Name, c.Account, s.seal("connections.secret", string(c.Secret)), c.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) Connection(id string) (*Connection, error) {
	var c Connection
	var sec string
	err := s.db.QueryRow(`SELECT id,kind,name,base_url,account,secret,created FROM connections WHERE id=?`, id).
		Scan(&c.ID, &c.Kind, &c.Name, &c.BaseURL, &c.Account, &sec, &c.Created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err == nil {
		sec, err = s.unseal("connections.secret", sec)
	}
	c.Secret = json.RawMessage(sec)
	return &c, err
}

func (s *Store) Connections() ([]Connection, error) {
	rows, err := s.db.Query(`SELECT id,kind,name,base_url,account,secret,created FROM connections ORDER BY created`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Connection
	for rows.Next() {
		var c Connection
		var sec string
		if err := rows.Scan(&c.ID, &c.Kind, &c.Name, &c.BaseURL, &c.Account, &sec, &c.Created); err != nil {
			return nil, err
		}
		if sec, err = s.unseal("connections.secret", sec); err != nil {
			return nil, err
		}
		c.Secret = json.RawMessage(sec)
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) DeleteConnection(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.credentialsChanged()
	_, err := s.db.Exec(`DELETE FROM connections WHERE id=?`, id)
	return err
}

// ---------- inbox ----------

type InboxItem struct {
	ID        string `json:"id"`
	ProjectID string `json:"project_id"`
	ThreadID  string `json:"thread_id"`
	Kind      string `json:"kind"` // question | approval
	Body      string `json:"body"`
	// Ask: how a question is answered (Ask as JSON; empty: free text)
	Ask      json.RawMessage `json:"ask,omitempty"`
	Answer   string          `json:"answer"`
	Created  int64           `json:"created"`
	Answered int64           `json:"answered"`
	// Outcome: how an approval's answer ended (an approval's server-side record of its
	// resolution, so a restart can tell the answers never carried out:
	// BootstrapApprovalsUnsettled). Not sent to clients: they follow the approval_resolved
	// events.
	Outcome string `json:"-"`
}

func (s *Store) PutInbox(it *InboxItem) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.putInbox(it)
}

// putInbox is PutInbox's core, for callers already holding the lock (PutNetworkQuestion).
func (s *Store) putInbox(it *InboxItem) error {
	if it.ID == "" {
		it.ID = NewID("ib_")
	}
	it.Created = now()
	tokens := blobTokens(it.Body)
	if len(tokens) == 0 {
		_, err := s.db.Exec(`INSERT INTO inbox(id,project_id,thread_id,kind,body,created,ask) VALUES(?,?,?,?,?,?,?)`, it.ID, it.ProjectID, it.ThreadID, it.Kind, it.Body, it.Created, string(it.Ask))
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO inbox(id,project_id,thread_id,kind,body,created,ask) VALUES(?,?,?,?,?,?,?)`, it.ID, it.ProjectID, it.ThreadID, it.Kind, it.Body, it.Created, string(it.Ask)); err != nil {
		return err
	}
	if err := addRefs(tx, refInbox, it.ID, tokens); err != nil {
		return err
	}
	return tx.Commit()
}

// AnswerInbox records the answer to a pending item. check, if given, may refuse or reword
// the answer before it's recorded.
func (s *Store) AnswerInbox(id, answer string, check ...func(*InboxItem, string) (string, error)) (*InboxItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var it InboxItem
	var ask string
	err := s.db.QueryRow(`SELECT id,project_id,thread_id,kind,body,answer,created,answered,ask FROM inbox WHERE id=?`, id).
		Scan(&it.ID, &it.ProjectID, &it.ThreadID, &it.Kind, &it.Body, &it.Answer, &it.Created, &it.Answered, &ask)
	if ask != "" {
		it.Ask = json.RawMessage(ask)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	if it.Answered != 0 {
		return &it, ErrConflict
	}
	for _, c := range check {
		if answer, err = c(&it, answer); err != nil {
			return &it, err
		}
	}
	it.Answer, it.Answered = answer, now()
	_, err = s.db.Exec(`UPDATE inbox SET answer=?, answered=? WHERE id=?`, it.Answer, it.Answered, id)
	return &it, err
}

// CloseQuestion closes an open question without an answer (the agent withdrew it, or its
// chat ended): answered is set, answer stays empty, so clients show it's no longer waiting.
// Conditional on it still being open, so a card click at the same moment can't race it:
// when the click won, it returns the item as answered with ErrConflict.
func (s *Store) CloseQuestion(id string) (*InboxItem, error) {
	s.mu.Lock() // (AnswerInbox reads, then writes, under it)
	defer s.mu.Unlock()
	res, err := s.db.Exec(`UPDATE inbox SET answer='', answered=? WHERE id=? AND kind='question' AND answered=0`, now(), id)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	it, err := s.InboxItem(id)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		if it.Kind != "question" {
			return it, ErrNotFound
		}
		return it, ErrConflict
	}
	return it, nil
}

// SetInboxOutcome records how an approval's answer ended (bootstrap_save: saved, build_failed,
// …): an approval whose answer is recorded but whose outcome never is was cut short by the
// server stopping (a build under way when it did), and is settled at the next start
// (BootstrapApprovalsUnsettled).
func (s *Store) SetInboxOutcome(id, outcome string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE inbox SET outcome=? WHERE id=?`, outcome, id)
	return err
}

// BootstrapApprovalsUnsettled are the bootstrap proposals the user answered that were never
// carried out (no outcome recorded): the server stopped between the answer and its end.
func (s *Store) BootstrapApprovalsUnsettled() ([]InboxItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT id,project_id,thread_id,kind,body,answer,created,answered,ask FROM inbox
		WHERE kind='approval' AND answered!=0 AND outcome='' AND json_valid(body) AND json_extract(body,'$.action')='bootstrap_save' ORDER BY created`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InboxItem
	for rows.Next() {
		var it InboxItem
		var ask string
		if err := rows.Scan(&it.ID, &it.ProjectID, &it.ThreadID, &it.Kind, &it.Body, &it.Answer, &it.Created, &it.Answered, &ask); err != nil {
			return nil, err
		}
		if ask != "" {
			it.Ask = json.RawMessage(ask)
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// PendingBootstrapProposals are the project's bootstrap proposals still waiting for the
// user's answer (an agent's or Operator's), oldest first.
func (s *Store) PendingBootstrapProposals(projectID string) ([]InboxItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT id,project_id,thread_id,kind,body,answer,created,answered,ask FROM inbox
		WHERE project_id=? AND kind='approval' AND answered=0 AND json_valid(body) AND json_extract(body,'$.action')='bootstrap_save' ORDER BY created`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InboxItem
	for rows.Next() {
		var it InboxItem
		var ask string
		if err := rows.Scan(&it.ID, &it.ProjectID, &it.ThreadID, &it.Kind, &it.Body, &it.Answer, &it.Created, &it.Answered, &ask); err != nil {
			return nil, err
		}
		if ask != "" {
			it.Ask = json.RawMessage(ask)
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// WaitingForUser: the chat has a question or an approval the user hasn't answered yet.
func (s *Store) WaitingForUser(threadID string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM inbox WHERE thread_id=? AND answered=0`, threadID).Scan(&n)
	return n > 0, err
}

// OpenQuestions are the questions still waiting for an answer in the given chats, oldest first.
func (s *Store) OpenQuestions(threadIDs ...string) ([]InboxItem, error) {
	if len(threadIDs) == 0 {
		return nil, nil
	}
	args := make([]any, len(threadIDs))
	for i, id := range threadIDs {
		args[i] = id
	}
	q := `SELECT id,project_id,thread_id,kind,body,answer,created,answered,ask FROM inbox WHERE kind='question' AND answered=0 AND thread_id IN (?` +
		strings.Repeat(",?", len(threadIDs)-1) + `) ORDER BY created, id`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InboxItem
	for rows.Next() {
		var it InboxItem
		var ask string
		if err := rows.Scan(&it.ID, &it.ProjectID, &it.ThreadID, &it.Kind, &it.Body, &it.Answer, &it.Created, &it.Answered, &ask); err != nil {
			return nil, err
		}
		if ask != "" {
			it.Ask = json.RawMessage(ask)
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// InboxItem is one item, answered or not.
func (s *Store) InboxItem(id string) (*InboxItem, error) {
	var it InboxItem
	var ask string
	err := s.db.QueryRow(`SELECT id,project_id,thread_id,kind,body,answer,created,answered,ask,outcome FROM inbox WHERE id=?`, id).
		Scan(&it.ID, &it.ProjectID, &it.ThreadID, &it.Kind, &it.Body, &it.Answer, &it.Created, &it.Answered, &ask, &it.Outcome)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	if ask != "" {
		it.Ask = json.RawMessage(ask)
	}
	return &it, nil
}

func (s *Store) Inbox(pendingOnly bool) ([]InboxItem, error) {
	q := `SELECT id,project_id,thread_id,kind,body,answer,created,answered,ask FROM inbox`
	if pendingOnly {
		q += ` WHERE answered=0`
	}
	rows, err := s.db.Query(q + ` ORDER BY created DESC LIMIT 200`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InboxItem
	for rows.Next() {
		var it InboxItem
		var ask string
		if err := rows.Scan(&it.ID, &it.ProjectID, &it.ThreadID, &it.Kind, &it.Body, &it.Answer, &it.Created, &it.Answered, &ask); err != nil {
			return nil, err
		}
		if ask != "" {
			it.Ask = json.RawMessage(ask)
		}
		out = append(out, it)
	}
	return out, rows.Err()
}
