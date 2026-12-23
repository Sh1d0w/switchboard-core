package store

import (
	"database/sql"
	"encoding/json"
	"errors"
)

// PlanWindow is one window of a Claude plan's limits.
type PlanWindow struct {
	Key         string  `json:"key"`          // "5h" or "7d"
	UsedPercent float64 `json:"used_percent"` // 0 to 100
	ResetsAt    int64   `json:"resets_at"`    // unix ms
	Length      int64   `json:"length"`       // ms
	// Limited: Anthropic refused the last request because this window is used up
	Limited bool `json:"limited,omitempty"`
}

// PlanReading is a Claude subscription's limits as Anthropic last reported them, with the
// windows it named (some plans have no 5-hour one). ReadAt 0: nothing reported yet; windows
// read at different times have the oldest's.
type PlanReading struct {
	ReadAt  int64        `json:"read_at"` // unix ms
	Windows []PlanWindow `json:"windows"`
}

// SetPlanReading keeps a provider's newest reading. merge changes only the windows r has. A
// reading made with a key replaced since (keySet: the Provider.KeySet it was made with) or
// older than the one kept is dropped.
func (s *Store) SetPlanReading(id string, keySet int64, r PlanReading, merge bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var was string
	err := s.db.QueryRow(`SELECT plan_limits FROM providers WHERE id=? AND key_set=?`, id, keySet).Scan(&was)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	old := planReading(was)
	if old.ReadAt > r.ReadAt {
		return nil
	}
	if merge {
		for _, w := range old.Windows {
			if !r.has(w.Key) {
				r.Windows, r.ReadAt = append(r.Windows, w), old.ReadAt
			}
		}
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE providers SET plan_limits=? WHERE id=?`, string(b), id)
	return err
}

func (r PlanReading) has(key string) bool {
	for _, w := range r.Windows {
		if w.Key == key {
			return true
		}
	}
	return false
}

func planReading(s string) (r PlanReading) {
	_ = json.Unmarshal([]byte(s), &r) // (none, or not one: no reading)
	return r
}

// AccountPlan is a provider that runs on a plan, with its latest limits.
type AccountPlan struct {
	ProviderID string `json:"provider_id"`
	Name       string `json:"name"`
	PlanReading
}

// Plans are the providers of a kind with their latest readings, oldest first (no key is read).
func (s *Store) Plans(kind string) ([]AccountPlan, error) {
	rows, err := s.db.Query(`SELECT id, name, plan_limits FROM providers WHERE kind=? ORDER BY created`, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AccountPlan
	for rows.Next() {
		var p AccountPlan
		var limits string
		if err := rows.Scan(&p.ProviderID, &p.Name, &limits); err != nil {
			return nil, err
		}
		p.PlanReading = planReading(limits)
		if p.Windows == nil {
			p.Windows = []PlanWindow{}
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
