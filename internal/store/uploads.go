package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Files the user uploads to send with a message belong to the chat they were uploaded to:
// a message may carry only those, and the chat's runner may fetch only those it was sent.
// One removed before sending, or never sent, goes (with its blob, if nothing else has it).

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

// PutBlobUpload records a blob and its upload to a chat in one transaction: something
// deleting the same bytes elsewhere never sees the blob without the upload that keeps it.
func (s *Store) PutBlobUpload(b *Blob, threadID, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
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
	for _, sha := range shas {
		if _, err := s.db.Exec(`UPDATE uploads SET sent=1 WHERE thread_id=? AND sha=?`, threadID, sha); err != nil {
			return err
		}
	}
	return nil
}

// SentAttachment tells whether the user sent the blob to this chat (its runner may fetch it).
func (s *Store) SentAttachment(threadID, sha string) bool {
	if !ValidBlobSHA(sha) {
		return false
	}
	var one int
	return s.db.QueryRow(`SELECT 1 FROM uploads WHERE thread_id=? AND sha=? AND sent=1`, threadID, sha).Scan(&one) == nil
}

// DropUpload forgets a file uploaded to a chat and not sent. orphan says its blob went too
// (the caller removes the file).
func (s *Store) DropUpload(threadID, sha string) (orphan bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`DELETE FROM uploads WHERE thread_id=? AND sha=? AND sent=0`, threadID, sha)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, nil // sent (it stays with its message), or not there
	}
	gone, err := unreferencedBlobs(tx, []string{sha})
	if err != nil {
		return false, err
	}
	return len(gone) > 0, tx.Commit()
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
	cut := now() - age.Milliseconds()
	rows, err := tx.Query(`SELECT DISTINCT sha FROM uploads WHERE sent=0 AND created<?`, cut)
	if err != nil {
		return nil, err
	}
	var shas []string
	for rows.Next() {
		var sha string
		if rows.Scan(&sha) == nil {
			shas = append(shas, sha)
		}
	}
	rows.Close()
	if _, err := tx.Exec(`DELETE FROM uploads WHERE sent=0 AND created<?`, cut); err != nil {
		return nil, err
	}
	if orphans, err = unreferencedBlobs(tx, shas); err != nil {
		return nil, err
	}
	return orphans, tx.Commit()
}

// UnreferencedBlobs is the one check before a blob goes: of these blob ids, it removes the
// rows of those nothing refers to any more (no upload to any chat, no event payload such as
// a message's attachments or an agent's media, no artifact) and returns them, for the
// caller to remove their files (Engine.removeBlobs). Ids that aren't blobs are skipped.
// Delete what referred to them first.
func (s *Store) UnreferencedBlobs(shas []string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	out, err := unreferencedBlobs(tx, shas)
	if err != nil {
		return nil, err
	}
	return out, tx.Commit()
}

func unreferencedBlobs(tx *sql.Tx, shas []string) ([]string, error) {
	var out []string
	for _, sha := range shas {
		var one int
		if !ValidBlobSHA(sha) || tx.QueryRow(`SELECT 1 FROM blobs WHERE sha=?`, sha).Scan(&one) != nil {
			continue
		}
		like := "%" + sha + "%"
		if tx.QueryRow(`SELECT 1 FROM uploads WHERE sha=? LIMIT 1`, sha).Scan(&one) == nil ||
			tx.QueryRow(`SELECT 1 FROM events WHERE payload LIKE ? LIMIT 1`, like).Scan(&one) == nil ||
			tx.QueryRow(`SELECT 1 FROM artifact_versions WHERE content LIKE ? LIMIT 1`, like).Scan(&one) == nil ||
			// a message still waiting for its chat, or a question
			tx.QueryRow(`SELECT 1 FROM mailbox WHERE body LIKE ? OR attachments LIKE ? LIMIT 1`, like, like).Scan(&one) == nil ||
			tx.QueryRow(`SELECT 1 FROM inbox WHERE body LIKE ? LIMIT 1`, like).Scan(&one) == nil {
			continue
		}
		if _, err := tx.Exec(`DELETE FROM blobs WHERE sha=?`, sha); err != nil {
			return nil, err
		}
		out = append(out, sha)
	}
	return out, nil
}

// forgetUploads deletes the chats' upload rows and returns their blob ids.
func forgetUploads(tx *sql.Tx, threadIDs []string) ([]string, error) {
	in, args := inList(threadIDs)
	rows, err := tx.Query(`SELECT DISTINCT sha FROM uploads WHERE thread_id IN `+in, args...)
	if err != nil {
		return nil, err
	}
	var shas []string
	for rows.Next() {
		var sha string
		if rows.Scan(&sha) == nil {
			shas = append(shas, sha)
		}
	}
	rows.Close()
	_, err = tx.Exec(`DELETE FROM uploads WHERE thread_id IN `+in, args...)
	return shas, err
}

// GrantUpload lets a chat's runner fetch a file another chat of the project holds: one
// agent handing the user's file on with a task or message (core: handFiles).
func (s *Store) GrantUpload(threadID, sha, name string) error {
	if !ValidBlobSHA(sha) {
		return fmt.Errorf("bad file id")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// (only for a chat that still exists: a row for one deleted meanwhile would keep the blob)
	res, err := s.db.Exec(`INSERT INTO uploads(thread_id,sha,name,created,sent) SELECT ?,?,?,?,1 WHERE EXISTS(SELECT 1 FROM threads WHERE id=?)
		ON CONFLICT(thread_id,sha) DO UPDATE SET sent=1`, threadID, sha, name, now(), threadID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("no chat %s", threadID)
	}
	return nil
}

// RecentUserFiles: the files of the user's latest message with files among the last three
// this chat has read (delivered, or handed to its runner for the turn now starting), sent
// since the given time (ms): "here's the doc", a question, "yes, go" still finds the doc.
func (s *Store) RecentUserFiles(threadID string, since int64) []Attachment {
	rows, err := s.db.Query(`SELECT attachments FROM mailbox WHERE thread_id=? AND kind='user' AND (delivered>0 OR delivered=?) AND created>=?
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
