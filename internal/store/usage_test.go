package store

import (
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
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

// usageTree is a coordinator with an agent, whose consult is a grandchild, beside a chat of
// the same project and one of another.
func usageTree(t *testing.T, s *Store) (root, agent, consult, sibling, other *Thread) {
	t.Helper()
	mk := func(project, parent string) *Thread {
		th := &Thread{ProjectID: project, ParentID: parent, Kind: "agent"}
		if err := s.CreateThread(th); err != nil {
			t.Fatal(err)
		}
		return th
	}
	p, q := &Project{Name: "p"}, &Project{Name: "q"}
	for _, x := range []*Project{p, q} {
		if err := s.CreateProject(x); err != nil {
			t.Fatal(err)
		}
	}
	root = mk(p.ID, "")
	agent = mk(p.ID, root.ID)
	return root, agent, mk(p.ID, agent.ID), mk(p.ID, ""), mk(q.ID, "")
}

func chatUsage(t *testing.T, s *Store, id string) *ChatUsage {
	t.Helper()
	u, err := s.ChatUsage(id)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// A chat's use is its own and its agents' at any depth, per model, the same before and after
// its requests are folded, whether at once or a day at a time.
func TestChatUsageSumsTheTreeAcrossTheFold(t *testing.T) {
	s := testStore(t)
	root, agent, consult, sibling, other := usageTree(t, s)
	add := func(ts int64, th *Thread, model string, in, out, cached, written int64, cost float64) {
		t.Helper()
		if _, err := s.db.Exec(`INSERT INTO usage(project_id,thread_id,model_id,input,output,cached,cache_write,cost,ts) VALUES(?,?,?,?,?,?,?,?,?)`,
			th.ProjectID, th.ID, model, in, out, cached, written, cost, ts); err != nil {
			t.Fatal(err)
		}
	}
	// two days, folded one by one, and a third that stays
	for _, day := range []int64{0, 100, 200} {
		add(day+1, root, "a/big", 10, 1, 100, 5, 0.5)
		add(day+2, agent, "a/big", 20, 2, 200, 0, 0.25)
		add(day+3, agent, "b/mid", 30, 3, 0, 0, 0)
		add(day+4, consult, "c/small", 40, 4, 0, 0, 0.125)
		add(day+5, consult, "", 1, 0, 0, 0, 0)
		add(day+6, sibling, "a/big", 1000, 0, 0, 0, 1)
		add(day+7, other, "a/big", 1000, 0, 0, 0, 1)
	}
	want := &ChatUsage{Agents: 2, Models: []ModelUsage{
		{ModelID: "a/big", Input: 90, Output: 9, Cached: 900, CacheWrite: 15, Cost: 2.25, Requests: 6, Tokens: 1014, AgentsTokens: 666},
		{ModelID: "c/small", Input: 120, Output: 12, Cost: 0.375, Requests: 3, Tokens: 132, AgentsTokens: 132},
		{ModelID: "b/mid", Input: 90, Output: 9, Requests: 3, Tokens: 99, AgentsTokens: 99},
		{ModelID: "", Input: 3, Requests: 3, Tokens: 3, AgentsTokens: 3},
	}}
	check := func(when string) {
		t.Helper()
		if got := chatUsage(t, s, root.ID); !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n%+v\nwant\n%+v", when, got, want)
		}
	}
	check("live")
	for _, day := range []int64{0, 100, 200} {
		if err := s.FoldUsage(Span{day, day + 100}); err != nil {
			t.Fatal(err)
		}
		check(fmt.Sprintf("the day at %d folded", day))
	}
	// an agent's own summary is its part of the tree; a chat without requests has none
	if u := chatUsage(t, s, agent.ID); u.Agents != 1 || len(u.Models) != 4 || u.Models[0].Tokens != 666 || u.Models[0].AgentsTokens != 0 {
		t.Errorf("the agent's: %+v", u)
	}
	if u := chatUsage(t, s, "t_none"); u.Agents != 0 || u.Models == nil || len(u.Models) != 0 {
		t.Errorf("no such chat: %+v", u)
	}
	// an export names the models, not the request without one
	cs, err := s.ExportChats(ExportFilter{To: math.MaxInt64, Models: []string{"c/small"}})
	if err != nil || len(cs) != 1 || !slices.Equal(cs[0].Models, []string{"c/small"}) {
		t.Errorf("export: %+v %v", cs, err)
	}
	// a deleted agent leaves its parent's total, and takes its sums with it
	if _, err := s.DeleteThreads([]string{consult.ID}); err != nil {
		t.Fatal(err)
	}
	if u := chatUsage(t, s, root.ID); u.Agents != 1 || len(u.Models) != 2 {
		t.Errorf("after deleting the consult: %+v", u)
	}
	var left int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM usage_models WHERE thread_id=?`, consult.ID).Scan(&left); err != nil || left != 0 {
		t.Errorf("%d sums of a deleted chat kept (%v)", left, err)
	}
}

// Requests folded before the sums were kept are gone: the chats above them say so, also once
// a later fold has added sums to the same row.
func TestChatUsagePartialFromBeforeTheSums(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	root, agent, _, sibling, _ := usageTree(t, s)
	for _, q := range []string{ // as the version before left it
		`DROP TABLE usage_models`, `DROP INDEX threads_parent`,
		`CREATE TABLE usage_models(thread_id TEXT NOT NULL, model_id TEXT NOT NULL, PRIMARY KEY(thread_id, model_id)) WITHOUT ROWID`,
		`INSERT INTO usage_models VALUES('` + agent.ID + `', 'a/x')`,
		`PRAGMA user_version = ` + strconv.Itoa(SchemaVersion()-2),
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	for range 2 { // (the second open migrates nothing)
		if s, err = Open(path); err != nil {
			t.Fatal(err)
		}
		if u := chatUsage(t, s, root.ID); !u.Partial || len(u.Models) != 0 {
			t.Errorf("migrated: %+v", u)
		}
		if u := chatUsage(t, s, sibling.ID); u.Partial {
			t.Errorf("a chat that lost nothing: %+v", u)
		}
		s.Close()
	}
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, th := range []*Thread{agent, sibling} {
		if err := s.AddUsage(Usage{ProjectID: th.ProjectID, ThreadID: th.ID, ModelID: "a/x", Input: 5}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.FoldUsage(Span{0, math.MaxInt64}); err != nil {
		t.Fatal(err)
	}
	if u := chatUsage(t, s, root.ID); !u.Partial || len(u.Models) != 1 || u.Models[0].Tokens != 5 {
		t.Errorf("folded again: %+v", u)
	}
	if u := chatUsage(t, s, sibling.ID); u.Partial || len(u.Models) != 1 {
		t.Errorf("a chat first folded now: %+v", u)
	}
}
