package store

// Consult agents (core/consult.go): what the store keeps of one ending.

const endConsultSQL = `UPDATE threads SET consult='ended', archived=1, disk='freed', done_by=?, status=?, updated=? WHERE id=?`

// EndConsult records a consult agent as ended: its state "ended", archived, marked done by the
// chat that asked it with its disk freed (it had none of its own: it ran in that chat's
// container), and status. Once ended, nothing reopens it.
func (s *Store) EndConsult(id, by, status string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(endConsultSQL, by, status, now(), id)
	return err
}

// MoveArtifacts gives the artifacts a chat made to another chat (a consult agent's go to the
// chat that asked it when it ends). It returns the ones moved.
func (s *Store) MoveArtifacts(from, to string) ([]Artifact, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT id,project_id,thread_id,kind,title,version,created,updated FROM artifacts WHERE thread_id=? ORDER BY created`, from)
	if err != nil {
		return nil, err
	}
	var out []Artifact
	for rows.Next() {
		var a Artifact
		if err := rows.Scan(&a.ID, &a.ProjectID, &a.ThreadID, &a.Kind, &a.Title, &a.Version, &a.Created, &a.Updated); err != nil {
			rows.Close()
			return nil, err
		}
		a.ThreadID = to
		out = append(out, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, nil
	}
	_, err = s.db.Exec(`UPDATE artifacts SET thread_id=? WHERE thread_id=?`, to, from)
	return out, err
}
