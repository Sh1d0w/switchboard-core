package store

import "strings"

// Deleting chats and projects: everything stored about them goes, in one transaction. Usage
// rows stay (they're what was spent). Blobs are returned for the engine to remove from disk
// once nothing else refers to them.

// DeleteThreads removes chats and all they own: transcript, mail, todos, grants, inbox
// items, artifacts, uploads (chunked ones too: their part files are the caller's), held
// blobs. It returns the blobs they referred to (attachments and images in their
// transcripts, artifacts and uploads) that nothing left refers to (the caller removes their
// files).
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
	// (the blobs their rows referred to are queued as the rows go, and checked at the end)
	if _, err := tx.Exec(`DELETE FROM uploads WHERE thread_id IN `+in, args...); err != nil {
		return nil, err
	}
	for _, q := range []string{
		`DELETE FROM pending_uploads WHERE thread_id IN ` + in, // (bigfiles.go: their part files are the caller's)
		`DELETE FROM blob_holds WHERE thread_id IN ` + in,
		`DELETE FROM review_replies WHERE thread_id IN ` + in, // (review.go)
		`DELETE FROM review_comments WHERE thread_id IN ` + in,
		`DELETE FROM events WHERE thread_id IN ` + in,
		`DELETE FROM mailbox WHERE thread_id IN ` + in,
		`DELETE FROM todos WHERE thread_id IN ` + in,
		`DELETE FROM todo_links WHERE thread_id IN ` + in, // (todolinks.go)
		`DELETE FROM todo_facts WHERE thread_id IN ` + in,
		`DELETE FROM grants WHERE thread_id IN ` + in,
		`DELETE FROM grant_mail WHERE thread_id IN ` + in,
		`DELETE FROM grant_base WHERE thread_id IN ` + in,
		`DELETE FROM usage_models WHERE thread_id IN ` + in, // (FoldUsage; what was spent stays)
		`DELETE FROM net_grants WHERE thread_id IN ` + in,   // the chat's network leave ends with it (netgrant.go)
		`DELETE FROM inbox WHERE thread_id IN ` + in,
		`DELETE FROM net_log WHERE thread_id IN ` + in, // (netlog.go)
		`DELETE FROM net_batch WHERE thread_id IN ` + in,
		`DELETE FROM mcp_calls WHERE thread_id IN ` + in,              // (the call log follows its chat)
		`DELETE FROM pull_requests WHERE thread_id IN ` + in,          // (pulls.go: the request itself stays on its host)
		`DELETE FROM pending_spawns WHERE thread_id IN ` + in,         // (pending.go)
		`DELETE FROM open_mentions WHERE thread_id IN ` + in,          // (mentions.go)
		`DELETE FROM timers WHERE thread_id IN ` + in,                 // (timers.go)
		`DELETE FROM work_seen WHERE thread_id IN ` + in,              // (work.go)
		`DELETE FROM build_attempts WHERE thread_id IN ` + in,         // (buildattempts.go: its starts' build logs go with it)
		`UPDATE feed_items SET thread_id='' WHERE thread_id IN ` + in, // (feed.go: a posted item outlives its chat)
		`DELETE FROM artifact_versions WHERE artifact_id IN (SELECT id FROM artifacts WHERE thread_id IN ` + in + `)`,
		`DELETE FROM artifacts WHERE thread_id IN ` + in,
		`DELETE FROM threads WHERE id IN ` + in,
	} {
		if _, err := tx.Exec(q, args...); err != nil {
			return nil, err
		}
	}
	if err := opForgetChats(tx, in, args); err != nil { // (what Operator read of them: operator.go)
		return nil, err
	}
	for _, id := range ids {
		if _, err := tx.Exec(`DELETE FROM settings WHERE key IN (?,?,?,?,?,?) OR key LIKE ? OR key LIKE ?`, "fresh:"+id, "lean:"+id, "memory_tidy_run:"+id, "clearing:"+id, "refreshing:"+id, "skill_tools:"+id, "tip:"+id+"/%", "pin:"+id+"/%"); err != nil {
			return nil, err
		}
	}
	if orphanBlobs, err = collectOrphans(tx, nil); err != nil {
		return nil, err
	}
	return orphanBlobs, tx.Commit()
}

// DeleteProject removes a project and everything in it (its chats with DeleteThreads
// first). It returns the project's blobs (the caller removes their files).
func (s *Store) DeleteProject(id string) (blobs []string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.credentialsChanged() // (its secrets, registry logins and connected tools go with it)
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
	for _, q := range []string{
		// chats made after the caller listed them (whose own rows DeleteThreads didn't see)
		`DELETE FROM mailbox WHERE thread_id IN (SELECT id FROM threads WHERE project_id=?)`,
		`DELETE FROM uploads WHERE thread_id IN (SELECT id FROM threads WHERE project_id=?)`,
		`DELETE FROM pending_uploads WHERE thread_id IN (SELECT id FROM threads WHERE project_id=?)`,
		`DELETE FROM blob_holds WHERE project_id=?`,
		`DELETE FROM todos WHERE thread_id IN (SELECT id FROM threads WHERE project_id=?)`,
		`DELETE FROM todo_links WHERE thread_id IN (SELECT id FROM threads WHERE project_id=?)`,
		`DELETE FROM todo_facts WHERE thread_id IN (SELECT id FROM threads WHERE project_id=?)`,
		`DELETE FROM review_replies WHERE thread_id IN (SELECT id FROM threads WHERE project_id=?)`,
		`DELETE FROM review_comments WHERE thread_id IN (SELECT id FROM threads WHERE project_id=?)`,
		`DELETE FROM grants WHERE thread_id IN (SELECT id FROM threads WHERE project_id=?)`,
		`DELETE FROM grant_mail WHERE thread_id IN (SELECT id FROM threads WHERE project_id=?)`,
		`DELETE FROM grant_base WHERE thread_id IN (SELECT id FROM threads WHERE project_id=?)`,
		`DELETE FROM usage_models WHERE thread_id IN (SELECT id FROM threads WHERE project_id=?)`,
		`DELETE FROM net_grants WHERE thread_id IN (SELECT id FROM threads WHERE project_id=?)`, // (netgrant.go; the audit log stays)
		`DELETE FROM threads WHERE project_id=?`,
		`DELETE FROM events WHERE project_id=?`,
		`DELETE FROM inbox WHERE project_id=?`,
		`DELETE FROM artifact_versions WHERE artifact_id IN (SELECT id FROM artifacts WHERE project_id=?)`,
		`DELETE FROM artifacts WHERE project_id=?`,
		`DELETE FROM secrets WHERE project_id=?`,
		`DELETE FROM mcp_calls WHERE project_id=?`, // connected tools (mcp.go), with its own servers
		`DELETE FROM net_log WHERE project_id=?`,   // (netlog.go)
		`DELETE FROM net_batch WHERE project_id=?`,
		`DELETE FROM pull_requests WHERE project_id=?`,
		`DELETE FROM pending_spawns WHERE project_id=?`,
		`DELETE FROM feed_items WHERE project_id=?`,
		`DELETE FROM work_seen WHERE project_id=?`,
		`DELETE FROM net_grant_log WHERE project_id=?`, // its network decisions' audit goes with it (netgrant.go)
		`DELETE FROM mcp_project_servers WHERE project_id=?1 OR server_id IN (SELECT id FROM mcp_servers WHERE project_id=?1)`,
		`DELETE FROM mcp_tool_policy WHERE project_id=?1 OR server_id IN (SELECT id FROM mcp_servers WHERE project_id=?1)`,
		`DELETE FROM mcp_servers WHERE project_id=?`,
		`DELETE FROM schedules WHERE project_id=?`,
		`DELETE FROM automation_runs WHERE project_id=?`,
		`DELETE FROM memory_fts WHERE project_id=?`,
		`DELETE FROM build_attempts WHERE project_id=?`, // (buildattempts.go)
		// its memory tidy's settings and state (core/memtidy.go)
		`DELETE FROM settings WHERE key IN ('memory_tidy:' || ?1, 'memory_tidy_schedule:' || ?1, 'memory_tidy_model:' || ?1)`,
		`DELETE FROM settings WHERE key = 'registry_gen:' || ?`,                                         // (its registry logins' generation: registry.go)
		`DELETE FROM settings WHERE substr(key, 1, length('base:' || ? || '/')) = 'base:' || ?1 || '/'`, // (its base's recorded tips)
		`DELETE FROM projects WHERE id=?`,
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return nil, err
		}
	}
	if err := opForgetProject(tx, id); err != nil { // (its Operator conversations, and what others read of it: operator.go)
		return nil, err
	}
	// embeddings no project's memory uses any more
	if _, err := tx.Exec(`DELETE FROM memory_vectors WHERE hash NOT IN (SELECT hash FROM memory_fts)`); err != nil {
		return nil, err
	}
	// its files, and those its rows referred to, go unless something left refers to them; a
	// file is stored once, under the project that sent it first: one other projects use stays
	// (no longer owned by any)
	if blobs, err = collectOrphans(tx, owned); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE blobs SET project_id='' WHERE project_id=?`, id); err != nil {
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
