package store

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"math"
	"strings"
)

// The memory search index: every memory file as heading-sized chunks in an FTS5 table
// (BM25, stemmed), and optional embedding vectors keyed by chunk content hash and model, so
// unchanged text is never embedded twice and switching models starts fresh. The markdown
// files in git stay the source of truth; this is rebuilt from them at will.

type MemoryChunk struct {
	ID      int64
	Path    string
	Line    int
	Heading string
	Body    string
	Hash    string
	Rank    float64 // BM25 (lower is better) when from a text search
}

func (s *Store) Setting(key string) string {
	var v string
	_ = s.db.QueryRow(`SELECT value FROM settings WHERE key=?`, key).Scan(&v)
	return v
}

// SettingErr is Setting telling a setting that isn't there ("", nil) from the store failing.
func (s *Store) SettingErr(key string) (string, error) {
	var v string
	err := s.db.QueryRow(`SELECT value FROM settings WHERE key=?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// SettingKeys lists the settings whose keys match a GLOB pattern ("warm:local:*").
func (s *Store) SettingKeys(glob string) ([]string, error) {
	rows, err := s.db.Query(`SELECT key FROM settings WHERE key GLOB ? ORDER BY key`, glob)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// DeleteSettings removes the settings whose keys match a GLOB pattern.
func (s *Store) DeleteSettings(glob string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`DELETE FROM settings WHERE key GLOB ?`, glob)
	return err
}

func (s *Store) SetSetting(key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

// ReplaceMemoryChunks re-indexes one memory file ("" path: the whole project).
func (s *Store) ReplaceMemoryChunks(projectID, path string, chunks []MemoryChunk) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if path == "" {
		_, err = tx.Exec(`DELETE FROM memory_fts WHERE project_id=?`, projectID)
	} else {
		_, err = tx.Exec(`DELETE FROM memory_fts WHERE project_id=? AND path=?`, projectID, path)
	}
	if err != nil {
		return err
	}
	for _, c := range chunks {
		if _, err := tx.Exec(`INSERT INTO memory_fts(project_id,path,line,hash,heading,body) VALUES(?,?,?,?,?,?)`,
			projectID, c.Path, c.Line, c.Hash, c.Heading, c.Body); err != nil {
			return err
		}
	}
	// vectors of text no project has anymore
	if _, err := tx.Exec(`DELETE FROM memory_vectors WHERE hash NOT IN (SELECT hash FROM memory_fts)`); err != nil {
		return err
	}
	return tx.Commit()
}

func scanChunks(rows *sql.Rows, withRank bool) ([]MemoryChunk, error) {
	defer rows.Close()
	var out []MemoryChunk
	for rows.Next() {
		var c MemoryChunk
		dst := []any{&c.ID, &c.Path, &c.Line, &c.Heading, &c.Body, &c.Hash}
		if withRank {
			dst = append(dst, &c.Rank)
		}
		if err := rows.Scan(dst...); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// SearchMemoryText runs an FTS5 query over a project's memory, best (BM25) first.
func (s *Store) SearchMemoryText(ctx context.Context, projectID, match string, limit int) ([]MemoryChunk, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT rowid, path, line, heading, body, hash, bm25(memory_fts, 0, 0, 0, 0, 2.0, 1.0) AS r
		FROM memory_fts WHERE memory_fts MATCH ? AND project_id=? ORDER BY r LIMIT ?`, match, projectID, limit)
	if err != nil {
		return nil, err
	}
	return scanChunks(rows, true)
}

// MemoryChunksOf is every chunk of a project's memory (what recall scores).
func (s *Store) MemoryChunksOf(projectID string) ([]MemoryChunk, error) {
	rows, err := s.db.Query(`SELECT rowid, path, line, heading, body, hash FROM memory_fts WHERE project_id=?`, projectID)
	if err != nil {
		return nil, err
	}
	return scanChunks(rows, false)
}

// MemoryChunksByID loads the given chunks of a project.
func (s *Store) MemoryChunksByID(projectID string, ids []int64) (map[int64]MemoryChunk, error) {
	out := map[int64]MemoryChunk{}
	if len(ids) == 0 {
		return out, nil
	}
	args := []any{projectID}
	marks := make([]string, len(ids))
	for i, id := range ids {
		marks[i] = "?"
		args = append(args, id)
	}
	rows, err := s.db.Query(`SELECT rowid, path, line, heading, body, hash FROM memory_fts WHERE project_id=? AND rowid IN (`+strings.Join(marks, ",")+`)`, args...)
	if err != nil {
		return nil, err
	}
	cs, err := scanChunks(rows, false)
	for _, c := range cs {
		out[c.ID] = c
	}
	return out, err
}

// DropMemoryVectors deletes vectors: of one model, or of every model but keep.
func (s *Store) DropMemoryVectors(model, keep string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var err error
	if model != "" {
		_, err = s.db.Exec(`DELETE FROM memory_vectors WHERE model=?`, model)
	} else {
		_, err = s.db.Exec(`DELETE FROM memory_vectors WHERE model!=?`, keep)
	}
	return err
}

// MemoryVectors returns the vectors a model has for a project's chunks, by chunk id.
func (s *Store) MemoryVectors(projectID, model string) (map[int64][]float32, error) {
	rows, err := s.db.Query(`SELECT f.rowid, v.vec FROM memory_fts f JOIN memory_vectors v ON v.hash = f.hash AND v.model = ?
		WHERE f.project_id = ?`, model, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][]float32{}
	for rows.Next() {
		var id int64
		var b []byte
		if err := rows.Scan(&id, &b); err != nil {
			return nil, err
		}
		out[id] = decodeVec(b)
	}
	return out, rows.Err()
}

// ChunksWithoutVector lists chunks (any project) the model hasn't embedded yet.
func (s *Store) ChunksWithoutVector(model string, limit int) ([]MemoryChunk, error) {
	rows, err := s.db.Query(`SELECT MIN(rowid), path, line, heading, body, hash FROM memory_fts
		WHERE hash NOT IN (SELECT hash FROM memory_vectors WHERE model=?) GROUP BY hash LIMIT ?`, model, limit)
	if err != nil {
		return nil, err
	}
	return scanChunks(rows, false)
}

func (s *Store) PutMemoryVector(hash, model string, vec []float32) error {
	if len(vec) == 0 {
		return errors.New("empty vector")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO memory_vectors(hash,model,vec) VALUES(?,?,?) ON CONFLICT(hash, model) DO UPDATE SET vec=excluded.vec`, hash, model, encodeVec(vec))
	return err
}

// MemoryIndexCounts reports chunks indexed and chunks with a vector for model.
func (s *Store) MemoryIndexCounts(model string) (chunks, embedded int, err error) {
	if err = s.db.QueryRow(`SELECT COUNT(DISTINCT hash) FROM memory_fts`).Scan(&chunks); err != nil {
		return
	}
	err = s.db.QueryRow(`SELECT COUNT(*) FROM memory_vectors WHERE model=?`, model).Scan(&embedded)
	return
}

func encodeVec(v []float32) []byte {
	b := make([]byte, 4*len(v))
	for i, f := range v {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(f))
	}
	return b
}

func decodeVec(b []byte) []float32 {
	v := make([]float32, len(b)/4)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return v
}
