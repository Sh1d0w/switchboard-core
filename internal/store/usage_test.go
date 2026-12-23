package store

import (
	"math"
	"path/filepath"
	"slices"
	"testing"
)

// Usage recorded before costs were is priced once, at the model's prices, when the store
// next opens; later rows keep the cost they were recorded with.
func TestOldUsageIsPricedOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO models(id,provider_id,name,caps) VALUES('pv/m','pv','m','{"price_in":3,"price_out":15}')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO usage(project_id,thread_id,model_id,input,output,cached,ts) VALUES('p','t','pv/m',1000000,100000,0,1)`); err != nil {
		t.Fatal(err)
	}
	s.db.Exec(`DELETE FROM settings WHERE key='usage_backfilled'`) // as before this version
	s.Close()
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var cost float64
	if err := s.db.QueryRow(`SELECT cost FROM usage`).Scan(&cost); err != nil {
		t.Fatal(err)
	}
	if math.Abs(cost-4.5) > 1e-9 { // 1M in at $3 + 0.1M out at $15
		t.Fatalf("cost = %v, want 4.5", cost)
	}
}

// A row's tokens count everything the model read and wrote, cache reads and writes too: a
// Claude Code chat's prompt is almost all cache, so input plus output alone would hide it.
func TestUsageTokensCountTheCache(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for range 120 { // Claude Code through the subscription: 6 in, 58k read from cache, 1.8k written
		if err := s.AddUsage(Usage{ProjectID: "p", ThreadID: "t1", ModelID: "sub/claude-opus-5-5", Input: 6, Cached: 58000, CacheWrite: 1800, Output: 720}); err != nil {
			t.Fatal(err)
		}
	}
	for range 40 { // an API key's model, priced
		if err := s.AddUsage(Usage{ProjectID: "p", ThreadID: "t2", ModelID: "oa/gpt-5.2", Input: 3200, Cached: 9000, Output: 650, Cost: 0.0123}); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := s.UsageSince(0)
	if err != nil || len(rows) != 2 {
		t.Fatalf("usage = %+v, %v", rows, err)
	}
	sub, api := rows[0], rows[1] // (the most tokens first)
	if sub.ModelID != "sub/claude-opus-5-5" || sub.Tokens != 120*(6+58000+1800+720) || sub.Tokens != sub.Input+sub.CacheWrite+sub.Cached+sub.Output {
		t.Errorf("subscription row %+v", sub)
	}
	if api.ModelID != "oa/gpt-5.2" || api.Tokens != 40*(3200+9000+650) || api.Requests != 40 {
		t.Errorf("API key row %+v", api)
	}
}

// A chat keeps the models it used past the fold, so an export picked by one still has it; they
// go with the chat, and what was spent stays.
func TestFoldKeepsAChatsModels(t *testing.T) {
	s := testStore(t)
	p := &Project{Name: "p"}
	if err := s.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	th := &Thread{ProjectID: p.ID, Kind: "chat", ModelID: "a/new"}
	if err := s.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	if err := s.AddUsage(Usage{ProjectID: p.ID, ThreadID: th.ID, ModelID: "a/old", Input: 5}); err != nil {
		t.Fatal(err)
	}
	picked := func() int {
		t.Helper()
		cs, err := s.ExportChats(ExportFilter{To: math.MaxInt64, Models: []string{"a/old"}})
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range cs {
			if !slices.Equal(c.Models, []string{"a/new", "a/old"}) {
				t.Errorf("models %v", c.Models)
			}
		}
		return len(cs)
	}
	if n := picked(); n != 1 {
		t.Fatalf("%d chats before the fold", n)
	}
	if err := s.FoldUsage(Span{0, math.MaxInt64}); err != nil {
		t.Fatal(err)
	}
	if n := picked(); n != 1 {
		t.Errorf("%d chats after the fold, want 1", n)
	}
	if _, err := s.DeleteThreads([]string{th.ID}); err != nil {
		t.Fatal(err)
	}
	var models, days int
	if err := s.db.QueryRow(`SELECT (SELECT COUNT(*) FROM usage_models), (SELECT COUNT(*) FROM usage_daily)`).Scan(&models, &days); err != nil || models != 0 || days != 1 {
		t.Errorf("deleted: %d models, %d totals (%v)", models, days, err)
	}
}
