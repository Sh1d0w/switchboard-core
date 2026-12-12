package chatdev_test

import (
	"bytes"
	"context"
	"fmt"
	"image/jpeg"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/chatdev"
	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// TestE2E runs real devices on a KVM machine: the real launcher (`swbctl device launch`), the
// real emulator and image, systemd units (system ones as root, the user's otherwise). It is
// skipped unless SB_ANDROID_E2E_DIR names a scratch folder for the manager; SB_ANDROID_E2E_SWBCTL
// is the swbctl to launch with, SB_ANDROID_E2E_USER the units' user (as root),
// SB_ANDROID_E2E_DL a folder of already downloaded archives to seed from (hard links),
// SB_ANDROID_E2E_CHAT a command that runs its arguments as a chat would (an empty network
// namespace with the runner's relay to the adb socket given as $SOCK, and adb on PATH), and
// SB_ANDROID_E2E_APKS the sample app and its tests (app.apk, test.apk).
func TestE2E(t *testing.T) {
	dir := os.Getenv("SB_ANDROID_E2E_DIR")
	if dir == "" {
		t.Skip("SB_ANDROID_E2E_DIR is not set")
	}
	logf := func(format string, args ...any) {
		t.Logf("%s "+format, append([]any{time.Now().UTC().Format("15:04:05")}, args...)...)
	}
	if dl := os.Getenv("SB_ANDROID_E2E_DL"); dl != "" {
		_ = os.MkdirAll(filepath.Join(dir, "shared", "dl"), 0o755)
		ents, _ := os.ReadDir(dl)
		for _, e := range ents {
			if strings.HasSuffix(e.Name(), ".zip") {
				_ = os.Link(filepath.Join(dl, e.Name()), filepath.Join(dir, "shared", "dl", e.Name()))
			}
		}
	}
	var mu sync.Mutex
	var notes []string
	allow := core.NetPolicy{Network: "restricted", Allow: []string{"example.com"}}
	refused := map[string]int{}
	m, err := chatdev.New(chatdev.Config{Dir: dir, Program: os.Getenv("SB_ANDROID_E2E_SWBCTL"), Machine: "e2e",
		User: os.Getenv("SB_ANDROID_E2E_USER"), Group: os.Getenv("SB_ANDROID_E2E_USER"), IdleAfter: 2 * time.Minute,
		Egress: func(string) http.Handler {
			return core.NewEgressProxy(func() (core.NetPolicy, error) { return allow, nil }, func(host, reason string) {
				mu.Lock()
				refused[host]++
				mu.Unlock()
			})
		},
		LibPath: os.Getenv("SB_ANDROID_E2E_LIBS"),
		Note:    func(th, s string) { mu.Lock(); notes = append(notes, s); mu.Unlock(); logf("note: %s", s) }})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.Run(ctx)
	c := m.Capability()
	logf("capability: %+v", c)
	if c.Tier != chatdev.TierDevice {
		t.Fatal(c.Reason)
	}
	api := chatdev.Pins().DefaultAPI
	if s := os.Getenv("SB_ANDROID_E2E_API"); s != "" {
		fmt.Sscan(s, &api)
	}
	t0 := time.Now()
	if err := m.Prepare(ctx, api, chatdev.DefaultProfile, nil); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	logf("prepared API %d in %s", api, time.Since(t0).Round(time.Second))
	for _, s := range m.Shared() {
		logf("shared: %s %s %d MB used by %d", s.ID, s.State, s.Disk>>20, s.UsedBy)
	}

	const th = "te2e0000001"
	sock := filepath.Join(dir, "chat-sock")
	_ = os.MkdirAll(sock, 0o755)
	if err := m.Attach(th, "pe2e", sock, chatdev.Owner{UID: os.Getuid(), GID: os.Getgid()}); err != nil {
		t.Fatal(err)
	}
	start := func(o chatdev.StartOpts) chatdev.Status {
		t.Helper()
		o.API = api
		t1 := time.Now()
		s, err := m.Start(ctx, th, "pe2e", o)
		if err != nil {
			t.Fatalf("start: %v", err)
		}
		logf("started in %s: %+v", time.Since(t1).Round(100*time.Millisecond), s)
		return s
	}
	chat := func(cmd string) string {
		t.Helper()
		x := exec.Command(os.Getenv("SB_ANDROID_E2E_CHAT"), "bash", "-c", "timeout 30 adb wait-for-device; "+cmd) // (each command is a fresh adb server, as the skill says)
		x.Env = append(os.Environ(), "SOCK="+filepath.Join(sock, "adb.sock"))
		out, err := x.CombinedOutput()
		logf("chat$ %s\n%s", cmd, out)
		if err != nil {
			t.Errorf("chat command failed: %v", err)
		}
		return string(out)
	}
	start(chatdev.StartOpts{})

	// adb from the chat side: devices, install, the network tests
	out := chat("adb devices; for i in $(seq 1 20); do adb devices | grep -q 'emulator-5554	device' && break; sleep 0.5; done; echo waited $i; adb devices; adb shell getprop ro.build.version.sdk")
	if !strings.Contains(out, "emulator-5554\tdevice") {
		t.Fatal("no emulator-5554 in adb devices")
	}
	apks := os.Getenv("SB_ANDROID_E2E_APKS")
	if apks != "" {
		for end := time.Now().Add(60 * time.Second); time.Now().Before(end); time.Sleep(2 * time.Second) {
			if strings.Contains(chat(`adb shell cmd wifi status`), "connected to") {
				break
			}
		}
		out = chat(fmt.Sprintf("adb install -r %s/app.apk && adb install -r -t %s/test.apk && adb shell am instrument -w com.example.sbspike.test/androidx.test.runner.AndroidJUnitRunner", apks, apks))
		if !strings.Contains(out, "OK (5 tests)") {
			t.Error("the instrumentation tests (network by name, refused hosts) didn't pass")
		}
		out = chat("adb reverse tcp:8099 tcp:8099 && (timeout 20 python3 -c 'import socket;s=socket.socket();s.setsockopt(socket.SOL_SOCKET,socket.SO_REUSEADDR,1);s.bind((\"127.0.0.1\",8099));s.listen(1);c,_=s.accept();print(\"chat side: a connection\",flush=True);c.recv(4096);c.sendall(b\"HTTP/1.0 200 OK\\r\\n\\r\\nfrom the chat\");c.close()' & sleep 1; adb reverse --list; adb shell '(printf \"GET / HTTP/1.0\\r\\n\\r\\n\"; sleep 3) | toybox nc -w 5 127.0.0.1 8099; echo rc=$?'); adb reverse --remove-all")
		if !strings.Contains(out, "from the chat") {
			t.Error("adb reverse: the device didn't reach the chat's port")
		}
		// record device:true's steps (runner/record.ts recordDevice): screenrecord on the device,
		// stopped by SIGINT, a finished MP4 (its index written) pulled to the chat
		out = chat(`f=/sdcard/sb-record-e2e.mp4; (adb shell screenrecord --bit-rate 4000000 --time-limit 60 $f & echo $! > $HOME/rec.pid); ` +
			`for i in $(seq 1 30); do adb shell ls $f >/dev/null 2>&1 && break; sleep 0.2; done; adb shell input keyevent KEYCODE_HOME; sleep 1; ` +
			`adb shell am start -a android.settings.SETTINGS >/dev/null; sleep 2; adb shell pkill -INT screenrecord; ` +
			`for i in $(seq 1 50); do kill -0 $(cat $HOME/rec.pid) 2>/dev/null || break; sleep 0.2; done; ` +
			`adb pull $f $HOME/rec.mp4 >/dev/null && adb shell rm -f $f && python3 -I -c 'import sys;d=open(sys.argv[1],"rb").read();print("recorded", len(d), "bytes", "moov" if b"moov" in d else "no-index")' $HOME/rec.mp4; rm -f $HOME/rec.mp4 $HOME/rec.pid`)
		if !strings.Contains(out, "moov") || strings.Contains(out, "recorded 0 bytes") {
			t.Error("screenrecord: no finished video from the device")
		}
	}

	// the live screen: frames, a real picture
	sctx, scancel := context.WithTimeout(ctx, 4*time.Second)
	pr, pw := io.Pipe()
	go func() { _ = m.Screen(sctx, th, pw, func() {}); pw.Close() }()
	var frames, bytesIn int
	var first []byte
	for {
		typ, p, err := chatdev.ReadRecord(pr)
		if err != nil {
			break
		}
		if typ == 'F' {
			frames++
			bytesIn += len(p)
			if first == nil {
				first = p[8:]
			}
		}
		if typ == 'M' {
			logf("screen meta %s", p)
		}
	}
	scancel()
	logf("screen: %d frames, %d KB in 4 s", frames, bytesIn>>10)
	if first == nil {
		t.Fatal("no frame")
	}
	img, err := jpeg.Decode(bytes.NewReader(first))
	if err != nil {
		t.Fatalf("frame: %v", err)
	}
	logf("frame %v", img.Bounds())
	_ = os.WriteFile(filepath.Join(dir, "frame.jpg"), first, 0o644)

	// the agent stops it: the disk is kept, the app is there at the next start. An adb server
	// the chat started before keeps running through it (as in a real container) and must
	// see the device again without the agent's help.
	flag := t.TempDir()
	_ = os.Chmod(flag, 0o777)
	long := exec.Command(os.Getenv("SB_ANDROID_E2E_CHAT"), "bash", "-c", `adb devices; touch `+flag+`/up; while [ ! -e `+flag+`/again ]; do sleep 0.5; done
for i in $(seq 1 60); do adb devices | grep -q 'emulator-5554	device' && break; sleep 0.5; done; echo "seen after $i"; adb devices; adb shell getprop sys.boot_completed`)
	long.Env = append(os.Environ(), "SOCK="+filepath.Join(sock, "adb.sock"))
	var longOut bytes.Buffer
	long.Stdout, long.Stderr = &longOut, &longOut
	if err := long.Start(); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(flag, "up")); err == nil {
			break
		}
	}
	if err := m.Stop(ctx, th, chatdev.ByAgent); err != nil {
		t.Fatal(err)
	}
	unit := m.UnitName(th)
	logf("stopped; unit %s", unitState(unit))
	if apks != "" {
		start(chatdev.StartOpts{})
		_ = os.WriteFile(filepath.Join(flag, "again"), nil, 0o644)
		_ = long.Wait()
		logf("the chat's long-lived adb server:\n%s", longOut.String())
		if !strings.Contains(longOut.String(), "emulator-5554\tdevice") {
			t.Error("a running adb server didn't see the device after its restart")
		}
		if !strings.Contains(chat("adb shell pm list packages com.example.sbspike"), "package:com.example.sbspike") {
			t.Error("the app didn't survive a stop and start")
		}
	} else {
		start(chatdev.StartOpts{})
	}

	// the idle rule: no adb for IdleAfter (2 min): the launcher stops it
	t2 := time.Now()
	for time.Since(t2) < 4*time.Minute {
		if s, _ := m.Get(th); s.State == chatdev.Stopped {
			logf("idle stop after %s: %+v", time.Since(t2).Round(time.Second), s)
			break
		}
		time.Sleep(5 * time.Second)
	}
	if s, _ := m.Get(th); s.State != chatdev.Stopped || s.By != chatdev.ByIdle {
		t.Errorf("idle rule: %+v", s)
	}

	// a crash: the emulator killed: failed, the unit gone, no process left, no restart
	start(chatdev.StartOpts{})
	_ = exec.Command("systemctl", append(scope(), "kill", "-s", "KILL", "--kill-whom=all", unit)...).Run() // (everything: as an OOM kill of the guest)
	for end := time.Now().Add(60 * time.Second); time.Now().Before(end); time.Sleep(2 * time.Second) {
		if s, _ := m.Get(th); s.State != chatdev.Running {
			break
		}
	}
	s, _ := m.Get(th)
	logf("after a kill: %+v; unit %s", s, unitState(unit))
	if s.State == chatdev.Running {
		t.Error("a killed device still shows running")
	}

	// the launcher killed (-9): its control group goes with it
	start(chatdev.StartOpts{})
	pid := strings.TrimSpace(run("systemctl", append(scope(), "show", "-p", "MainPID", "--value", unit)...))
	_ = exec.Command("kill", "-9", pid).Run()
	time.Sleep(15 * time.Second)
	logf("after the launcher's kill: unit %s; processes left: %q", unitState(unit), run("systemctl", append(scope(), "show", "-p", "TasksCurrent", "--value", unit)...))
	if strings.Contains(run("pgrep", "-f", "qemu-system-x86_64.*"+dir), "\n") {
		t.Error("an emulator outlived its launcher")
	}

	// forget: unit and folders gone
	if err := m.Forget(ctx, th); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "chats", th)); !os.IsNotExist(err) {
		t.Errorf("chat folder left: %v", err)
	}
	logf("forgotten; unit %s", unitState(unit))
	mu.Lock()
	logf("refused hosts: %v", refused)
	mu.Unlock()
}

func scope() []string {
	if os.Geteuid() == 0 {
		return nil
	}
	return []string{"--user"}
}

func run(name string, args ...string) string {
	out, _ := exec.Command(name, args...).CombinedOutput()
	return string(out)
}

func unitState(unit string) string {
	return strings.TrimSpace(run("systemctl", append(scope(), "is-active", unit)...))
}
