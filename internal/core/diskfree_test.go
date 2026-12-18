package core

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The floor is 15% of the disk, at least 5 GiB and at most 100 GiB.
func TestLowDiskFloor(t *testing.T) {
	for _, c := range []struct {
		free, total uint64
		low         bool
	}{
		{6 << 30, 20 << 30, false},   // 5 GiB floor on a small disk
		{4 << 30, 20 << 30, true},    //
		{60 << 30, 500 << 30, true},  // 75 GiB on 500 GiB: 5 GiB was 1%
		{80 << 30, 500 << 30, false}, //
		{99 << 30, 2 << 40, true},    // 100 GiB at most
		{101 << 30, 2 << 40, false},  //
	} {
		if got := lowDisk(c.free, c.total); got != c.low {
			t.Errorf("free %d GiB of %d GiB: low %v, want %v", c.free>>30, c.total>>30, got, c.low)
		}
	}
}

// Which stopped disks go: a done or archived chat's at once (the sweep: once finished), an
// idle chat's after a day stopped; never a running one, a mid-turn or starting chat's.
func TestDiskTidyable(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "p"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	mk := func(f func(id string)) string {
		th := &store.Thread{ProjectID: p.ID, Kind: "chat"}
		if err := e.st.CreateThread(th); err != nil {
			t.Fatal(err)
		}
		if f != nil {
			f(th.ID)
		}
		return th.ID
	}
	idle := mk(nil)
	done := mk(func(id string) { _ = e.st.SetArchived(id, true); _, _ = e.st.SetThreadDone(id, "user") })
	archived := mk(func(id string) { _ = e.st.SetArchived(id, true) }) // (just archived: not finished)
	starting := mk(func(id string) { _ = e.st.SetThreadStatus(id, "starting") })
	midTurn := mk(nil) // (stored idle, its turn begun: run_started not seen yet)
	e.mu.Lock()
	e.rts[midTurn] = &threadRT{id: midTurn, ch: make(chan struct{}), busy: true}
	e.mu.Unlock()
	host := mk(func(id string) { _ = e.st.SetArchived(id, true); _, _ = e.st.SetThreadDone(id, "user") })
	if err := e.st.CreateThread(&store.Thread{ProjectID: p.ID, Kind: "chat", ParentID: host, Consult: "working"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	day, hour := now.Add(-25*time.Hour).UnixMilli(), now.Add(-time.Hour).UnixMilli()
	res := func(th string, state string, stopped int64) Resource {
		return Resource{ThreadID: th, Kind: KindDocker, MachineID: store.LocalMachine, State: state, StoppedAt: stopped, Disk: ResDisk{Own: 1 << 30}}
	}
	for _, c := range []struct {
		name          string
		r             Resource
		sweep         bool
		ok, idleNoted bool
	}{
		{"idle, stopped a day", res(idle, ResStopped, day), true, true, true},
		{"idle, stopped an hour", res(idle, ResStopped, hour), false, false, false},
		{"idle, failed a day", res(idle, ResFailed, day), true, true, true},
		{"idle, no times", res(idle, ResStopped, 0), false, false, false},
		{"idle, running", res(idle, ResRunning, day), false, false, false},
		{"done", res(done, ResStopped, hour), true, true, false},
		{"archived, Tidy", res(archived, ResStopped, hour), false, true, false},
		{"archived, not finished: the sweep waits", res(archived, ResStopped, hour), true, false, false},
		{"starting", res(starting, ResStopped, day), false, false, false},
		{"mid-turn, stored idle", res(midTurn, ResStopped, day), false, false, false},
		{"done, a consult works in it", res(host, ResStopped, day), false, false, false},
		{"deleted chat", res("t_gone", ResStopped, day), false, false, false},
		{"stale list", Resource{ThreadID: idle, Kind: KindDocker, State: ResStopped, StoppedAt: day, Stale: true}, false, false, false},
	} {
		ok, idleNoted := e.diskTidyable(c.r, now, c.sweep)
		if ok != c.ok || idleNoted != c.idleNoted {
			t.Errorf("%s: %v %v, want %v %v", c.name, ok, idleNoted, c.ok, c.idleNoted)
		}
	}
}

// Every clean-up path (the regular sweep, Tidy, a low disk) frees the stopped devices of done
// and archived chats and leaves what chats start from: the shared items stay, with their
// disks, and so does a live idle chat's device stopped minutes ago.
func TestCleanupKeepsSharedCaches(t *testing.T) {
	for _, path := range []string{"sweep", "tidy", "low disk"} {
		t.Run(path, func(t *testing.T) {
			e := newTestEngine(t)
			fakeDevs(t, e)
			done, idle := devChat(t, e), devChat(t, e)
			for _, th := range []*store.Thread{done, idle} {
				if _, err := devTool(t, e, th, "device_start", `{}`); err != nil {
					t.Fatal(err)
				}
				if _, err := devTool(t, e, th, "device_stop", `{}`); err != nil {
					t.Fatal(err)
				}
			}
			_ = e.st.SetArchived(done.ID, true)
			if _, err := e.st.SetThreadDone(done.ID, "user"); err != nil {
				t.Fatal(err)
			}
			shared := e.sharedOf(store.LocalMachine)
			if len(shared) == 0 {
				t.Fatal("no shared items to keep")
			}
			switch path {
			case "sweep":
				e.freeStoppedDisks("", true)
			case "tidy":
				if _, err := e.cleanLocal(t.Context(), "tidy", ""); err != nil {
					t.Fatal(err)
				}
			case "low disk":
				e.noteDisk(store.LocalMachine, 1<<30, 100<<30)
				e.bgWG.Wait()
			}
			if _, err := e.resourceOf(done.ID, KindAndroid); err == nil {
				t.Error("the done chat's stopped device is still there")
			}
			if r, err := e.resourceOf(idle.ID, KindAndroid); err != nil || r.State != ResStopped {
				t.Errorf("the idle chat's device: %+v %v", r, err)
			}
			after := map[string]SharedItem{}
			for _, s := range e.sharedOf(store.LocalMachine) {
				after[s.ID] = s
			}
			for _, s := range shared {
				if a, ok := after[s.ID]; !ok || a.Disk != s.Disk || a.State != s.State {
					t.Errorf("shared %s: %+v, was %+v", s.ID, a, s)
				}
			}
		})
	}
}

// A chat folder whose chat is gone goes at the next sweep once it's an hour old; a live
// chat's, or a fresh one (a delete under way), stays.
func TestOrphanChatDirs(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "p"}
	_ = e.st.CreateProject(p)
	live := &store.Thread{ProjectID: p.ID, Kind: "chat"}
	if err := e.st.CreateThread(live); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	for _, id := range []string{live.ID, "t_gone", "t_fresh"} {
		dir := filepath.Join(e.threadDir(id), "work")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "f"), make([]byte, 4096), 0o644); err != nil {
			t.Fatal(err)
		}
		if id != "t_fresh" {
			_ = os.Chtimes(e.threadDir(id), old, old)
		}
	}
	if freed := e.removeOrphanChatDirs(); freed != 4096 {
		t.Errorf("freed %d, want 4096", freed)
	}
	for id, want := range map[string]bool{live.ID: true, "t_gone": false, "t_fresh": true} {
		if _, err := os.Stat(e.threadDir(id)); (err == nil) != want {
			t.Errorf("%s: kept %v, want %v", id, err == nil, want)
		}
	}
}
