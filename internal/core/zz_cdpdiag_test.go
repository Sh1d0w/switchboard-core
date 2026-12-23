package core

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TEMPORARY: finds why the browser's first command gets no answer. Removed before review.
func TestDiagLaunch(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("DIAG_N"))
	if n == 0 {
		t.Skip("DIAG_N not set")
	}
	end := time.Now().Add(15 * time.Minute)
	stalls := 0
	for i := 0; i < n && time.Now().Before(end); i++ {
		if os.Getenv("DIAG_COLD") == "1" {
			_ = exec.Command("sudo", "sh", "-c", "sync; echo 3 > /proc/sys/vm/drop_caches").Run()
		}
		if diagLaunch(t, i) {
			stalls++
		}
		if stalls >= 2 {
			break
		}
	}
	t.Logf("DIAG stalls=%d", stalls)
}

func diagLaunch(t *testing.T, i int) bool {
	inR, inW, _ := os.Pipe()
	outR, outW, _ := os.Pipe()
	dir, _ := os.MkdirTemp("", "diag")
	args := []string{"--headless=new", "--no-sandbox", "--disable-gpu", "--disable-dev-shm-usage",
		"--hide-scrollbars", "--force-device-scale-factor=1", "--font-render-hinting=none", "--disable-lcd-text",
		"--user-data-dir=" + filepath.Join(dir, "profile"), "--remote-debugging-pipe"}
	args = append(args, strings.Fields(os.Getenv("DIAG_FLAGS"))...)
	errf, _ := os.Create(filepath.Join(dir, "stderr"))
	cmd := exec.Command(canvasBrowser(t), append(args, "about:blank")...)
	cmd.ExtraFiles = []*os.File{inR, outW}
	cmd.Stderr = errf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	t0 := time.Now()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	inR.Close()
	outW.Close()
	got := make(chan string, 1000)
	go func() {
		b := make([]byte, 1<<16)
		for {
			k, err := outR.Read(b)
			if err != nil {
				got <- "EOF " + err.Error()
				close(got)
				return
			}
			got <- string(b[:k])
		}
	}()
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	_, _ = inW.Write([]byte(`{"id":1,"method":"Target.createTarget","params":{"url":"about:blank"}}` + "\x00"))
	stalled, asked := false, false
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	ok := false
loop:
	for {
		select {
		case m, open := <-got:
			if !open {
				got = nil
				break
			}
			if stalled || strings.HasPrefix(m, "EOF") {
				t.Logf("DIAG %d +%.1fs got %.300q", i, time.Since(t0).Seconds(), m)
			}
			if strings.Contains(m, `"id":1,`) {
				ok = true
				break loop
			}
		case err := <-exited:
			t.Logf("DIAG %d +%.1fs exited: %v", i, time.Since(t0).Seconds(), err)
			stalled = true
			exited <- err
			break loop
		case <-tick.C:
			d := time.Since(t0)
			if d > 20*time.Second && !stalled {
				stalled = true
				t.Logf("DIAG %d STALL: no answer after 20s", i)
				diagDump(t, cmd.Process.Pid)
			}
			if d > 40*time.Second && !asked {
				asked = true
				_, _ = inW.Write([]byte(`{"id":2,"method":"Browser.getVersion"}` + "\x00"))
				diagDump(t, cmd.Process.Pid)
			}
			if d > 180*time.Second {
				t.Logf("DIAG %d no answer after 180s", i)
				diagDump(t, cmd.Process.Pid)
				break loop
			}
		}
	}
	t.Logf("DIAG %d answered=%v in %.2fs", i, ok, time.Since(t0).Seconds())
	if stalled {
		b, _ := os.ReadFile(errf.Name())
		t.Logf("DIAG %d stderr:\n%s", i, b)
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	<-exited
	inW.Close()
	outR.Close()
	errf.Close()
	_ = os.RemoveAll(dir)
	return stalled
}

func diagDump(t *testing.T, pid int) {
	script := fmt.Sprintf(`cat /proc/loadavg /proc/pressure/cpu /proc/pressure/io /proc/pressure/memory; free -m; df -h /tmp | tail -1
ps -eo pid,ppid,pgid,stat,etimes,pcpu,wchan:30,args --sort=-pcpu | cut -c1-200 | head -60
for p in $(pgrep -g %d); do echo "== $p $(tr '\0' ' ' </proc/$p/cmdline | cut -c1-120)"; ls -l /proc/$p/fd | awk '{print $9,$10,$11}' | head -60
for t in /proc/$p/task/*; do echo "$(cat $t/comm) | $(cat $t/wchan) | $(cut -c1-60 $t/syscall) | $(tr '\n' ' ' <$t/stack | cut -c1-240)"; done; done
ss -xp | grep -i chrom | head -40`, pid)
	out, err := exec.Command("sudo", "sh", "-c", script).CombinedOutput()
	t.Logf("DIAG dump (%v):\n%s", err, out)
}
