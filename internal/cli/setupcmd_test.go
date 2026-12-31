package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/setup"
	"github.com/Sh1d0w/switchboard-core/internal/setup/setuptest"
	"github.com/Sh1d0w/switchboard-core/internal/ui"
)

type run struct {
	code           int
	stdout, stderr string
	took           time.Duration
}

// setupIn runs `swbctl setup args…` in a sandbox with stdin as given (a pipe: no terminal).
func setupIn(t *testing.T, sb *setuptest.Sandbox, stdin string, closeStdin bool, args ...string) run {
	t.Helper()
	inR, inW, _ := os.Pipe()
	out, _ := os.CreateTemp(t.TempDir(), "out")
	errf, _ := os.CreateTemp(t.TempDir(), "err")
	go func() {
		inW.WriteString(stdin)
		if closeStdin {
			inW.Close()
		}
	}()
	t.Cleanup(func() { inW.Close() })
	deps := setup.Deps{Env: sb.Env(), Host: setup.OSHost{}, SelfArch: runtime.GOARCH, PollEvery: time.Hour,
		CacheDir: sb.Home + "/.cache/switchboard/releases", SSHHosts: func() []string { return nil }}
	start := time.Now()
	code := runSetup(context.Background(), &Env{Stdin: inR, Stdout: out, Stderr: errf, Getenv: func(string) string { return "" }}, args, setupHooks{deps: &deps, signals: make(chan os.Signal)})
	took := time.Since(start)
	o, _ := os.ReadFile(out.Name())
	e, _ := os.ReadFile(errf.Name())
	return run{code, string(o), string(e), took}
}

// No terminal and nothing on stdin: it doesn't hang; exit 2 within 5 s naming the flag.
func TestNoTerminalNoHang(t *testing.T) {
	sb := setuptest.New(t)
	for _, c := range []struct {
		args []string
		flag string
	}{
		{[]string{"server", "me@box"}, "--network"},
		{[]string{"server"}, "--here or <ssh-target>"},
		{[]string{}, "server --here, server <ssh-target> or machine <ssh-target>"},
		{[]string{"machine", "box", "--network", "tailscale"}, "--server"},
		{[]string{"machine", "box", "--network", "tailscale", "--server", "https://sb.example.com"}, "--token-stdin"},
	} {
		r := setupIn(t, sb, "", true, c.args...)
		if r.code != ui.ExitUsage || r.took > 5*time.Second || !strings.Contains(r.stderr, "pass "+c.flag) {
			t.Errorf("%v: exit %d in %v:\n%s%s", c.args, r.code, r.took, r.stdout, r.stderr)
		}
		if strings.Contains(r.stdout+r.stderr, "\x1b") {
			t.Errorf("%v: escapes without a terminal", c.args)
		}
	}
	if sb.Log("ssh") != "" {
		t.Fatal("ssh ran")
	}
}

func TestJSONSchemaRefused(t *testing.T) {
	sb := setuptest.New(t)
	r := setupIn(t, sb, "", true, "server", "me@box", "--json", "--schema", "2")
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	if r.code != ui.ExitUsage || len(lines) != 2 || !strings.Contains(lines[1], `"type":"error"`) || !strings.Contains(lines[1], "schema 1, not 2") || !strings.Contains(r.stderr, "usage:") {
		t.Fatalf("exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	var hello map[string]any
	if json.Unmarshal([]byte(lines[0]), &hello) != nil || hello["type"] != "hello" || hello["schema"] != 1.0 {
		t.Fatalf("hello %s", lines[0])
	}
}

const sudoScenario = `IFS= read -r pw
echo "@step os ok Linux, x86_64"
if [ -z "$pw" ]; then echo "@need sudo"; exit 10; fi
printf '%s' "$pw" > "$SB_FAKE/got-password"
echo "@step install ok Running 0.2.0"
echo "@result url=http://127.0.0.1:7777"
echo "@result network=local"
`

// --json: the sudo password comes as an NDJSON line on stdin when the need is asked.
func TestJSONSudoOverStdin(t *testing.T) {
	sb := setuptest.New(t)
	sb.NativeCPU(t)
	sb.Scenario(t, sudoScenario)
	inR, inW, _ := os.Pipe()
	outR, outW, _ := os.Pipe()
	errf, _ := os.CreateTemp(t.TempDir(), "err")
	deps := setup.Deps{Env: sb.Env(), Host: setup.OSHost{}, SelfArch: runtime.GOARCH, PollEvery: time.Hour, CacheDir: sb.Home + "/c", SSHHosts: func() []string { return nil }}
	done := make(chan int, 1)
	go func() {
		defer outW.Close()
		done <- runSetup(context.Background(), &Env{Stdin: inR, Stdout: outW, Stderr: errf, Getenv: func(string) string { return "" }}, []string{"--json", "server", "me@box", "--network", "local"}, setupHooks{deps: &deps, signals: make(chan os.Signal)})
	}()
	var lines []string
	sc := bufio.NewScanner(outR)
	for sc.Scan() {
		lines = append(lines, sc.Text())
		var ev map[string]any
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatalf("not JSON: %s", sc.Text())
		}
		if ev["type"] == "need" && ev["what"] == "sudo" {
			inW.WriteString(`{"type":"sudo","password":"s3cret pw"}` + "\n")
		}
	}
	if code := <-done; code != 0 {
		e, _ := os.ReadFile(errf.Name())
		t.Fatalf("exit %d\n%s\n%s", code, strings.Join(lines, "\n"), e)
	}
	if sb.Read("fake/got-password") != "s3cret pw" {
		t.Fatalf("password %q", sb.Read("fake/got-password"))
	}
	if strings.Contains(strings.Join(lines, "\n"), "s3cret") || strings.Contains(sb.Logs(), "s3cret") {
		t.Fatal("the password was echoed or on a command line")
	}
	if !strings.Contains(lines[len(lines)-1], `"type":"done"`) {
		t.Fatalf("last line %s", lines[len(lines)-1])
	}
}

// --sudo-stdin: one line on stdin, read before anything runs; the view is plain.
func TestSudoStdinFlag(t *testing.T) {
	sb := setuptest.New(t)
	sb.NativeCPU(t)
	sb.Scenario(t, sudoScenario)
	r := setupIn(t, sb, "pw from stdin\nnot read\n", false, "server", "me@box", "--network", "local", "--sudo-stdin")
	if r.code != 0 || sb.Read("fake/got-password") != "pw from stdin" {
		t.Fatalf("exit %d %q\n%s%s", r.code, sb.Read("fake/got-password"), r.stdout, r.stderr)
	}
	if !strings.Contains(r.stdout, "Switchboard is ready: http://127.0.0.1:7777") {
		t.Fatalf("%s", r.stdout)
	}
	if n := strings.Count(sb.Log("ssh"), "then exec setsid -w sh -c \"$w\" sh server"); n != 1 {
		t.Fatalf("ran %d times: with --sudo-stdin the password goes on the first run", n)
	}
}

func TestUsage(t *testing.T) {
	sb := setuptest.New(t)
	r := setupIn(t, sb, "", true, "server", "me@box", "extra")
	if r.code != ui.ExitUsage || !strings.Contains(r.stderr, "too many arguments") || strings.Count(r.stderr, "usage:") != 1 {
		t.Fatalf("%d\n%s", r.code, r.stderr)
	}
}

// --name N, against the server at SB_ADDR: its address for machines (GET /whoami, nothing
// made), the machine made (POST /machines, as `machine add`) with its one-time token, the
// server's address and plain_ok, and removed again at once (DELETE …?force=1).
func TestMachineTokenFromTheAPI(t *testing.T) {
	var got map[string]any
	var calls []string
	fakeServer(t, "1-2", `{"version":"0.2.0","api":2,"api_min":1}`, func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.RequestURI())
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/whoami":
			fmt.Fprint(w, `{"version":"0.2.0","url":"http://10.8.0.1:7777"}`)
		case "POST /api/v1/machines":
			json.NewDecoder(r.Body).Decode(&got)
			fmt.Fprint(w, `{"machine":{"id":"mc_1"},"token":"sbm_tok","install":"curl …","server":"http://10.8.0.1:7777","plain_ok":true}`)
		case "DELETE /api/v1/machines/mc_1":
			fmt.Fprint(w, `{"removed":true}`)
		default:
			http.NotFound(w, r)
		}
	})
	if u, err := (apiTokens{}).ServerURL(context.Background()); err != nil || u != "http://10.8.0.1:7777" {
		t.Fatalf("server %q %v", u, err)
	}
	m, err := apiTokens{}.MachineToken(context.Background(), "pool-1", "")
	if err != nil || m.ID != "mc_1" || m.Server != "http://10.8.0.1:7777" || string(m.Token) != "sbm_tok" || !m.PlainOK || got["name"] != "pool-1" {
		t.Fatalf("%+v %v (sent %v)", m, err, got)
	}
	if err := (apiTokens{}).RemoveMachine(context.Background(), "mc_1"); err != nil {
		t.Fatal(err)
	}
	if want := "GET /api/v1/whoami, POST /api/v1/machines, DELETE /api/v1/machines/mc_1?force=1"; strings.Join(calls, ", ") != want {
		t.Fatalf("calls: %v", calls)
	}
	// the calls end with their ctx (the setup gives each its own limit)
	done, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := (apiTokens{}).MachineToken(done, "pool-3", ""); err == nil {
		t.Fatal("MachineToken ignored its ctx")
	}
	if err := (apiTokens{}).RemoveMachine(done, "mc_1"); err == nil {
		t.Fatal("RemoveMachine ignored its ctx")
	}
	// a server that gives no token: an error, not an empty token
	fakeServer(t, "1-2", `{"version":"0.2.0","api":2,"api_min":1}`, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"machine":{"id":"mc_2"}}`)
	})
	if _, err := (apiTokens{}).MachineToken(context.Background(), "pool-2", ""); err == nil || !strings.Contains(err.Error(), "no machine token") {
		t.Fatalf("no token: %v", err)
	}
}

// The server wants the machine approved: MachineToken says so without raising anything,
// ApproveMachine raises the card for the request MachineToken then sends, and what it says goes
// to the setup's view, never to stdout (the --json stream).
func TestMachineTokenApproved(t *testing.T) {
	out := quietConfirm(t)
	var card raised
	made := 0
	fakeServer(t, "1-2", `{"version":"0.2.0","api":2,"api_min":1}`, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch r.Method + " " + r.URL.Path {
		case "POST /api/v1/machines", "DELETE /api/v1/machines/mc_1":
			if r.Header.Get("X-Switchboard-Confirm") == "" {
				w.WriteHeader(http.StatusConflict)
				fmt.Fprint(w, `{"error":"confirm_required"}`)
				return
			}
			if card.Method != r.Method || card.Path != r.URL.RequestURI() || card.Body != shaOf(body) {
				t.Errorf("%s %s %s sent on the confirmation of %+v", r.Method, r.URL.RequestURI(), body, card)
			}
			made++
			fmt.Fprint(w, `{"machine":{"id":"mc_1"},"token":"sbm_tok","server":"http://10.8.0.1:7777"}`)
		case "POST /api/v1/auth/confirmations":
			json.Unmarshal(body, &card)
			w.WriteHeader(201)
			fmt.Fprint(w, `{"confirmation_id":"cf1"}`)
		case "GET /api/v1/auth/confirmations/cf1":
			fmt.Fprint(w, `{"status":"approved"}`)
		case "POST /api/v1/auth/confirm":
			json.Unmarshal(body, &card)
			w.WriteHeader(201)
			fmt.Fprint(w, `{"token":"sbd_x"}`)
		default:
			http.NotFound(w, r)
		}
	})
	ctx := context.Background()
	if _, err := (apiTokens{}).MachineToken(ctx, "pool-1", ""); !errors.Is(err, setup.ErrNeedsApproval) || card.Path != "" {
		t.Fatalf("unapproved: %v (raised %+v)", err, card)
	}
	var said []string
	cred, err := apiTokens{}.ApproveMachine(ctx, "pool-1", func(s string) { said = append(said, s) })
	if err != nil || cred != "cf1" || len(said) != 1 || !strings.Contains(said[0], "approve it on another Owner device") {
		t.Fatalf("approval %q %v, said %q", cred, err, said)
	}
	if m, err := (apiTokens{}).MachineToken(ctx, "pool-1", cred); err != nil || m.ID != "mc_1" || made != 1 {
		t.Fatalf("approved: %+v %v, made %d", m, err, made)
	}
	// taking it back after a failed setup: at once with the bootstrap secret, else said
	card = raised{}
	if err := (apiTokens{}).RemoveMachine(ctx, "mc_1"); err == nil || card.Path != "" {
		t.Errorf("removal without a secret: %v (raised %+v), want an error at once", err, card)
	}
	t.Setenv("SWB_CONFIRM_SECRET", "SBO-X")
	if err := (apiTokens{}).RemoveMachine(ctx, "mc_1"); err != nil || made != 2 {
		t.Errorf("removal with the secret: %v", err)
	}
	if out.Len() != 0 {
		t.Errorf("on stdout: %q", out)
	}
}

// Stopped while the approval waits: the card is taken off the other devices.
func TestApproveMachineStoppedCancelsCard(t *testing.T) {
	quietConfirm(t)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	cancelled := 0
	fakeServer(t, "1-2", `{"version":"0.2.0","api":2,"api_min":1}`, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /api/v1/auth/confirmations":
			w.WriteHeader(201)
			fmt.Fprint(w, `{"confirmation_id":"cf1"}`)
		case "GET /api/v1/auth/confirmations/cf1":
			stop()
			fmt.Fprint(w, `{"status":"pending"}`)
		case "DELETE /api/v1/auth/confirmations/cf1":
			cancelled++
			fmt.Fprint(w, `{"ok":true}`)
		default:
			http.NotFound(w, r)
		}
	})
	if _, err := (apiTokens{}).ApproveMachine(ctx, "pool-1", func(string) {}); err == nil {
		t.Fatal("stopped, but approved")
	}
	if cancelled != 1 {
		t.Fatalf("the card was cancelled %d times, want 1", cancelled)
	}
}

// SIGQUIT leaves at once with 131 (the stream says where it stopped); the signal goroutine
// ends with the run (nothing listens on the channel afterwards).
func TestSetupSIGQUIT(t *testing.T) {
	sb := setuptest.New(t)
	sb.NativeCPU(t)
	sb.Scenario(t, `IFS= read -r pw; echo "@step os ok Linux"; echo "@step docker run Docker"; sleep 30`)
	inR, inW, _ := os.Pipe()
	defer inW.Close()
	outR, outW, _ := os.Pipe()
	errf, _ := os.CreateTemp(t.TempDir(), "err")
	deps := setup.Deps{Env: sb.Env(), Host: setup.OSHost{}, SelfArch: runtime.GOARCH, PollEvery: time.Hour, CacheDir: sb.Home + "/c", SSHHosts: func() []string { return nil }}
	sigs := make(chan os.Signal)
	done := make(chan int, 1)
	go func() {
		defer outW.Close()
		done <- runSetup(context.Background(), &Env{Stdin: inR, Stdout: outW, Stderr: errf, Getenv: func(string) string { return "" }},
			[]string{"--json", "--yes", "server", "me@box", "--network", "local"}, setupHooks{deps: &deps, signals: sigs})
	}()
	sc := bufio.NewScanner(outR)
	for sc.Scan() {
		if strings.Contains(sc.Text(), `"id":"docker","state":"run"`) {
			sigs <- syscall.SIGQUIT
		}
	}
	if code := <-done; code != 131 {
		t.Fatalf("exit %d", code)
	}
	for i := 0; ; i++ {
		select {
		case sigs <- os.Interrupt: // (still listening: it is on its way out)
			if i > 100 {
				t.Fatal("the signal goroutine outlived the run")
			}
			time.Sleep(10 * time.Millisecond)
			continue
		default:
		}
		break
	}
}

// SIGHUP (the terminal closed, the connection dropped): the script gets to clean up, and nothing
// waits for a view no one sees.
func TestSetupSIGHUP(t *testing.T) {
	sb := setuptest.New(t)
	sb.NativeCPU(t)
	t.Setenv("HOME", sb.Home)
	runPID := filepath.Join(sb.Home, setup.RemoteDir, setup.RunPID)
	sb.WriteBin(t, "docker", "#!/bin/sh\nexec sleep 60\n") // (the step it is stopped at)
	inR, inW, _ := os.Pipe()
	defer inW.Close()
	fmt.Fprintln(inW, `{"type":"secrets","sudo":"","machine_token":"sbm_`+strings.Repeat("a", 64)+`"}`)
	outR, outW, _ := os.Pipe()
	errf, _ := os.CreateTemp(t.TempDir(), "err")
	deps := setup.Deps{Env: sb.Env(), Host: setup.OSHost{}, SelfArch: runtime.GOARCH, PollEvery: time.Hour, CacheDir: sb.Home + "/c", SSHHosts: func() []string { return nil }}
	sigs := make(chan os.Signal, 1)
	done := make(chan int, 1)
	go func() {
		defer outW.Close()
		done <- runSetup(context.Background(), &Env{Stdin: inR, Stdout: outW, Stderr: errf, Getenv: func(string) string { return "" }},
			[]string{"--json", "--yes", "machine", "--here", "--server", "https://sb.example.com"}, setupHooks{deps: &deps, signals: sigs})
	}()
	var out strings.Builder
	sc := bufio.NewScanner(outR)
	for sc.Scan() {
		out.WriteString(sc.Text() + "\n")
		if strings.Contains(sc.Text(), `"id":"docker","state":"run"`) {
			if _, err := os.Stat(runPID); err != nil {
				t.Error(err)
			}
			sigs <- syscall.SIGHUP
		}
	}
	if code := <-done; code != ExitInterrupted {
		t.Fatalf("exit %d\n%s", code, out.String())
	}
	if _, err := os.Stat(runPID); !os.IsNotExist(err) {
		t.Errorf("the script was killed before it cleaned up\n%s", out.String())
	}
}

// --name with --token-stdin is a usage error even when the token line is empty; under --json a
// missing secret names its stdin line, never --sudo-stdin or --token-stdin.
func TestSetupNameAndJSONMessages(t *testing.T) {
	sb := setuptest.New(t)
	r := setupIn(t, sb, "\n", true, "machine", "pool-1", "--name", "pool-1", "--network", "tailscale", "--token-stdin", "--yes")
	if r.code != 2 || !strings.Contains(r.stdout+r.stderr, "not both") || sb.Log("ssh") != "" {
		t.Fatalf("exit %d\nout: %q\nerr: %q", r.code, r.stdout, r.stderr)
	}
	r = setupIn(t, sb, "", true, "--json", "--yes", "machine", "pool-1", "--network", "tailscale", "--server", "https://sb.example.com")
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	var last struct{ Type, Message string }
	json.Unmarshal([]byte(lines[len(lines)-1]), &last)
	// (the need's "flag" field still names --token-stdin: the protocol's flag column)
	if r.code != 2 || last.Type != "error" || !strings.HasSuffix(last.Message, `pass machine_token in a {"type":"secrets"} line on stdin`) || strings.Contains(last.Message, "-stdin") {
		t.Fatalf("exit %d\nout: %q\nerr: %q", r.code, r.stdout, r.stderr)
	}
}
