package store

import (
	"database/sql"
	"encoding/json"
	"errors"
)

// ChatGPTPlanKind is the provider kind of the user's ChatGPT plan (core/chatgptplan.go). A
// server has one at most (the index providers_one_chatgpt_plan).
const ChatGPTPlanKind = "chatgpt-plan"

// ChatGPTPlanID is always its id: chats and projects set to its models find them again
// once the user disconnected and signed in again.
const ChatGPTPlanID = "pv_c4a7000001"

// GrokPlanKind and GrokPlanID are the same for the user's Grok plan (core/grokplan.go).
const (
	GrokPlanKind = "grok-plan"
	GrokPlanID   = "pv_960c000001"
)

// PlanStatus is what the apps show of a connected plan.
type PlanStatus struct {
	Account     string `json:"account"`
	State       string `json:"state"` // ok, limit (the vendor refused the last request for one) or reconnect
	Detail      string `json:"state_detail"`
	LastLimitAt int64  `json:"last_limit_at"` // ms; 0: none since it was connected
	Consent     bool   `json:"consent"`       // chats may use it
	Automations bool   `json:"automations"`   // automations may too
	UsageURL    string `json:"usage_url"`
}

// PlanTokens are a ChatGPT sign-in's tokens. The access token is the provider's key; the rest
// is sealed in providers.credential, which only the refresher and a disconnect read.
type PlanTokens struct {
	Access  string `json:"-"`
	Refresh string `json:"refresh"`
	Expires int64  `json:"expires"` // the access token's end (unix ms)
	// EarliestRefresh: OpenAI refuses a renewal before it (unix ms; 0: it didn't say)
	EarliestRefresh int64 `json:"earliest_refresh"`
}

// PlanTokens reads a provider's sign-in; an empty Access or Refresh means it has none.
func (s *Store) PlanTokens(id string) (t PlanTokens, err error) {
	var access, cred string
	err = s.db.QueryRow(`SELECT api_key, credential FROM providers WHERE id=? AND kind=?`, id, ChatGPTPlanKind).Scan(&access, &cred)
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNotFound
	}
	if err != nil {
		return t, err
	}
	if cred, err = s.unseal("providers.credential", cred); err != nil {
		return t, err
	}
	if cred != "" {
		if err := json.Unmarshal([]byte(cred), &t); err != nil {
			return t, errors.New("the ChatGPT sign-in stored here can't be read")
		}
	}
	t.Access, err = s.unseal("providers.api_key", access)
	return t, err
}

// SetPlanTokens saves a sign-in's tokens in one write, so a renewed refresh token is never kept
// without its access token. signIn: a new sign-in, not a renewal of one.
func (s *Store) SetPlanTokens(id string, t PlanTokens, signIn bool) error {
	b, err := json.Marshal(t)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.credentialsChanged()
	q := `UPDATE providers SET api_key=?, credential=? WHERE id=? AND kind=?`
	args := []any{s.seal("providers.api_key", t.Access), s.seal("providers.credential", string(b)), id, ChatGPTPlanKind}
	if signIn {
		q = `UPDATE providers SET api_key=?, credential=?, key_set=? WHERE id=? AND kind=?`
		args = []any{args[0], args[1], now(), id, ChatGPTPlanKind}
	}
	return s.updateProvider(q, args...)
}

// dropPlanTokens takes the ChatGPT sign-in and the Grok plan's key out of a copy of the database
// (a backup's): OpenAI wants its tokens kept on the user's own server, and a restored refresh
// token or key could still spend the plan.
func dropPlanTokens(path string) error {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=secure_delete(on)")
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	r, err := db.Exec(`UPDATE providers SET api_key='', credential='' WHERE kind IN (?,?) AND (api_key!='' OR credential!='')`, ChatGPTPlanKind, GrokPlanKind)
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return nil
	}
	_, err = db.Exec(`VACUUM`) // (nothing of them in a free page either)
	return err
}
