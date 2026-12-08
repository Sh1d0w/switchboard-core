package runner

import (
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// A consult agent's runner (main.ts with SB_GUEST) whose consult the server no longer has
// exits: on a 410 Gone from /hello, or from /next once it runs. Anything else (a 503 while the
// server takes it back after a restart, a proxy's 404) is asked again. It takes its process
// group with it.
func TestGuestRunnerExitsWhenItsConsultEnded(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	for _, tc := range []struct {
		name  string
		serve func(path string, n int) int // the status for the nth call of a path
	}{
		{"hello", func(p string, n int) int {
			switch {
			case p == "/consult/tg1/hello" && n <= 2:
				return http.StatusServiceUnavailable // (restoring: asked again)
			case p == "/consult/tg1/hello" && n == 3:
				return http.StatusNotFound // (a proxy's, say: asked again)
			}
			return http.StatusGone
		}},
		{"next", func(p string, n int) int {
			switch {
			case p == "/consult/tg1/hello":
				return http.StatusOK
			case strings.HasPrefix(p, "/consult/tg1/next") && n == 1:
				return http.StatusServiceUnavailable
			case strings.HasPrefix(p, "/consult/tg1/next") && n == 2:
				return http.StatusNotFound
			case strings.HasPrefix(p, "/consult/tg1/next"):
				return http.StatusGone
			}
			return http.StatusNoContent
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, err := os.MkdirTemp("", "sbg") // (short: a socket's path is limited)
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(dir)
			l, err := net.Listen("unix", filepath.Join(dir, "ctl.sock"))
			if err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			calls := map[string]int{}
			srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				p := r.URL.Path
				if strings.HasPrefix(p, "/consult/tg1/next") {
					p = "/consult/tg1/next"
				}
				mu.Lock()
				calls[p]++
				n := calls[p]
				mu.Unlock()
				st := tc.serve(p, n)
				if st == http.StatusOK {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(st)
					_, _ = w.Write([]byte(`{"session_id":"","brief":""}`))
					return
				}
				w.WriteHeader(st)
			})}
			go func() { _ = srv.Serve(l) }()
			defer srv.Close()

			// a process of its group: it goes with the runner
			cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e",
				`import { spawn } from "node:child_process"; const c = spawn("sleep", ["60"], { stdio: "ignore" }); console.log(c.pid); await import("./main.ts");`)
			cmd.Env = append(os.Environ(), "SB_GUEST=tg1", "SB_SOCK_DIR="+dir, "SB_RUNNER_FLUSH="+filepath.Join(dir, "flush.sock"), "HOME="+dir)
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // (it leads its group, as a guest started detached does)
			out := &strings.Builder{}
			cmd.Stdout, cmd.Stderr = out, out
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			select {
			case <-done:
			case <-time.After(30 * time.Second):
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				<-done
				t.Fatalf("it didn't exit: %s", out)
			}
			mu.Lock()
			defer mu.Unlock()
			if tc.name == "hello" && calls["/consult/tg1/hello"] != 4 {
				t.Errorf("hello calls: %d (2 refused for now, a 404, then gone)", calls["/consult/tg1/hello"])
			}
			if tc.name == "next" && calls["/consult/tg1/next"] < 3 {
				t.Errorf("next calls: %d", calls["/consult/tg1/next"])
			}
			first := strings.TrimSpace(strings.SplitN(out.String(), "\n", 2)[0])
			time.Sleep(100 * time.Millisecond)
			if b, err := os.ReadFile("/proc/" + first + "/stat"); err == nil && !strings.Contains(string(b), ") Z ") {
				_ = exec.Command("kill", "-9", first).Run()
				t.Errorf("its group's process %s outlived it", first)
			}
		})
	}
}
