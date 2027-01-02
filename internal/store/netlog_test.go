package store

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

func netStore(t *testing.T) (*Store, *Thread, *Thread) {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	p := &Project{Name: "demo"}
	if err := s.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	var ths [2]*Thread
	for i := range ths {
		ths[i] = &Thread{ProjectID: p.ID, Kind: "chat"}
		if err := s.CreateThread(ths[i]); err != nil {
			t.Fatal(err)
		}
	}
	return s, ths[0], ths[1]
}

func netLine(host string, ts, last, n int64) NetLine {
	return NetLine{TS: ts, Last: last, Via: "container", Host: host, Port: 443, Outcome: "ok", N: n, Up: 10 * n, Down: 100 * n}
}

// Connections less than a minute apart are one stretch, in whatever order they come.
func TestNetLogStretches(t *testing.T) {
	s, a, _ := netStore(t)
	add := func(ls ...NetLine) {
		t.Helper()
		if err := s.AddNetLines(a.ID, ls); err != nil {
			t.Fatal(err)
		}
	}
	add(netLine("a.example", 1_000_000, 1_005_000, 2), netLine("a.example", 1_200_000, 1_201_000, 1))
	add(netLine("a.example", 1_064_999, 1_070_000, 3)) // 59.999 s after the first's end
	add(netLine("b.example", 1_064_999, 1_070_000, 1))
	refused := netLine("a.example", 1_066_000, 1_066_000, 1)
	refused.Outcome, refused.Reason = "refused", "allowlist"
	add(refused)
	got := func() string {
		ls, err := s.NetLog(a.ID)
		if err != nil {
			t.Fatal(err)
		}
		out := ""
		for _, l := range ls {
			out += fmt.Sprintf("%s %s %d-%d n%d %d/%d\n", l.Host, l.Outcome, l.TS/1000, l.Last/1000, l.N, l.Up, l.Down)
		}
		return out
	}
	want := "a.example ok 1200-1201 n1 10/100\nb.example ok 1064-1070 n1 10/100\na.example ok 1000-1070 n5 50/500\na.example refused 1066-1066 n1 10/100\n"
	if g := got(); g != want {
		t.Fatalf("got\n%swant\n%s", g, want)
	}
	add(NetLine{TS: 1_069_000, Last: 1_150_000, Via: "container", Host: "a.example", Port: 443, Outcome: "ok", Up: 1, Down: 2}) // a tunnel's end: it lasted across the gap
	want = "a.example ok 1000-1201 n6 61/602\nb.example ok 1064-1070 n1 10/100\na.example refused 1066-1066 n1 10/100\n"
	if g := got(); g != want {
		t.Fatalf("joined: got\n%swant\n%s", g, want)
	}
}

// Past the limit new stretches are still counted, without their host.
func TestNetLogLimit(t *testing.T) {
	defer func(n int) { maxNetRows = n }(maxNetRows)
	maxNetRows = 3
	s, a, _ := netStore(t)
	var ls []NetLine
	for i := range 10 {
		ls = append(ls, netLine(fmt.Sprintf("h%d.example", i), int64(i)*1_000_000, int64(i)*1_000_000, 1))
	}
	if err := s.AddNetLines(a.ID, ls); err != nil {
		t.Fatal(err)
	}
	got, _ := s.NetLog(a.ID)
	if len(got) != 4 || got[0].Host != "" || got[0].N != 7 || got[0].Port != 0 {
		t.Fatalf("%+v", got)
	}
}

// Every table that names a chat is cleared with it, or kept on purpose.
func TestDeleteNamesEveryChatTable(t *testing.T) {
	s, _, _ := netStore(t)
	src, err := os.ReadFile("cleanup.go")
	if err != nil {
		t.Fatal(err)
	}
	kept := map[string]string{"usage": "what was spent stays counted"}
	rows, err := s.db.Query(`SELECT m.name FROM sqlite_master m JOIN pragma_table_info(m.name) c WHERE m.type='table' AND c.name='thread_id' ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var n string
		_ = rows.Scan(&n)
		if !regexp.MustCompile(`(FROM|UPDATE) `+n+`\b`).Match(src) && kept[n] == "" {
			t.Errorf("%s has a thread_id, and deleting a chat doesn't touch it", n)
		}
	}
}

// Deleting a chat leaves nothing of its net log, and nothing late comes back; its usage and
// another chat's rows stay.
func TestDeleteLeavesNoNetLog(t *testing.T) {
	s, a, b := netStore(t)
	for _, th := range []*Thread{a, b} {
		if err := s.AddNetLines(th.ID, []NetLine{netLine("a.example", 1, 2, 1)}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`INSERT INTO usage(project_id,thread_id,model_id,input,output,ts) VALUES(?,?,'m',1,1,1)`, th.ProjectID, th.ID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.DeleteThreads([]string{a.ID}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddNetLines(a.ID, []NetLine{netLine("late.example", 3, 4, 1)}); err != nil {
		t.Fatal(err)
	}
	count := func(q string, args ...any) (n int) {
		t.Helper()
		if err := s.db.QueryRow(q, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count(`SELECT COUNT(*) FROM net_log WHERE thread_id=?`, a.ID); n != 0 {
		t.Errorf("%d rows of a deleted chat", n)
	}
	if n := count(`SELECT COUNT(*) FROM net_log WHERE thread_id=?`, b.ID); n != 1 {
		t.Errorf("another chat's: %d rows", n)
	}
	if n := count(`SELECT COUNT(*) FROM usage`); n != 2 {
		t.Errorf("usage: %d rows", n)
	}
	if _, err := s.DeleteProject(b.ProjectID); err != nil {
		t.Fatal(err)
	}
	if n := count(`SELECT COUNT(*) FROM net_log`); n != 0 {
		t.Errorf("%d rows of a deleted project", n)
	}
}

// A machine's batch sent again adds nothing.
func TestNetBatchOnce(t *testing.T) {
	s, a, b := netStore(t)
	add := func(id, batch string) {
		t.Helper()
		if err := s.AddNetBatch(id, batch, []NetLine{netLine("a.example", 1, 2, 1)}); err != nil {
			t.Fatal(err)
		}
	}
	add(a.ID, "b1")
	add(a.ID, "b1")
	add(b.ID, "b1")
	add(a.ID, "b2")
	for id, want := range map[string]int64{a.ID: 2, b.ID: 1} {
		if ls, err := s.NetLog(id); err != nil || len(ls) != 1 || ls[0].N != want {
			t.Errorf("%v %+v, want %d", err, ls, want)
		}
	}
}
