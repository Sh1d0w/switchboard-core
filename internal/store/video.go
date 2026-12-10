package store

import (
	"database/sql"
	"errors"
	"fmt"
)

// A video artifact (kind video, core/video.go): each version's content is a small manifest
// naming its blobs (the file, a review copy, a poster). Only an agent's delivery writes one,
// through PutVideoVersion; the page writes (CreateArtifact, UpdateArtifactPage) refuse the kind.

// VideoKind is the artifact kind of a delivered video.
const VideoKind = "video"

// VideoVersion is one delivery of a video.
type VideoVersion struct {
	ArtifactID string // "" makes a new artifact; else a video artifact of ProjectID
	ProjectID  string
	ThreadID   string // the chat that delivered it (a new artifact's chat)
	Title      string // "" keeps the title (a new artifact needs one)
	Author     string
	Content    string // the manifest, as the server checked it
	Size       int64  // the full-quality file's bytes: the artifact's size in lists
	// Files: the blobs the manifest names. Each must still be stored when the version is
	// written (a sweep or a delete may have taken one since the manifest was checked).
	Files []string
	// Held: the blobs the chat streamed out for this version: their holds go with the write
	Held []string
	// Retire rewrites an older version's manifest as retention keeps it (ok false: as it is)
	Retire func(content string) (string, bool)
}

// PutVideoVersion writes a video's next version (its first, with no ArtifactID), retires the
// older versions' manifests (Retire: their full-quality files go) and drops the holds the
// version used, in one transaction. It returns the artifact (with this version's content),
// whether it was made now, and the blobs nothing refers to any more (the caller removes
// their files).
func (s *Store) PutVideoVersion(v VideoVersion) (a *Artifact, created bool, orphans []string, err error) {
	if len(v.Content) > MaxArtifactSize {
		return nil, false, nil, errTooBig
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, false, nil, err
	}
	defer tx.Rollback()
	for _, sha := range v.Files {
		var one int
		if err := tx.QueryRow(`SELECT 1 FROM blobs WHERE sha=?`, sha).Scan(&one); errors.Is(err, sql.ErrNoRows) {
			return nil, false, nil, fmt.Errorf("file %.12s is no longer stored: send it again", sha)
		} else if err != nil {
			return nil, false, nil, err
		}
	}
	a = &Artifact{}
	ts := now()
	if v.ArtifactID == "" {
		if v.Title == "" {
			return nil, false, nil, fmt.Errorf("a new video needs a title")
		}
		created = true
		*a = Artifact{ID: NewID("ar_"), ProjectID: v.ProjectID, ThreadID: v.ThreadID, Kind: VideoKind, Title: v.Title, Version: 1, Created: ts, Updated: ts}
		if _, err := tx.Exec(`INSERT INTO artifacts(id,project_id,thread_id,kind,title,version,created,updated,size) VALUES(?,?,?,?,?,?,?,?,?)`,
			a.ID, a.ProjectID, a.ThreadID, a.Kind, a.Title, a.Version, a.Created, a.Updated, v.Size); err != nil {
			return nil, false, nil, err
		}
	} else {
		err := tx.QueryRow(`SELECT id,project_id,thread_id,kind,title,version,created,updated FROM artifacts WHERE id=?`, v.ArtifactID).
			Scan(&a.ID, &a.ProjectID, &a.ThreadID, &a.Kind, &a.Title, &a.Version, &a.Created, &a.Updated)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && a.ProjectID != v.ProjectID) {
			return nil, false, nil, fmt.Errorf("%w: no artifact %s in this project", ErrNotFound, v.ArtifactID)
		} else if err != nil {
			return nil, false, nil, err
		}
		if a.Kind != VideoKind {
			return nil, false, nil, fmt.Errorf("artifact %s is a %s, not a video: deliver without artifact to make a new one", a.ID, a.Kind)
		}
		a.Version++
		a.Updated = ts
		if v.Title != "" {
			a.Title = v.Title
		}
		if _, err := tx.Exec(`UPDATE artifacts SET version=?, updated=?, title=?, size=? WHERE id=?`, a.Version, a.Updated, a.Title, v.Size, a.ID); err != nil {
			return nil, false, nil, err
		}
	}
	if _, err := tx.Exec(`INSERT INTO artifact_versions(artifact_id,version,content,author,ts,canvas) VALUES(?,?,?,?,?,0)`, a.ID, a.Version, v.Content, v.Author, ts); err != nil {
		return nil, false, nil, err
	}
	if err := addRefs(tx, refArtifact, artifactOwner(a.ID, a.Version), blobTokens(v.Content)); err != nil {
		return nil, false, nil, err
	}
	if v.Retire != nil && a.Version > 1 {
		if err := retireVersions(tx, a.ID, a.Version, v.Retire); err != nil {
			return nil, false, nil, err
		}
	}
	for _, sha := range v.Held {
		if _, err := tx.Exec(`DELETE FROM blob_holds WHERE thread_id=? AND sha=?`, v.ThreadID, sha); err != nil {
			return nil, false, nil, err
		}
	}
	if orphans, err = collectOrphans(tx, nil); err != nil {
		return nil, false, nil, err
	}
	a.Content, a.Author, a.Size = v.Content, v.Author, v.Size
	return a, created, orphans, tx.Commit()
}

// retireVersions rewrites the versions before the newest one that retire changes (their
// references follow: what they no longer name is checked by collectOrphans).
func retireVersions(tx *sql.Tx, id string, newest int, retire func(string) (string, bool)) error {
	rows, err := tx.Query(`SELECT version, content FROM artifact_versions WHERE artifact_id=? AND version<?`, id, newest)
	if err != nil {
		return err
	}
	type change struct {
		version int
		content string
	}
	var changes []change
	for rows.Next() {
		var c change
		if err := rows.Scan(&c.version, &c.content); err != nil {
			rows.Close()
			return err
		}
		if out, ok := retire(c.content); ok {
			changes = append(changes, change{c.version, out})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, c := range changes {
		if _, err := tx.Exec(`UPDATE artifact_versions SET content=? WHERE artifact_id=? AND version=?`, c.content, id, c.version); err != nil {
			return err
		}
		if err := setRefs(tx, refArtifact, artifactOwner(id, c.version), c.content); err != nil {
			return err
		}
	}
	return nil
}

// VideoBlobInProject tells whether a version of one of the project's videos names the blob as
// its file, review copy, poster or captions: read from the manifest itself, not from the
// references alone (an agent's summary may quote any id).
func (s *Store) VideoBlobInProject(projectID, sha string) bool {
	if !ValidBlobSHA(sha) {
		return false
	}
	var one int
	return s.db.QueryRow(`SELECT 1 FROM blob_refs r
		JOIN artifacts a ON a.id = substr(r.owner, 1, instr(r.owner, '/') - 1)
		JOIN artifact_versions v ON v.artifact_id = a.id AND v.version = CAST(substr(r.owner, instr(r.owner, '/') + 1) AS INTEGER)
		WHERE r.sha=?1 AND r.src='a' AND a.kind='video' AND a.project_id=?2 AND json_valid(v.content) AND (
			json_extract(v.content, '$.file.sha')=?1 OR json_extract(v.content, '$.review.sha')=?1 OR json_extract(v.content, '$.poster.sha')=?1
			OR EXISTS(SELECT 1 FROM json_each(v.content, '$.captions') c WHERE json_extract(c.value, '$.sha')=?1))
		LIMIT 1`, sha, projectID).Scan(&one) == nil
}
