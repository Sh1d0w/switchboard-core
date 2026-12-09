package store

import (
	"database/sql"
	"errors"
)

// A document's preview (core/previews.go): a PDF the apps draw its pages from, kept as a blob
// of its own (preview_sha; a PDF's is the file itself), with the state of its making. One row per
// document blob; it goes when the document's blob goes, and its PDF with it unless something
// else refers to that (collectOrphans).

const blobPreviewsTable = `CREATE TABLE blob_previews(sha TEXT PRIMARY KEY, state TEXT NOT NULL,
  preview_sha TEXT NOT NULL DEFAULT '', pages INTEGER NOT NULL DEFAULT 0, unit TEXT NOT NULL DEFAULT 'page',
  size INTEGER NOT NULL DEFAULT 0, error TEXT NOT NULL DEFAULT '', ext TEXT NOT NULL DEFAULT '', made INTEGER NOT NULL) WITHOUT ROWID`

const blobPreviewsIndex = `CREATE INDEX IF NOT EXISTS blob_previews_pdf ON blob_previews(preview_sha)`

// The states of a preview.
const (
	PreviewPending = "pending"
	PreviewReady   = "ready"
	PreviewFailed  = "failed"
)

// Preview is a document's preview as the apps get it (user_message attachments, media,
// attachment_preview events).
type Preview struct {
	State string `json:"state"`
	SHA   string `json:"sha,omitempty"`   // the PDF (ready)
	Pages int    `json:"pages,omitempty"` // (ready; none for a PDF the user sent: the apps count)
	Unit  string `json:"unit,omitempty"`  // page or slide
	Size  int64  `json:"size,omitempty"`  // the PDF's bytes (ready)
	Error string `json:"error,omitempty"` // (failed) one line for the user
	// Ext: the extension the document was sent under (".docx"; the server's own, never sent):
	// what a pending preview is made as. The blob's name is that of whoever stored the bytes first.
	Ext string `json:"-"`
}

// BlobPreview is the preview of a document blob (ErrNotFound: none was asked for).
func (s *Store) BlobPreview(sha string) (*Preview, error) {
	var p Preview
	err := s.db.QueryRow(`SELECT state, preview_sha, pages, unit, size, error, ext FROM blob_previews WHERE sha=?`, sha).
		Scan(&p.State, &p.SHA, &p.Pages, &p.Unit, &p.Size, &p.Error, &p.Ext)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &p, err
}

// SetPreview records a document's preview, made or failed. With pdf (ready), the PDF's blob row
// goes in with it, in one transaction, so nothing deleting blobs meanwhile sees one without the
// other. ErrNotFound: the document's blob is gone (deleted while its preview was being made);
// the caller removes a PDF file it wrote.
func (s *Store) SetPreview(sha string, p Preview, pdf *Blob) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inTx(func(tx *sql.Tx) error {
		var one int
		if err := tx.QueryRow(`SELECT 1 FROM blobs WHERE sha=?`, sha).Scan(&one); errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if pdf != nil {
			if _, err := tx.Exec(`INSERT OR IGNORE INTO blobs(sha,mime,size,name,project_id,created) VALUES(?,?,?,?,?,?)`,
				pdf.SHA, pdf.Mime, pdf.Size, pdf.Name, pdf.ProjectID, now()); err != nil {
				return err
			}
		}
		// (the PDF it had before, if another, waits for the next check)
		if _, err := tx.Exec(`INSERT OR IGNORE INTO blob_unref(sha) SELECT preview_sha FROM blob_previews WHERE sha=? AND preview_sha NOT IN ('', ?)`, sha, p.SHA); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO blob_previews(sha,state,preview_sha,pages,unit,size,error,ext,made) VALUES(?,?,?,?,?,?,?,?,?)
			ON CONFLICT(sha) DO UPDATE SET state=excluded.state, preview_sha=excluded.preview_sha, pages=excluded.pages,
			unit=excluded.unit, size=excluded.size, error=excluded.error, ext=excluded.ext, made=excluded.made`,
			sha, p.State, p.SHA, p.Pages, p.Unit, p.Size, p.Error, p.Ext, now())
		return err
	})
}

// PendingPreviews lists the documents whose previews were under way (a restart stopped them).
func (s *Store) PendingPreviews() ([]string, error) {
	rows, err := s.db.Query(`SELECT sha FROM blob_previews WHERE state=? ORDER BY made`, PreviewPending)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var sha string
		if err := rows.Scan(&sha); err != nil {
			return nil, err
		}
		out = append(out, sha)
	}
	return out, rows.Err()
}

// ChatOf is a chat (and its project) by id.
type ChatOf struct{ ProjectID, ThreadID string }

// FileChats lists the chats whose transcripts show the file: a user's message that sent it, or
// an agent's media row (a helper's is in its own chat and in the main chat).
func (s *Store) FileChats(sha string) ([]ChatOf, error) {
	rows, err := s.db.Query(`SELECT DISTINCT e.project_id, e.thread_id FROM blob_refs r JOIN events e ON e.id = CAST(r.owner AS INTEGER)
		WHERE r.sha=? AND r.src=? AND e.type IN ('user_message', 'media') AND e.thread_id != ''`, sha, refEvent)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChatOf
	for rows.Next() {
		var c ChatOf
		if err := rows.Scan(&c.ProjectID, &c.ThreadID); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
