package chatweb

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// TestE2E runs real browsers on this machine: the real launcher (`swbctl browser launch`),
// Chrome for Testing in its real root, real systemd units (system ones as root, the user's
// otherwise), two chats at once. It is skipped unless SB_BROWSER_E2E_DIR names a scratch folder
// for the manager; SB_BROWSER_E2E_SRC is this repository's folder where the test binary runs
// elsewhere (the chats' side and the runner's relays are read from it). SB_BROWSER_E2E_SWBCTL is the swbctl to launch with (a static one: it runs in
// the root), SB_BROWSER_E2E_USER the units' user (as root). Without Docker the root must be in
// place already (shared/images/<ImageID>/ with its .complete).
//
// The chats' side runs testdata/e2e/chat.mjs with node under SB_BROWSER_E2E_CHAT (default
// testdata/e2e/chat.sh: an empty network namespace of its own), with the runner's real relays.
// SB_BROWSER_E2E_PLAYWRIGHT is a folder with node_modules/playwright-core (the attach check is
// skipped without it); SB_BROWSER_E2E_SOAK the soak's seconds (default 60; 0 skips it).
// SB_BROWSER_E2E_SKIP lists phases to leave out (policy,proc,loop,soak).
// SB_BROWSER_E2E_APPARMOR=1 installs the AppArmor profile first (as root, as Set up does);
// SB_BROWSER_E2E_BOXES is the image browsers run in where this test runs in a container in a Mac's
// helper's place (testdata/e2e/boxes.sh does it all), labelled sb-browser-e2e.
// SB_BROWSER_E2E_EXPECT=none expects a host where browsers can't run: its reason, and no start.
//
// What it checks: every managed policy applied, OK or Deprecated; the start gate passes for real (Chrome's sandbox as chrome://sandbox says,
// read again from the chat; the proxy and /proc checks); one chat's browser can't read the
// other's profile through /proc/<pid>/root, over CDP, while its own reads; ten heavy tabs for a
// minute with no seccomp kill (kernel audit records, where this user may read them) and no
// crashed tab; the chat's localhost through web.sock and the runner, Switchboard's own ports
// refused with nothing reaching them; a public name to the egress; lazy start by a debugging
// request (Playwright attaching), none by a bare connection, none after the user's Stop.
func TestE2E(t *testing.T) {
	dir := os.Getenv("SB_BROWSER_E2E_DIR")
	if dir == "" {
		t.Skip("SB_BROWSER_E2E_DIR is not set")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("node is needed for the chats' side")
	}
	_, self, _, _ := runtime.Caller(0)
	here := filepath.Dir(self)
	if src := os.Getenv("SB_BROWSER_E2E_SRC"); src != "" { // (a test binary run on another machine)
		here = filepath.Join(src, "internal", "chatweb")
	}
	runnerDir := filepath.Join(here, "..", "..", "runner")
	chatCmd := os.Getenv("SB_BROWSER_E2E_CHAT")
	if chatCmd == "" {
		chatCmd = filepath.Join(here, "testdata", "e2e", "chat.sh")
	}
	logf := func(format string, args ...any) {
		t.Logf("%s "+format, append([]any{time.Now().UTC().Format("15:04:05")}, args...)...)
	}
	var mu sync.Mutex
	egressSaw := map[string]int{}
	build := DockerBuild
	if _, err := exec.LookPath("docker"); err != nil {
		build = nil
	}
	cfg := Config{Dir: dir, Program: os.Getenv("SB_BROWSER_E2E_SWBCTL"), Machine: "e2e", Build: build,
		User: os.Getenv("SB_BROWSER_E2E_USER"), Group: os.Getenv("SB_BROWSER_E2E_USER"), IdleAfter: 10 * time.Minute,
		// The egress is a stand-in that notes what reaches it and answers for itself: the
		// world is someone else's test (the e2e machine may have no network at all).
		Egress: func(string) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				egressSaw[r.Method+" "+r.Host]++
				mu.Unlock()
				if r.Method == http.MethodConnect {
					http.Error(w, "the stand-in egress tunnels nothing", http.StatusForbidden)
					return
				}
				w.Header().Set("Content-Type", "text/html")
				fmt.Fprintf(w, "<!doctype html><title>egress</title><body>egress-stand-in %s</body>", r.Host)
			})
		},
		LazyStart: func(context.Context, string) (StartOpts, error) { return StartOpts{}, nil },
		Note:      func(th, s string) { logf("note %s: %s", th, s) }}
	if image := os.Getenv("SB_BROWSER_E2E_BOXES"); image != "" {
		cfg.Boxes = &sidecar.Boxes{Image: image, Label: "sb-browser-e2e", Docker: func(ctx context.Context, args ...string) (string, error) {
			out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
			if err != nil {
				return "", fmt.Errorf("docker %s: %v: %s", args[0], err, out)
			}
			return strings.TrimSpace(string(out)), nil
		}}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if os.Getenv("SB_BROWSER_E2E_APPARMOR") == "1" { // (as Set up does, on a host that needs it)
		if err := InstallAppArmor(ctx); err != nil {
			t.Fatal(err)
		}
	}
	m, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	go m.Run(ctx)
	c := m.Capability()
	logf("capability: %+v (plan %+v, facts %+v)", c, m.plan, readFacts())
	if os.Getenv("SB_BROWSER_E2E_EXPECT") == "none" { // (a host where it can't run: the reason, and no start)
		if c.Runs {
			t.Fatal("the browser runs on a host where it shouldn't")
		}
		_, err := m.Start(ctx, "te2ewebnone1", "pe2e", StartOpts{})
		logf("start where it can't run: %v", err)
		if err == nil || !strings.Contains(err.Error(), c.Reason) {
			t.Fatalf("a start there: %v", err)
		}
		return
	}
	if !c.Runs {
		t.Fatal(c.Reason)
	}
	if !m.RootReady() {
		t0 := time.Now()
		if err := m.Prepare(ctx, func(p Progress) {}); err != nil {
			t.Fatalf("prepare: %v", err)
		}
		logf("built the root in %s", time.Since(t0).Round(time.Second))
	}

	// ---- two chats, each with its socket folder and the chat's side ----
	owner := Owner{UID: os.Getuid(), GID: os.Getgid()}
	threads := []string{"te2ewebaaaa1", "te2ewebbbbb2"}
	socks := map[string]string{}
	for _, th := range threads {
		socks[th] = filepath.Join(dir, "chat-"+th)
		if err := os.MkdirAll(socks[th], 0o755); err != nil {
			t.Fatal(err)
		}
		if err := m.Attach(th, "pe2e", socks[th], owner); err != nil {
			t.Fatal(err)
		}
	}
	defer func() {
		sctx, scancel := context.WithTimeout(context.Background(), time.Minute)
		defer scancel()
		for _, th := range threads {
			_ = m.Stop(sctx, th, ByChat)
		}
	}()
	chat := func(th, check string, args ...string) map[string]any {
		t.Helper()
		argv := append([]string{chatCmd, node, "--experimental-strip-types", "--no-warnings",
			filepath.Join(here, "testdata", "e2e", "chat.mjs"), runnerDir, socks[th], check}, args...)
		x := exec.Command(argv[0], argv[1:]...)
		x.Stderr = os.Stderr
		out, err := x.Output()
		var res map[string]any
		for _, l := range strings.Split(string(out), "\n") {
			if r, ok := strings.CutPrefix(l, "RESULT "); ok {
				_ = json.Unmarshal([]byte(r), &res)
			}
		}
		if reads, ok := res["reads"].(map[string]any); ok { // (hundreds of paths: their outcomes, counted)
			n := map[string]int{}
			for p, r := range reads {
				if strings.HasPrefix(p, "/proc/") && !strings.HasPrefix(p, "/proc/self/") {
					n[fmt.Sprint(r)]++
				}
			}
			res = map[string]any{"own": reads["/sb/profile/sbe2e-own.txt"], "own via /proc/self": reads["/proc/self/root/sb/profile/sbe2e-own.txt"], "the rest, by outcome": n, "reads": reads}
		}
		b, _ := json.MarshalIndent(withoutKey(res, "reads"), "", "  ")
		logf("chat %s$ %s %s\n%s", th[len(th)-1:], check, clip(strings.Join(args, " "), 300), clip(string(b), 6000))
		if err != nil || res == nil {
			t.Fatalf("the chat's %s check failed: %v", check, err)
		}
		if e, ok := res["error"]; ok {
			t.Fatalf("the chat's %s check: %v", check, e)
		}
		return res
	}
	unitActive := func(th string) bool {
		ok, _ := m.units.Active(ctx, m.UnitName(th))
		return ok
	}

	// ---- (a) both start at once; the gate passed for real ----
	var wg sync.WaitGroup
	errs := make([]error, len(threads))
	for i, th := range threads {
		wg.Add(1)
		go func() {
			defer wg.Done()
			t1 := time.Now()
			s, err := m.Start(ctx, th, "pe2e", StartOpts{})
			errs[i] = err
			logf("start %s: %s in %s, Chrome %s, err %v", th, s.State, time.Since(t1).Round(100*time.Millisecond), s.Version, err)
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("start %s: %v (chrome.log: %s)", threads[i], err, tail(filepath.Join(m.chatDir(threads[i]), "run", chromeLog)))
		}
	}
	for _, th := range threads {
		r := chat(th, "sandbox")
		if ok, why := sandboxCheck(fmt.Sprint(r["text"])); !ok {
			t.Errorf("chrome://sandbox read from the chat: not active (%s)", why)
		}
	}

	skip := func(phase string) bool {
		return strings.Contains(","+os.Getenv("SB_BROWSER_E2E_SKIP")+",", ","+phase+",")
	}

	// ---- the managed policy: every policy of the root's file applied, OK or Deprecated (an
	// Error or Unknown policy is one a new Chrome dropped or changed: scripts/bump-browser) ----
	if !skip("policy") {
		var want map[string]any
		if b, err := os.ReadFile(filepath.Join(here, "..", "..", "images", "browser", "policy.json")); err != nil || json.Unmarshal(b, &want) != nil {
			t.Fatalf("images/browser/policy.json: %v", err)
		}
		rows, _ := chat(threads[0], "policy")["rows"].([]any)
		got := map[string]string{}
		for _, r := range rows {
			row, _ := r.(map[string]any)
			status := strings.TrimSpace(fmt.Sprint(row["status"]))
			if status == "" || status == "<nil>" {
				status = fmt.Sprint(row["all"])
			}
			got[fmt.Sprint(row["name"])] = status
		}
		for name := range want {
			st, ok := got[name]
			switch {
			case !ok:
				t.Errorf("policy %s: not in chrome://policy (%d rows)", name, len(rows))
			case !policyFine(st):
				t.Errorf("policy %s: %q", name, st)
			}
		}
		for name, st := range got {
			if strings.Contains(st, "Unknown") || strings.HasPrefix(st, "Error") {
				t.Errorf("chrome://policy: %s %q", name, st)
			}
		}
	}

	// ---- (b) the other chat's profile through /proc: not read; its own: read ----
	a, b := threads[0], threads[1]
	secret := "sbe2e-secret-of-" + b
	// (the markers: B's secret, A's own file, read again after the kill below)
	if err := os.WriteFile(filepath.Join(m.chatDir(b), "profile", "sbe2e-secret.txt"), []byte(secret), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.chatDir(a), "profile", "sbe2e-own.txt"), []byte("sbe2e-own-of-"+a), 0o644); err != nil {
		t.Fatal(err)
	}
	if m.system {
		if uid, gid, err := lookupIDs(cfg.User); err == nil {
			_ = os.Lchown(filepath.Join(m.chatDir(b), "profile", "sbe2e-secret.txt"), uid, gid)
			_ = os.Lchown(filepath.Join(m.chatDir(a), "profile", "sbe2e-own.txt"), uid, gid)
		}
	}
	if !skip("proc") {
		bPids := cgroupPids(m.units.Cgroup(ctx, m.UnitName(b)))
		if len(bPids) == 0 {
			t.Fatal("the other chat's unit has no processes to try")
		}
		paths := []string{"/sb/profile/sbe2e-own.txt", "/proc/self/root/sb/profile/sbe2e-own.txt"}
		for _, p := range bPids {
			paths = append(paths, fmt.Sprintf("/proc/%d/root/sb/profile/sbe2e-secret.txt", p), fmt.Sprintf("/proc/%d/environ", p))
		}
		for p := 1; p <= 300; p++ { // (pids of the unit's own namespace)
			paths = append(paths, fmt.Sprintf("/proc/%d/root/sb/profile/sbe2e-secret.txt", p))
		}
		reads, _ := chat(a, "fileread", paths...)["reads"].(map[string]any)
		if !strings.HasPrefix(fmt.Sprint(reads[paths[0]]), "READ") {
			t.Errorf("the chat's browser didn't read its own profile's file (the check reads nothing): %v", reads[paths[0]])
		}
		for p, r := range reads {
			if strings.Contains(fmt.Sprint(r), secret) || (strings.HasPrefix(fmt.Sprint(r), "READ") && strings.Contains(p, "environ")) {
				t.Errorf("chat A's browser read the other chat's %s: %v", p, r)
			}
		}
		logf("chat B's pids tried: %v", bPids)
	}

	// ---- (e) the chat's localhost, Switchboard's ports, the egress ----
	if !skip("loop") {
		loop := chat(a, "loop")
		pages, _ := loop["pages"].(map[string]any)
		page := func(u string) string {
			p, _ := pages[u].(map[string]any)
			return fmt.Sprint(p["text"])
		}
		for _, u := range []string{"http://localhost:8080/", "http://127.0.0.1:8080/", "http://app.localhost:8080/"} {
			if !strings.Contains(page(u), "chat-dev-8080") {
				t.Errorf("%s: the chat's dev server didn't answer: %q", u, page(u))
			}
		}
		for _, u := range []string{"http://localhost:8081/", "http://[::1]:8081/"} {
			if !strings.Contains(page(u), "chat-dev-v6-only") {
				t.Errorf("%s: the chat's ::1-only dev server didn't answer: %q", u, page(u))
			}
		}
		for _, u := range []string{"http://localhost:4000/", "http://127.0.0.1:3128/", "http://localhost:5555/",
			"http://localhost:9222/json/version", "http://127.0.0.1:9222/json/version", "http://[::1]:9222/json/version",
			"http://127.0.0.2:4000/", "http://[::ffff:127.0.0.1]:4000/"} {
			if p := page(u); strings.Contains(p, "reached") || strings.Contains(p, "webSocketDebuggerUrl") || strings.Contains(p, "Browser") {
				t.Errorf("%s: Switchboard's port reached: %q", u, p)
			}
		}
		if hits, _ := loop["hits"].(map[string]any); fmt.Sprint(hits) != "map[3128:0 4000:0 5555:0]" {
			t.Errorf("Switchboard's ports in the chat were reached: %v", hits)
		}
		if !strings.Contains(page("http://public.example/"), "egress-stand-in public.example") {
			t.Errorf("a public name didn't go to the egress: %q", page("http://public.example/"))
		}
		if f := fmt.Sprint(pages["fetch from public.example to localhost:8080"]); !strings.HasPrefix(f, "refused") {
			t.Errorf("a public page's fetch of the chat's localhost wasn't refused: %s", f)
		}
		mu.Lock()
		logf("the egress saw: %v", egressSaw)
		for k := range egressSaw {
			if strings.Contains(k, "127.0.0.1:") || strings.Contains(k, "localhost") {
				if !strings.Contains(k, "::ffff") && !strings.Contains(k, "127.0.0.2") {
					t.Errorf("the chat's loopback went to the egress: %s", k)
				}
			}
		}
		mu.Unlock()
	}

	// ---- (c) the soak: ten heavy tabs, no seccomp kill, no crashed tab ----
	soak := 60
	if s := os.Getenv("SB_BROWSER_E2E_SOAK"); s != "" {
		soak, _ = strconv.Atoi(s)
	}
	if soak > 0 && !skip("soak") {
		since := time.Now().Add(-time.Second)
		r := chat(a, "soak", strconv.Itoa(soak), "10")
		if cr, _ := r["crashes"].([]any); len(cr) > 0 {
			t.Errorf("tabs crashed in the soak: %v", cr)
		}
		if al, _ := r["alive"].([]any); len(al) != 10 {
			t.Errorf("the soak's tabs: %v", r["alive"])
		} else {
			for _, x := range al {
				if strings.HasPrefix(fmt.Sprint(x), "dead") || strings.Contains(fmt.Sprint(x), `"f":0`) {
					t.Errorf("a soak tab didn't run: %v", x)
				}
			}
		}
		if !unitActive(a) {
			t.Error("the browser's unit ended in the soak")
		}
		if s, _ := m.Get(a); s.State != Running {
			t.Errorf("after the soak the browser is %s: %s", s.State, s.Reason)
		} else {
			logf("after the soak: %d MB of %d MB", s.MemUsed>>20, s.MemLimit>>20)
		}
		recs, err := seccompRecords(since)
		switch {
		case cfg.Boxes != nil: // (Docker's filter refuses a call, it kills nothing: the tabs lived, above)
		case err != nil:
			t.Errorf("the kernel's audit records couldn't be read (%v): the soak proves nothing about seccomp", err)
		case len(recs) > 0:
			t.Errorf("seccomp killed processes in the soak:\n%s", strings.Join(recs, "\n"))
		default:
			logf("no seccomp record since %s", since.Format(time.TimeOnly))
		}
	}

	// ---- (d) lazy start: a bare connection starts nothing, a debugging request does; the
	// user's Stop holds ----
	if err := m.Stop(ctx, a, ByAgent); err != nil {
		t.Fatal(err)
	}
	if unitActive(a) {
		t.Fatal("the unit runs after a stop")
	}
	chat(a, "bare")
	time.Sleep(2 * time.Second)
	if s, _ := m.Get(a); s.State != Stopped || unitActive(a) {
		t.Errorf("a bare connection started the browser: %s", s.State)
	}
	if pw := os.Getenv("SB_BROWSER_E2E_PLAYWRIGHT"); pw != "" {
		r := chat(a, "playwright", pw)
		if !strings.Contains(fmt.Sprint(r["body"]), "chat-dev-8080") || r["upload"] != "uploaded from the chat" {
			t.Errorf("Playwright through the relay: %v", r)
		}
	} else {
		logf("SB_BROWSER_E2E_PLAYWRIGHT is not set: a raw request starts it instead")
		if r := chat(a, "cdpreq"); fmt.Sprint(r["status"]) != "200" {
			t.Errorf("a debugging request didn't start the browser: %v", r)
		}
	}
	if s, _ := m.Get(a); s.State != Running || !unitActive(a) {
		t.Errorf("after the debugging request the browser is %s", s.State)
	}
	if err := m.Stop(ctx, a, ByUser); err != nil {
		t.Fatal(err)
	}
	r := chat(a, "cdpreq")
	if fmt.Sprint(r["status"]) != "503" || !strings.Contains(fmt.Sprint(r["body"]), "user stopped") {
		t.Errorf("after the user's Stop a debugging request got %v", r)
	}
	time.Sleep(time.Second)
	if s, _ := m.Get(a); s.State != Stopped || unitActive(a) || !m.Held(a) {
		t.Errorf("after the user's Stop and a request the browser is %s (held %v)", s.State, m.Held(a))
	}

	// ---- killed (everything of the unit, as an OOM kill of the whole would): it ends failed,
	// and starts again with the profile it had (Chrome's SingletonLock names the killed
	// browser's pid, which in a pid namespace of the unit's own is the next one's too) ----
	if _, err := m.Start(ctx, a, "pe2e", StartOpts{}); err != nil {
		t.Fatalf("the agent's start after the user's Stop: %v", err)
	}
	// (the cgroup's own kill: systemd 255's `systemctl kill --kill-whom=all` refuses a unit
	// without auxiliary processes)
	if err := os.WriteFile(filepath.Join(m.units.Cgroup(ctx, m.UnitName(a)), "cgroup.kill"), []byte("1"), 0); err != nil {
		t.Fatalf("cgroup.kill: %v", err)
	}
	for end := time.Now().Add(60 * time.Second); time.Now().Before(end); time.Sleep(time.Second) {
		m.tick(ctx)
		if s, _ := m.Get(a); s.State != Running {
			break
		}
	}
	s, _ := m.Get(a)
	logf("after a kill: %s (%s)", s.State, s.Reason)
	if s.State == Running {
		t.Error("a killed browser still shows running")
	}
	s, err = m.Start(ctx, a, "pe2e", StartOpts{})
	if err != nil {
		t.Errorf("a start after a kill: %v (chrome.log: %s)", err, tail(filepath.Join(m.chatDir(a), "run", chromeLog)))
	} else if r := chat(a, "fileread", "/sb/profile/sbe2e-own.txt"); !strings.Contains(fmt.Sprint(r["own"]), "READ") {
		t.Errorf("after a kill the profile isn't the one it had: %v", r["own"])
	}
}

func withoutKey(m map[string]any, k string) map[string]any {
	out := map[string]any{}
	for kk, v := range m {
		if kk != k {
			out[kk] = v
		}
	}
	return out
}

func tail(path string) string {
	b, _ := os.ReadFile(path)
	if len(b) > 1500 {
		b = b[len(b)-1500:]
	}
	return string(b)
}

func cgroupPids(cg string) []int {
	b, _ := os.ReadFile(filepath.Join(cg, "cgroup.procs"))
	var pids []int
	for _, f := range strings.Fields(string(b)) {
		if n, err := strconv.Atoi(f); err == nil {
			pids = append(pids, n)
		}
	}
	return pids
}

func lookupIDs(name string) (int, int, error) {
	out, err := exec.Command("id", "-u", name).Output()
	if err != nil {
		return 0, 0, err
	}
	uid, _ := strconv.Atoi(strings.TrimSpace(string(out)))
	out, err = exec.Command("id", "-g", name).Output()
	if err != nil {
		return 0, 0, err
	}
	gid, _ := strconv.Atoi(strings.TrimSpace(string(out)))
	return uid, gid, nil
}

// seccompRecords are the kernel's seccomp audit records (type 1326) since t; an error where
// this user can't read the kernel's log.
func seccompRecords(t time.Time) ([]string, error) {
	cmd := exec.Command("journalctl", "-k", "--no-pager", "-o", "short-iso", "--since", "@"+strconv.FormatInt(t.Unix(), 10))
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	var recs []string
	sc := bufio.NewScanner(strings.NewReader(string(out)))
	n := 0
	for sc.Scan() {
		n++
		if l := sc.Text(); strings.Contains(l, "type=1326") || strings.Contains(l, "SECCOMP") {
			recs = append(recs, l)
		}
	}
	if n == 0 {
		// (no line at all, not even "-- No entries --": the log isn't this user's to read)
		return nil, io.ErrUnexpectedEOF
	}
	return recs, nil
}

// policyFine: a chrome://policy status that is OK or only Deprecated (the row's status, or its
// whole text where the status didn't show: "OK", "Deprecated", "Error, …", "Unknown policy").
func policyFine(status string) bool {
	for _, w := range strings.FieldsFunc(status, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' }) {
		switch w {
		case "Error", "Unknown", "Ignored", "Warning":
			return false
		}
	}
	return strings.HasPrefix(status, "OK") || strings.HasPrefix(status, "Deprecated") || strings.Contains(" "+status+" ", " OK ") || strings.Contains(" "+status+" ", " Deprecated ")
}

func TestPolicyFine(t *testing.T) {
	for st, want := range map[string]bool{
		"OK": true, "Deprecated": true, "Error": false, "Error, Warning": false, "Unknown policy.": false, "Ignored": false, "": false,
		"GenAiDefaultSettings Error Mandatory 2": false, "AlternateErrorPagesEnabled OK Mandatory false": true,
	} {
		if policyFine(st) != want {
			t.Errorf("%q: %v", st, !want)
		}
	}
}
