package chatvm

import "testing"

// The image's users are the VMs that run or start, counted the same from a list as without
// one; only the list measures anything.
func TestUsersCount(t *testing.T) {
	reads := 0
	m := &Manager{cfg: Config{Dir: t.TempDir(), Memory: func(string) int64 { reads++; return 1 }}, vms: map[string]*vm{}}
	for _, s := range []string{Starting, Running, Stopping, Stopped, Failed} {
		m.vms["t-"+s] = &vm{thread: "t-" + s, state: s}
	}
	if n := m.Users(); n != 2 || reads != 0 {
		t.Fatalf("%d users, %d memory reads", n, reads)
	}
	if n := UsersOf(m.List()); n != 2 || reads != 3 {
		t.Fatalf("%d users of the list, %d memory reads", n, reads)
	}
}
