package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Files the user uploads to send with a message belong to the chat they were uploaded to:
// a message may carry only those, and the chat's runner may fetch only those it was sent.
// One removed before sending, or never sent, goes (with its blob, if nothing else has it).
// A conversation of Operator's holds its files the same way, its id as the chat's: that row is
// all that keeps a sent one (op_events records no references), and it goes with the conversation.

// ValidBlobSHA checks a blob id (sha-256, lowercase hex).
func ValidBlobSHA(s string) bool {
	return len(s) == 64 && strings.Trim(s, "0123456789abcdef") == ""
}

// PutUpload records a file uploaded to a chat. Uploading it again refreshes an unsent one.
func (s *Store) PutUpload(threadID, sha, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO uploads(thread_id,sha,name,created) VALUES(?,?,?,?)
		ON CONFLICT(thread_id,sha) DO UPDATE SET created=excluded.created, name=excluded.name WHERE sent=0`,
		threadID, sha, name, now())
	return err
}

// uploadProject is the project a file uploaded to a chat is stored under, or "" for one to a
// conversation of Operator's. ErrNotFound: neither is there to take it (a conversation that can
// only be read takes none).
func uploadProject(q rowQuerier, id string) (project string, err error) {
	err = q.QueryRow(`SELECT project_id FROM threads WHERE id=?1 UNION ALL SELECT '' FROM op_conversations WHERE id=?1 AND scope=''`, id).Scan(&project)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return project, err
}

type rowQuerier interface {
	QueryRow(query string, args ...any) *sql.Row
}

// UploadProject is uploadProject on the store.
func (s *Store) UploadProject(id string) (string, error) { return uploadProject(s.db, id) }

// PutBlobUpload records a blob and its upload to a chat in one transaction: something
// deleting the same bytes elsewhere never sees the blob without the upload that keeps it.
// ErrNotFound: the chat is gone (an upload to it would keep the blob for good).
func (s *Store) PutBlobUpload(b *Blob, threadID, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := uploadProject(tx, threadID); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO blobs(sha,mime,size,name,project_id,created) VALUES(?,?,?,?,?,?)`, b.SHA, b.Mime, b.Size, b.Name, b.ProjectID, now()); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO uploads(thread_id,sha,name,created) VALUES(?,?,?,?)
		ON CONFLICT(thread_id,sha) DO UPDATE SET created=excluded.created, name=excluded.name WHERE sent=0`,
		threadID, b.SHA, name, now()); err != nil {
		return err
	}
	return tx.Commit()
}

// Uploaded tells whether the file was uploaded to this chat (sent or not).
func (s *Store) Uploaded(threadID, sha string) bool {
	var one int
	return s.db.QueryRow(`SELECT 1 FROM uploads WHERE thread_id=? AND sha=?`, threadID, sha).Scan(&one) == nil
}

// MarkSent marks uploads as sent: they're part of the transcript now.
func (s *Store) MarkSent(threadID string, shas []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inTx(func(tx *sql.Tx) error {
		for _, sha := range shas {
			if _, err := tx.Exec(`UPDATE uploads SET sent=1 WHERE thread_id=? AND sha=?`, threadID, sha); err != nil {
				return err
			}
		}
		return nil
	})
}

// SentAttachment tells whether the user sent the blob to this chat (its runner may fetch it).
func (s *Store) SentAttachment(threadID, sha string) bool {
	if !ValidBlobSHA(sha) {
		return false
	}
	var one int
	return s.db.QueryRow(`SELECT 1 FROM uploads WHERE thread_id=? AND sha=? AND sent=1`, threadID, sha).Scan(&one) == nil
}

// DropUpload forgets a file uploaded to a chat and not sent. It returns the blobs nothing
// refers to any more (its own, and any other a delete left to check): the caller removes
// their files.
func (s *Store) DropUpload(threadID, sha string) (orphans []string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`DELETE FROM uploads WHERE thread_id=? AND sha=? AND sent=0`, threadID, sha)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, nil // sent (it stays with its message), or not there
	}
	if orphans, err = collectOrphans(tx, nil); err != nil {
		return nil, err
	}
	return orphans, tx.Commit()
}

// SweepUploads forgets files uploaded longer ago than age and never sent. It returns the
// blobs nothing refers to any more (the caller removes their files).
func (s *Store) SweepUploads(age time.Duration) (orphans []string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM uploads WHERE sent=0 AND created<?`, now()-age.Milliseconds()); err != nil {
		return nil, err
	}
	if orphans, err = collectOrphans(tx, nil); err != nil {
		return nil, err
	}
	return orphans, tx.Commit()
}

// ---------- blob references ----------
//
// A blob stays while anything refers to it: an upload to a chat (uploads), or a text that
// mentions its id: an event's payload (a message's attachments, an agent's media), an
// artifact version's content, a mailbox message's body or attachments (one still waiting for
// its chat), an inbox item's body (a question). Texts are many and big (the events alone are
// most of the database), so the ids each one mentions are recorded when it is written, in
// blob_refs (src: e events, a artifact_versions, m mailbox, i inbox; owner: the row's key),
// in the same transaction as the row. Every write of those columns goes through addRefs or
// setRefs; a row's delete, wherever it happens, removes its references by trigger and queues
// the ids they named in blob_unref, as a delete of an upload does. collectOrphans, in the
// deleting transaction, removes the queued blobs nothing refers to any more.

// blobRefsTable is the migration that adds them (store.go); blobRefsSchema the rest: the
// queue, the triggers and the indexes the checks use.
const blobRefsTable = `CREATE TABLE blob_refs(sha TEXT NOT NULL, src TEXT NOT NULL, owner TEXT NOT NULL,
  PRIMARY KEY(sha, src, owner)) WITHOUT ROWID`

const blobRefsSchema = `
CREATE INDEX IF NOT EXISTS blob_refs_owner ON blob_refs(src, owner);
CREATE INDEX IF NOT EXISTS uploads_sha ON uploads(sha);
CREATE TABLE IF NOT EXISTS blob_unref(sha TEXT PRIMARY KEY) WITHOUT ROWID;
CREATE TRIGGER IF NOT EXISTS blob_refs_events AFTER DELETE ON events BEGIN
  INSERT OR IGNORE INTO blob_unref(sha) SELECT sha FROM blob_refs WHERE src='e' AND owner=CAST(OLD.id AS TEXT);
  DELETE FROM blob_refs WHERE src='e' AND owner=CAST(OLD.id AS TEXT);
END;
CREATE TRIGGER IF NOT EXISTS blob_refs_artifacts AFTER DELETE ON artifact_versions BEGIN
  INSERT OR IGNORE INTO blob_unref(sha) SELECT sha FROM blob_refs WHERE src='a' AND owner=OLD.artifact_id || '/' || OLD.version;
  DELETE FROM blob_refs WHERE src='a' AND owner=OLD.artifact_id || '/' || OLD.version;
END;
CREATE TRIGGER IF NOT EXISTS blob_refs_mailbox AFTER DELETE ON mailbox BEGIN
  INSERT OR IGNORE INTO blob_unref(sha) SELECT sha FROM blob_refs WHERE src='m' AND owner=CAST(OLD.id AS TEXT);
  DELETE FROM blob_refs WHERE src='m' AND owner=CAST(OLD.id AS TEXT);
END;
CREATE TRIGGER IF NOT EXISTS blob_refs_inbox AFTER DELETE ON inbox BEGIN
  INSERT OR IGNORE INTO blob_unref(sha) SELECT sha FROM blob_refs WHERE src='i' AND owner=OLD.id;
  DELETE FROM blob_refs WHERE src='i' AND owner=OLD.id;
END;
CREATE TRIGGER IF NOT EXISTS blob_unref_uploads AFTER DELETE ON uploads BEGIN
  INSERT OR IGNORE INTO blob_unref(sha) VALUES(OLD.sha);
END;
`

// Where a reference was written (blob_refs.src).
const (
	refEvent    = "e"
	refArtifact = "a"
	refMail     = "m"
	refInbox    = "i"
)

func artifactOwner(id string, version int) string { return id + "/" + strconv.Itoa(version) }

// blobTokens lists the blob ids the texts may mention, each once: every run of 64 to 72 hex
// digits (either case: the old check was LIKE, which ignores it) gives each 64-digit window
// in it, lowercased; a longer run (data, not an id) its first and last. The server writes ids
// whole and on their own ("sha":"…", /blobs/…); the slack covers one glued to a JSON escape
// (\u003c…) or a URL's %2F. Errs toward keeping: an id it lists that is no blob costs a row.
func blobTokens(texts ...string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		s = strings.ToLower(s)
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, t := range texts {
		for i := 0; i < len(t); {
			if !isHex(t[i]) {
				i++
				continue
			}
			j := i
			for j < len(t) && isHex(t[j]) {
				j++
			}
			switch n := j - i; {
			case n < 64:
			case n <= 72:
				for k := i; k+64 <= j; k++ {
					add(t[k : k+64])
				}
			default:
				add(t[i : i+64])
				add(t[j-64 : j])
			}
			i = j
		}
	}
	return out
}

func isHex(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}

type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// addRefs records the blob ids a new row's texts mention (in the row's transaction).
func addRefs(tx execer, src, owner string, tokens []string) error {
	for _, sha := range tokens {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO blob_refs(sha,src,owner) VALUES(?,?,?)`, sha, src, owner); err != nil {
			return err
		}
	}
	return nil
}

// setRefs replaces the references of a row whose texts changed; the ids it no longer
// mentions wait in blob_unref for the next collectOrphans.
func setRefs(tx *sql.Tx, src, owner string, texts ...string) error {
	if _, err := tx.Exec(`INSERT OR IGNORE INTO blob_unref(sha) SELECT sha FROM blob_refs WHERE src=? AND owner=?`, src, owner); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM blob_refs WHERE src=? AND owner=?`, src, owner); err != nil {
		return err
	}
	return addRefs(tx, src, owner, blobTokens(texts...))
}

// collectOrphans is the one check before a blob goes: of the ids deletes queued (blob_unref)
// and those given, it removes the blob rows nothing refers to any more (no upload to any
// chat, no reference, no hold for a call to name it (bigfiles.go), not a document's preview) and returns them, for the caller to remove
// their files (Engine.removeBlobs). A document that goes takes its preview row, and its
// preview's PDF is checked in turn (previews.go). Ids that aren't blobs are skipped. The queue
// is emptied.
func collectOrphans(tx *sql.Tx, extra []string) ([]string, error) {
	cand := map[string]bool{}
	for _, sha := range extra {
		cand[sha] = true
	}
	rows, err := tx.Query(`SELECT sha FROM blob_unref`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var sha string
		if err := rows.Scan(&sha); err != nil {
			rows.Close()
			return nil, err
		}
		cand[sha] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`DELETE FROM blob_unref`); err != nil {
		return nil, err
	}
	shas := make([]string, 0, len(cand))
	for sha := range cand {
		if ValidBlobSHA(sha) {
			shas = append(shas, sha)
		}
	}
	slices.Sort(shas)
	var out []string
	gone := map[string]bool{}
	for len(shas) > 0 {
		sha := shas[0]
		shas = shas[1:]
		// (a document's preview keeps its PDF; a PDF's own preview row, itself, doesn't keep it)
		res, err := tx.Exec(`DELETE FROM blobs WHERE sha=?1
			AND NOT EXISTS(SELECT 1 FROM uploads WHERE sha=?1) AND NOT EXISTS(SELECT 1 FROM blob_refs WHERE sha=?1)
			AND NOT EXISTS(SELECT 1 FROM blob_holds WHERE sha=?1)
			AND NOT EXISTS(SELECT 1 FROM blob_previews WHERE preview_sha=?1 AND sha!=?1)`, sha)
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			continue
		}
		out, gone[sha] = append(out, sha), true
		// a document gone takes its preview with it: its PDF is checked (again) in turn
		var pdf string
		if err := tx.QueryRow(`DELETE FROM blob_previews WHERE sha=? RETURNING preview_sha`, sha).Scan(&pdf); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if pdf != "" && pdf != sha && ValidBlobSHA(pdf) && !gone[pdf] {
			shas = append(shas, pdf)
		}
	}
	return out, nil
}

// backfillBlobRefs records the references of every row written before blob_refs existed:
// once, in the migration's transaction (a crash leaves the database as it was, to do again).
// It reads each text once, a page at a time in key order, and returns how many it recorded.
func backfillBlobRefs(tx *sql.Tx) (int64, error) {
	var n int64
	for _, t := range []struct {
		src, q string
		after  []any
		scan   func(*sql.Rows) (after []any, owner string, texts []string, err error)
	}{
		{refEvent, `SELECT id, payload FROM events WHERE id>? ORDER BY id LIMIT ?`, []any{0},
			func(rows *sql.Rows) ([]any, string, []string, error) {
				var id int64
				var p string
				err := rows.Scan(&id, &p)
				return []any{id}, strconv.FormatInt(id, 10), []string{p}, err
			}},
		{refMail, `SELECT id, body, attachments FROM mailbox WHERE id>? ORDER BY id LIMIT ?`, []any{0},
			func(rows *sql.Rows) ([]any, string, []string, error) {
				var id int64
				var b, a string
				err := rows.Scan(&id, &b, &a)
				return []any{id}, strconv.FormatInt(id, 10), []string{b, a}, err
			}},
		{refInbox, `SELECT id, body FROM inbox WHERE id>? ORDER BY id LIMIT ?`, []any{""},
			func(rows *sql.Rows) ([]any, string, []string, error) {
				var id, b string
				err := rows.Scan(&id, &b)
				return []any{id}, id, []string{b}, err
			}},
		{refArtifact, `SELECT artifact_id, version, content FROM artifact_versions WHERE (artifact_id, version) > (?, ?)
			ORDER BY artifact_id, version LIMIT ?`, []any{"", 0},
			func(rows *sql.Rows) ([]any, string, []string, error) {
				var id, c string
				var v int
				err := rows.Scan(&id, &v, &c)
				return []any{id, v}, artifactOwner(id, v), []string{c}, err
			}},
	} {
		after := t.after
		for {
			rows, err := tx.Query(t.q, append(after, backfillPage)...)
			if err != nil {
				return n, err
			}
			type found struct {
				owner  string
				tokens []string
			}
			var refs []found
			read := 0
			for rows.Next() {
				key, owner, texts, err := t.scan(rows)
				if err != nil {
					rows.Close()
					return n, err
				}
				read, after = read+1, key
				if tokens := blobTokens(texts...); len(tokens) > 0 {
					refs = append(refs, found{owner, tokens})
				}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return n, err
			}
			for _, r := range refs {
				if err := addRefs(tx, t.src, r.owner, r.tokens); err != nil {
					return n, err
				}
				n += int64(len(r.tokens))
			}
			if read < backfillPage {
				break
			}
		}
	}
	return n, nil
}

const backfillPage = 1000

// GrantUpload lets a chat's runner fetch files another chat of the project, or Operator, holds
// (core: handFiles, opGrantFiles): all of them or none.
func (s *Store) GrantUpload(threadID string, files ...Attachment) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inTx(func(tx *sql.Tx) error {
		for _, f := range files {
			if !ValidBlobSHA(f.SHA) {
				return fmt.Errorf("bad file id")
			}
			// (only for a chat that still exists: a row for one deleted meanwhile would keep the blob)
			res, err := tx.Exec(`INSERT INTO uploads(thread_id,sha,name,created,sent) SELECT ?1,?2,?3,?4,1
				WHERE EXISTS(SELECT 1 FROM threads WHERE id=?1) AND EXISTS(SELECT 1 FROM blobs WHERE sha=?2)
				ON CONFLICT(thread_id,sha) DO UPDATE SET sent=1`, threadID, f.SHA, f.Name, now())
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return fmt.Errorf("no chat %s, or the file %s is gone", threadID, f.Name)
			}
		}
		return nil
	})
}

// RecentUserFiles: the files of the user's latest message with files among the last three
// this chat has read (delivered, or handed to its runner for the turn now starting), sent
// since the given time (ms): "here's the doc", a question, "yes, go" still finds the doc.
func (s *Store) RecentUserFiles(threadID string, since int64) []Attachment {
	rows, err := s.db.Query(`SELECT attachments FROM mailbox WHERE thread_id=? AND kind IN ('user','`+OperatorMail+`') AND (delivered>0 OR delivered=?) AND created>=?
		ORDER BY id DESC LIMIT 3`, threadID, mailInFlight, since)
	if err != nil {
		return nil
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		if rows.Scan(&raw) == nil && raw != "" {
			if atts := parseAttachments(raw); len(atts) > 0 {
				return atts
			}
		}
	}
	return nil
}

// SentFiles lists the files this chat was given, oldest first, each once: sent by the user,
// or handed on by another agent with a task or message. A fresh workspace gets them again.
func (s *Store) SentFiles(threadID string) ([]Attachment, error) {
	rows, err := s.db.Query(`SELECT attachments FROM mailbox WHERE thread_id=? AND attachments!='' ORDER BY id`, threadID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Attachment
	seen := map[string]bool{}
	for rows.Next() {
		var raw string
		if rows.Scan(&raw) != nil {
			continue
		}
		var atts []Attachment
		_ = json.Unmarshal([]byte(raw), &atts)
		for _, a := range atts {
			if k := a.SHA + "/" + a.Name; !seen[k] && ValidBlobSHA(a.SHA) {
				seen[k] = true
				out = append(out, a)
			}
		}
	}
	return out, rows.Err()
}
