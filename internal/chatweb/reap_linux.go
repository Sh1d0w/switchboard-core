package chatweb

import (
	"bytes"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// The launcher is pid 1 of its unit's pid namespace (PrivatePIDs=yes) or of the chain's: the
// processes Chrome leaves behind (its crash handler forks away from it) become its children,
// and their ends must be collected, or they pile up as zombies to the unit's TasksMax. The
// launcher waits for its own children itself (Chrome, by exec.Cmd), so the reaper takes only
// the others, each by its pid (never wait(-1), which would take a child's end from its Wait).

// reaper collects the ends of the children the launcher didn't start.
type reaper struct {
	mu   sync.Mutex // held while a child of its own is started and while it reaps
	kids map[int]bool
}

func newReaper() *reaper { return &reaper{kids: map[int]bool{}} }

// start runs start (which starts a child of the launcher's own) with the reaper held, and
// keeps the child's pid from it until done is called.
func (r *reaper) start(start func() (int, error)) (done func(), err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	pid, err := start()
	if err != nil {
		return func() {}, err
	}
	r.kids[pid] = true
	return func() {
		r.mu.Lock()
		delete(r.kids, pid)
		r.mu.Unlock()
	}, nil
}

// run reaps on every SIGCHLD (and every 30 s, should one be missed) until stop is closed.
func (r *reaper) run(stop <-chan struct{}) {
	sig := make(chan os.Signal, 8)
	signal.Notify(sig, syscall.SIGCHLD)
	defer signal.Stop(sig)
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		r.reap()
		select {
		case <-stop:
			return
		case <-sig:
		case <-t.C:
		}
	}
}

func (r *reaper) reap() {
	r.mu.Lock()
	defer r.mu.Unlock()
	reapZombies("/proc", os.Getpid(), func(pid int) bool { return r.kids[pid] })
}

// reapZombies collects every zombie child of parent in proc whose pid keep doesn't hold, and
// says how many.
func reapZombies(proc string, parent int, keep func(pid int) bool) int {
	ents, err := os.ReadDir(proc)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 || keep(pid) {
			continue
		}
		state, ppid, ok := procStat(filepath.Join(proc, e.Name(), "stat"))
		if !ok || state != 'Z' || ppid != parent {
			continue
		}
		var ws unix.WaitStatus
		if got, err := unix.Wait4(pid, &ws, unix.WNOHANG, nil); err == nil && got == pid {
			n++
		}
	}
	return n
}

// procStat reads a process's state and parent from its stat file. The command's name is in
// parentheses and may hold anything, spaces and ')' included: the fields are read after the
// last ')'.
func procStat(path string) (state byte, ppid int, ok bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, false
	}
	i := bytes.LastIndexByte(b, ')')
	if i < 0 {
		return 0, 0, false
	}
	f := bytes.Fields(b[i+1:])
	if len(f) < 2 || len(f[0]) != 1 {
		return 0, 0, false
	}
	ppid, err = strconv.Atoi(string(f[1]))
	if err != nil {
		return 0, 0, false
	}
	return f[0][0], ppid, true
}
