package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"regexp"
	"time"
)

// Big files: an upload sent in chunks (the apps' footage, core/chunkupload.go), and a file an
// agent's runner streamed out of its container before the tool call that names it
// (core/blobstream.go).
//
// A chunked upload is a row here and its part file (<data>/tmp/uploads/<id>.part) until it
// completes: then its blob and its upload to the chat are written as a single-request upload's
// are, and the row stays, with the blob's id, so a repeated complete answers the same. Rows
// untouched for a day go (SweepPendingUploads), and so do a deleted chat's.
//
// A file a runner streamed out is a blob nothing refers to yet: a hold keeps it (collectOrphans
// passes it by) until the call that names it writes its reference, or the hold expires and the
// sweep checks it like any blob a delete left (SweepHolds).

const pendingUploadsTable = `CREATE TABLE pending_uploads(id TEXT PRIMARY KEY, thread_id TEXT NOT NULL,
  name TEXT NOT NULL, size INTEGER NOT NULL, received INTEGER NOT NULL DEFAULT 0, sha TEXT NOT NULL DEFAULT '',
  created INTEGER NOT NULL, touched INTEGER NOT NULL)`

const pendingUploadsIndex = `CREATE INDEX IF NOT EXISTS pending_uploads_thread ON pending_uploads(thread_id)`

const blobHoldsTable = `CREATE TABLE blob_holds(sha TEXT NOT NULL, thread_id TEXT NOT NULL, project_id TEXT NOT NULL,
  expires INTEGER NOT NULL, PRIMARY KEY(sha, thread_id)) WITHOUT ROWID`

// (a hold that goes queues its blob for the next collectOrphans, as an upload's delete does)
const blobHoldsSchema = `
CREATE INDEX IF NOT EXISTS blob_holds_thread ON blob_holds(thread_id);
CREATE TRIGGER IF NOT EXISTS blob_unref_holds AFTER DELETE ON blob_holds BEGIN
  INSERT OR IGNORE INTO blob_unref(sha) VALUES(OLD.sha);
END;
`

// PendingUpload is a chunked upload: Offset bytes of Size received; SHA is the blob's once it
// completed.
type PendingUpload struct {
	ID       string `json:"id"`
	ThreadID string `json:"-"`
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	Offset   int64  `json:"offset"`
	SHA      string `json:"-"`
	Created  int64  `json:"-"`
	Touched  int64  `json:"-"`
}

// ErrTooManyUploads: the chat has as many unfinished uploads as it may.
var ErrTooManyUploads = errors.New("too many uploads in progress")

var uploadIDRe = regexp.MustCompile(`^up_[0-9a-f]{32}$`)

// ValidUploadID checks a chunked upload's id (128 random bits): only such an id names a file.
func ValidUploadID(id string) bool { return uploadIDRe.MatchString(id) }

// NewUploadID makes a chunked upload's id.
func NewUploadID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return "up_" + hex.EncodeToString(b)
}

// CreatePendingUpload records a new chunked upload to a chat that exists, unless the chat
// already has max unfinished ones (ErrTooManyUploads).
func (s *Store) CreatePendingUpload(u *PendingUpload, max int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inTx(func(tx *sql.Tx) error {
		var exists, open int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM threads WHERE id=?`, u.ThreadID).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			return ErrNotFound
		}
		if err := tx.QueryRow(`SELECT COUNT(*) FROM pending_uploads WHERE thread_id=? AND sha=''`, u.ThreadID).Scan(&open); err != nil {
			return err
		}
		if open >= max {
			return ErrTooManyUploads
		}
		u.Created, u.Touched, u.Offset = now(), now(), 0
		_, err := tx.Exec(`INSERT INTO pending_uploads(id,thread_id,name,size,received,created,touched) VALUES(?,?,?,?,0,?,?)`,
			u.ID, u.ThreadID, u.Name, u.Size, u.Created, u.Touched)
		return err
	})
}

// PendingUploadByID reads a chunked upload (ErrNotFound: none, or swept).
func (s *Store) PendingUploadByID(id string) (*PendingUpload, error) {
	var u PendingUpload
	err := s.db.QueryRow(`SELECT id,thread_id,name,size,received,sha,created,touched FROM pending_uploads WHERE id=?`, id).
		Scan(&u.ID, &u.ThreadID, &u.Name, &u.Size, &u.Offset, &u.SHA, &u.Created, &u.Touched)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &u, err
}

// SetUploadOffset records how much of an unfinished upload is on disk. false: the upload is
// no longer there (cancelled, or swept, while its chunk was written).
func (s *Store) SetUploadOffset(id string, offset int64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`UPDATE pending_uploads SET received=?, touched=? WHERE id=? AND sha=''`, offset, now(), id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// UnfinishedUploadBytes is the room the unfinished chunked uploads will still take: what each
// has yet to receive, and its copy in the chat's workspace.
func (s *Store) UnfinishedUploadBytes() (int64, error) {
	var n int64
	err := s.db.QueryRow(`SELECT COALESCE(SUM(2*size - received), 0) FROM pending_uploads WHERE sha=''`).Scan(&n)
	return n, err
}

// BlobIDs lists every blob the store has a row for.
func (s *Store) BlobIDs() (map[string]bool, error) {
	rows, err := s.db.Query(`SELECT sha FROM blobs`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var sha string
		if err := rows.Scan(&sha); err != nil {
			return nil, err
		}
		out[sha] = true
	}
	return out, rows.Err()
}

// FinishUpload writes a completed upload's blob and its upload to the chat (as PutBlobUpload)
// and marks the chunked upload complete, in one transaction. ErrNotFound: the upload or its
// chat went meanwhile.
func (s *Store) FinishUpload(id string, b *Blob) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inTx(func(tx *sql.Tx) error {
		var threadID, name string
		err := tx.QueryRow(`SELECT p.thread_id, p.name FROM pending_uploads p JOIN threads t ON t.id=p.thread_id WHERE p.id=? AND p.sha=''`, id).Scan(&threadID, &name)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO blobs(sha,mime,size,name,project_id,created) VALUES(?,?,?,?,?,?)`, b.SHA, b.Mime, b.Size, b.Name, b.ProjectID, now()); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO uploads(thread_id,sha,name,created) VALUES(?,?,?,?)
			ON CONFLICT(thread_id,sha) DO UPDATE SET created=excluded.created, name=excluded.name WHERE sent=0`, threadID, b.SHA, name, now()); err != nil {
			return err
		}
		_, err = tx.Exec(`UPDATE pending_uploads SET sha=?, received=size, touched=? WHERE id=?`, b.SHA, now(), id)
		return err
	})
}

// DropPendingUpload forgets a chunked upload (its part file is the caller's). A completed
// one's blob stays with its upload to the chat.
func (s *Store) DropPendingUpload(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`DELETE FROM pending_uploads WHERE id=?`, id)
	return err
}

// SweepPendingUploads forgets chunked uploads untouched for longer than age, and returns their
// ids (the caller removes their part files).
func (s *Store) SweepPendingUploads(age time.Duration) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`DELETE FROM pending_uploads WHERE touched<? RETURNING id`, now()-age.Milliseconds())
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

// UnfinishedUploadIDs lists the chunked uploads whose part files are wanted.
func (s *Store) UnfinishedUploadIDs() (map[string]bool, error) {
	rows, err := s.db.Query(`SELECT id FROM pending_uploads WHERE sha=''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// HoldBlob records a blob a chat's runner streamed out, held for that chat until expires (unix
// ms; a later hold of the same bytes by the same chat moves it), in one transaction: a delete
// of the same bytes elsewhere never sees the blob without the hold that keeps it. A chat holds
// at most maxHeld bytes (0: any): past that its oldest holds go, this one last of all (a
// delivery's files are its newest; what an agent streamed out and never named makes room). It
// returns the blobs nothing refers to any more (the caller removes their files).
func (s *Store) HoldBlob(b *Blob, threadID string, expires, maxHeld int64) (orphans []string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var projectID string
	if err := tx.QueryRow(`SELECT project_id FROM threads WHERE id=?`, threadID).Scan(&projectID); errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO blobs(sha,mime,size,name,project_id,created) VALUES(?,?,?,?,?,?)`, b.SHA, b.Mime, b.Size, b.Name, b.ProjectID, now()); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`INSERT INTO blob_holds(sha,thread_id,project_id,expires) VALUES(?,?,?,?)
		ON CONFLICT(sha,thread_id) DO UPDATE SET expires=max(expires, excluded.expires)`, b.SHA, threadID, projectID, expires); err != nil {
		return nil, err
	}
	if maxHeld <= 0 {
		return nil, tx.Commit()
	}
	rows, err := tx.Query(`SELECT h.sha, b.size FROM blob_holds h JOIN blobs b ON b.sha=h.sha
		WHERE h.thread_id=? AND h.sha!=? ORDER BY h.expires DESC`, threadID, b.SHA)
	if err != nil {
		return nil, err
	}
	total, full := b.Size, false
	var drop []string
	for rows.Next() {
		var sha string
		var size int64
		if err := rows.Scan(&sha, &size); err != nil {
			rows.Close()
			return nil, err
		}
		if full = full || total+size > maxHeld; full { // (and every older one)
			drop = append(drop, sha)
			continue
		}
		total += size
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(drop) == 0 {
		return nil, tx.Commit()
	}
	for _, sha := range drop {
		if _, err := tx.Exec(`DELETE FROM blob_holds WHERE thread_id=? AND sha=?`, threadID, sha); err != nil {
			return nil, err
		}
	}
	if orphans, err = collectOrphans(tx, nil); err != nil {
		return nil, err
	}
	return orphans, tx.Commit()
}

// HeldBy tells whether the chat holds the blob (its runner streamed it out, and no call has
// used the hold up or let it expire).
func (s *Store) HeldBy(threadID, sha string) bool {
	var one int
	return s.db.QueryRow(`SELECT 1 FROM blob_holds WHERE thread_id=? AND sha=?`, threadID, sha).Scan(&one) == nil
}

// RenewHold moves a chat's hold on a blob to expires (unix ms) for the call that names it now:
// false if the chat holds no such blob (never streamed out, used up, or swept). The call's
// reference is then written well within the hold.
func (s *Store) RenewHold(threadID, sha string, expires int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`UPDATE blob_holds SET expires=max(expires, ?) WHERE thread_id=? AND sha=?`, expires, threadID, sha)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n == 1
}

// HeldInProject tells whether a chat of the project holds the blob.
func (s *Store) HeldInProject(projectID, sha string) bool {
	var one int
	return s.db.QueryRow(`SELECT 1 FROM blob_holds WHERE project_id=? AND sha=? LIMIT 1`, projectID, sha).Scan(&one) == nil
}

// ReleaseHold drops a chat's hold on a blob once what refers to it is written. It returns the
// blob if nothing else keeps it (the caller removes its file).
func (s *Store) ReleaseHold(threadID, sha string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM blob_holds WHERE thread_id=? AND sha=?`, threadID, sha); err != nil {
		return nil, err
	}
	orphans, err := collectOrphans(tx, nil)
	if err != nil {
		return nil, err
	}
	return orphans, tx.Commit()
}

// SweepHolds drops the holds that expired before at (unix ms) and returns the blobs nothing
// refers to any more (the caller removes their files).
func (s *Store) SweepHolds(at int64) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM blob_holds WHERE expires<?`, at); err != nil {
		return nil, err
	}
	orphans, err := collectOrphans(tx, nil)
	if err != nil {
		return nil, err
	}
	return orphans, tx.Commit()
}

// ErrVideoKind: a video artifact's versions are written by its agent's delivery alone
// (PutVideoVersion), never as a page. It is a conflict (409) that reads as itself, not as a
// version conflict.
var ErrVideoKind error = videoKindError{}

type videoKindError struct{}

func (videoKindError) Error() string        { return "a video is changed with switchboard_video deliver" }
func (videoKindError) Is(target error) bool { return target == ErrConflict }
