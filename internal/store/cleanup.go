package store

import (
	"regexp"
	"strings"
)

// Deleting chats and projects: everything stored about them goes, in one transaction. Usage
// rows stay (they're what was spent). Blobs are returned for the engine to remove from disk
// once nothing else refers to them.

var shaRefRe = regexp.MustCompile(`[0-9a-f]{64}`)

// DeleteThreads removes chats and all they own: transcript, mail, todos, grants, inbox
// items, artifacts, uploads. It returns the blobs they referred to (attachments and images
// in their transcripts, artifacts and uploads) that nothing left refers to (the caller
// removes their files).
func (s *Store) DeleteThreads(ids []string) (orphanBlobs []string, err error) {
	if len(ids) == 0 {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	in, args := inList(ids)
	// blobs these chats refer to (in their transcripts and artifacts), checked again after
	// they're gone
	candidates := map[string]bool{}
	for _, q := range []string{
		`SELECT payload FROM events WHERE thread_id IN ` + in + ` AND payload LIKE '%sha%'`,
		`SELECT content FROM artifact_versions WHERE artifact_id IN (SELECT id FROM artifacts WHERE thread_id IN ` + in + `)`,
	} {
		rows, err := tx.Query(q, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var p string
			if rows.Scan(&p) == nil {
				for _, sha := range shaRefRe.FindAllString(p, -1) {
					candidates[sha] = true
				}
			}
		}
		rows.Close()
	}
	uploaded, err := forgetUploads(tx, ids) // files sent or about to be (none in a transcript yet)
	if err != nil {
		return nil, err
	}
	for _, sha := range uploaded {
		candidates[sha] = true
	}
	for _, q := range []string{
		`DELETE FROM review_replies WHERE thread_id IN ` + in, // (review.go)
		`DELETE FROM review_comments WHERE thread_id IN ` + in,
		`DELETE FROM events WHERE thread_id IN ` + in,
		`DELETE FROM mailbox WHERE thread_id IN ` + in,
		`DELETE FROM todos WHERE thread_id IN ` + in,
		`DELETE FROM grants WHERE thread_id IN ` + in,
		`DELETE FROM inbox WHERE thread_id IN ` + in,
		`DELETE FROM mcp_calls WHERE thread_id IN ` + in,      // (the call log follows its chat)
		`DELETE FROM pull_requests WHERE thread_id IN ` + in,  // (pulls.go: the request itself stays on its host)
		`DELETE FROM pending_spawns WHERE thread_id IN ` + in, // (pending.go)
		`DELETE FROM timers WHERE thread_id IN ` + in,         // (timers.go)
		`DELETE FROM artifact_versions WHERE artifact_id IN (SELECT id FROM artifacts WHERE thread_id IN ` + in + `)`,
		`DELETE FROM artifacts WHERE thread_id IN ` + in,
		`DELETE FROM threads WHERE id IN ` + in,
	} {
		if _, err := tx.Exec(q, args...); err != nil {
			return nil, err
		}
	}
	for _, id := range ids {
		if _, err := tx.Exec(`DELETE FROM settings WHERE key IN (?,?,?,?,?) OR key LIKE ? OR key LIKE ?`, "fresh:"+id, "lean:"+id, "memory_tidy_run:"+id, "clearing:"+id, "refreshing:"+id, "tip:"+id+"/%", "pin:"+id+"/%"); err != nil {
			return nil, err
		}
	}
	shas := make([]string, 0, len(candidates))
	for sha := range candidates {
		shas = append(shas, sha)
	}
	if orphanBlobs, err = unreferencedBlobs(tx, shas); err != nil {
		return nil, err
	}
	return orphanBlobs, tx.Commit()
}

// DeleteProject removes a project and everything in it (its chats with DeleteThreads
// first). It returns the project's blobs (the caller removes their files).
func (s *Store) DeleteProject(id string) (blobs []string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT sha FROM blobs WHERE project_id=?`, id)
	if err != nil {
		return nil, err
	}
	var owned []string
	for rows.Next() {
		var sha string
		if rows.Scan(&sha) == nil {
			owned = append(owned, sha)
		}
	}
	rows.Close()
	// a file is stored once, under the project that sent it first: one other projects use
	// stays (no longer owned by any)
	for _, sha := range owned {
		var one int
		if tx.QueryRow(`SELECT 1 FROM events WHERE project_id!=? AND payload LIKE ? LIMIT 1`, id, "%"+sha+"%").Scan(&one) == nil ||
			tx.QueryRow(`SELECT 1 FROM uploads u JOIN threads t ON t.id=u.thread_id WHERE t.project_id!=? AND u.sha=? LIMIT 1`, id, sha).Scan(&one) == nil ||
			tx.QueryRow(`SELECT 1 FROM artifact_versions v JOIN artifacts a ON a.id=v.artifact_id WHERE a.project_id!=? AND v.content LIKE ? LIMIT 1`, id, "%"+sha+"%").Scan(&one) == nil ||
			// a message waiting in another project's chat, or a question there
			tx.QueryRow(`SELECT 1 FROM mailbox m JOIN threads t ON t.id=m.thread_id WHERE t.project_id!=? AND (m.body LIKE ? OR m.attachments LIKE ?) LIMIT 1`, id, "%"+sha+"%", "%"+sha+"%").Scan(&one) == nil ||
			tx.QueryRow(`SELECT 1 FROM inbox WHERE project_id!=? AND body LIKE ? LIMIT 1`, id, "%"+sha+"%").Scan(&one) == nil {
			if _, err := tx.Exec(`UPDATE blobs SET project_id='' WHERE sha=?`, sha); err != nil {
				return nil, err
			}
			continue
		}
		blobs = append(blobs, sha)
	}
	for _, q := range []string{
		// chats made after the caller listed them (whose own rows DeleteThreads didn't see)
		`DELETE FROM mailbox WHERE thread_id IN (SELECT id FROM threads WHERE project_id=?)`,
		`DELETE FROM uploads WHERE thread_id IN (SELECT id FROM threads WHERE project_id=?)`,
		`DELETE FROM todos WHERE thread_id IN (SELECT id FROM threads WHERE project_id=?)`,
		`DELETE FROM review_replies WHERE thread_id IN (SELECT id FROM threads WHERE project_id=?)`,
		`DELETE FROM review_comments WHERE thread_id IN (SELECT id FROM threads WHERE project_id=?)`,
		`DELETE FROM grants WHERE thread_id IN (SELECT id FROM threads WHERE project_id=?)`,
		`DELETE FROM threads WHERE project_id=?`,
		`DELETE FROM events WHERE project_id=?`,
		`DELETE FROM inbox WHERE project_id=?`,
		`DELETE FROM artifact_versions WHERE artifact_id IN (SELECT id FROM artifacts WHERE project_id=?)`,
		`DELETE FROM artifacts WHERE project_id=?`,
		`DELETE FROM blobs WHERE project_id=?`,
		`DELETE FROM secrets WHERE project_id=?`,
		`DELETE FROM mcp_calls WHERE project_id=?`, // connected tools (mcp.go), with its own servers
		`DELETE FROM pull_requests WHERE project_id=?`,
		`DELETE FROM pending_spawns WHERE project_id=?`,
		`DELETE FROM mcp_project_servers WHERE project_id=?1 OR server_id IN (SELECT id FROM mcp_servers WHERE project_id=?1)`,
		`DELETE FROM mcp_tool_policy WHERE project_id=?1 OR server_id IN (SELECT id FROM mcp_servers WHERE project_id=?1)`,
		`DELETE FROM mcp_servers WHERE project_id=?`,
		`DELETE FROM schedules WHERE project_id=?`,
		`DELETE FROM automation_runs WHERE project_id=?`,
		`DELETE FROM memory_fts WHERE project_id=?`,
		// its memory tidy's settings and state (core/memtidy.go)
		`DELETE FROM settings WHERE key IN ('memory_tidy:' || ?1, 'memory_tidy_schedule:' || ?1, 'memory_tidy_model:' || ?1)`,
		`DELETE FROM settings WHERE substr(key, 1, length('base:' || ? || '/')) = 'base:' || ?1 || '/'`, // (its base's recorded tips)
		`DELETE FROM projects WHERE id=?`,
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return nil, err
		}
	}
	// embeddings no project's memory uses any more
	if _, err := tx.Exec(`DELETE FROM memory_vectors WHERE hash NOT IN (SELECT hash FROM memory_fts)`); err != nil {
		return nil, err
	}
	return blobs, tx.Commit()
}

func inList(ids []string) (string, []any) {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return "(" + strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",") + ")", args
}
