package api

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// between returns script's text from the line starting with from up to (not including) the
// line starting with to (to "" : the end of from's line block, a blank line).
func between(t *testing.T, script, from, to string) string {
	t.Helper()
	i := strings.Index(script, from)
	if i < 0 {
		t.Fatalf("setup-host.sh: no %q", from)
	}
	j := strings.Index(script[i:], to)
	if j < 0 {
		t.Fatalf("setup-host.sh: no %q after %q", to, from)
	}
	return script[i : i+j]
}

// A computer signed into a tailnet with Tailnet Lock (or device approval) on isn't on it until
// a signing device signs it (an admin approves it): setup-host.sh waits for that, shows what to
// run on a signing device, and gives up after its tries. (The machine installer has no wait: a
// computer held back can't download it.)
func TestTailnetLockWait(t *testing.T) {
	b, err := os.ReadFile("../../scripts/setup-host.sh")
	if err != nil {
		t.Fatal(err)
	}
	script := string(b)
	helpers := between(t, script, "auth_url() {", "\npkg_install() {")
	wait := between(t, script, "  # Signed in isn't on the tailnet yet", `  NAME="$(tailscale status`)

	dir := t.TempDir()
	fns := filepath.Join(dir, "fns.sh")
	prelude := "step() { printf '@step %s %s %s\\n' \"$1\" \"$2\" \"$3\"; }; fail() { step \"$1\" fail \"$2\"; exit 1; }\n" +
		"NET=tailscale TMP=" + dir + "\n" + helpers
	if err := os.WriteFile(fns, []byte(prelude), 0o644); err != nil {
		t.Fatal(err)
	}
	nk, tl := strings.Repeat("ab", 32), strings.Repeat("cd", 32)
	// A fake tailscale, pretty-printed as the real one (keys of the signature and of peers are
	// 64 hex too, after the top-level ones). Locked out for the first $SIGN_AFTER looks at the
	// lock, waiting for approval for the first $APPROVE_AFTER looks at the status (counted
	// apart). MODE=old: no lock command; MODE=flaky: the lock gives no answer every other time;
	// MODE=nokeys: no top-level keys. "up" waits (as it does for an approval).
	fake := `#!/bin/sh
c="$COUNT.$1"; n=$(cat "$c" 2>/dev/null || echo 0); n=$((n + 1)); echo "$n" > "$c"
case "$1 $2" in
  "lock status")
    [ "$MODE" = old ] && { echo "unknown subcommand: lock" >&2; exit 1; }
    [ "$MODE" = flaky ] && [ $((n % 2)) = 0 ] && exit 1
    signed=false; [ "$n" -gt "$SIGN_AFTER" ] && signed=true
    top='  "PublicKey": "tlpub:` + tl + `",\n  "NodeKey": "nodekey:` + nk + `",\n'
    [ "$MODE" = nokeys ] && top=''
    printf '{\n  "SchemaVersion": "1",\n  "Enabled": %s,\n'"$top"'  "NodeKeySigned": %s,\n  "NodeKeySignature": {"SigKind": 1, "PublicKey": "tlpub:` + strings.Repeat("99", 32) + `", "KeyID": "x"},\n  "TrustedKeys": [{"Kind": "25519", "Public": "tlpub:` + strings.Repeat("88", 32) + `"}],\n  "VisiblePeers": [{"NodeKey": "nodekey:` + strings.Repeat("ee", 32) + `", "PublicKey": "tlpub:` + strings.Repeat("ff", 32) + `"}]\n}\n' "$ENABLED" "$signed" ;;
  "status --peers=false")
    state=NeedsMachineAuth; [ "$n" -gt "$APPROVE_AFTER" ] && state=Running
    printf '{\n  "BackendState": "%s"\n}\n' "$state" ;;
  "up "*|"up") exec sleep 30 ;;
esac
`
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "tailscale"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(script string, env ...string) string {
		t.Helper()
		for _, k := range []string{"lock", "status", "up"} {
			_ = os.Remove(filepath.Join(dir, "count."+k))
		}
		cmd := exec.Command("sh", "-c", "set -eu; . "+fns+"; sleep() { :; }; "+script)
		cmd.Env = append(os.Environ(), append([]string{"PATH=" + bin + ":" + os.Getenv("PATH"), "COUNT=" + filepath.Join(dir, "count"),
			"ENABLED=true", "SIGN_AFTER=3", "APPROVE_AFTER=3", "MODE="}, env...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v: %s", script, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	// the script's own wait after the sign-in: approval, then the app's @sign line, then on
	want := "@step tailscale run Waiting for an admin to approve this computer in Tailscale's admin console (Machines)\n" +
		"@step tailscale run Tailnet Lock is on: waiting for one of your signing devices to sign this computer\n" +
		"@sign nodekey:" + nk + " tlpub:" + tl + "\non"
	if got := run(wait+" echo on", "SIGN_AFTER=4"); got != want {
		t.Errorf("the script's wait:\n%s\nwant:\n%s", got, want)
	}
	if got := run(wait+" echo on", "ENABLED=false", "APPROVE_AFTER=0"); got != "on" {
		t.Errorf("an open tailnet: %q", got)
	}
	if got := run(wait+" echo on", "MODE=old", "APPROVE_AFTER=0"); got != "on" {
		t.Errorf("a Tailscale without Tailnet Lock (or Headscale): %q", got)
	}
	// never signed: it gives up, saying what to run
	if got := run(`wait_until() { "$2"; return 1; }; (`+wait+`) || echo gave up`, "SIGN_AFTER=100", "APPROVE_AFTER=0"); !strings.Contains(got, "@step tailscale fail This computer wasn't signed within 30 minutes. On a signing device run: tailscale lock sign nodekey:"+nk) {
		t.Errorf("never signed: %q", got)
	}

	// "tailscale up" waits through an approval: with_approval hands over to the wait above
	if got := run(`with_approval tailscale up && echo handed over`, "APPROVE_AFTER=100"); got != "handed over" {
		t.Errorf("approval during the sign-in: %q", got)
	}

	if got := run(`sign_command`); got != "nodekey:"+nk+" tlpub:"+tl {
		t.Errorf("sign command: %q", got)
	}
	if got := run(`echo "[$(sign_command)]"`, "MODE=nokeys"); got != "[]" {
		t.Errorf("without top-level keys, a peer's or the signature's was taken: %q", got)
	}
	if got := run(`wait_until 10 still_locked && echo signed; cat "$COUNT.lock"`); got != "signed\n4" {
		t.Errorf("waiting to be signed: %q", got)
	}
	if got := run(`wait_until 3 still_locked || echo gave up; cat "$COUNT.lock"`); got != "gave up\n3" {
		t.Errorf("never signed (3 looks): %q", got)
	}
	// no answer while waiting (the daemon restarting) is still locked, not signed
	if got := run(`lock_state; lock_state; still_locked && echo waits`, "MODE=flaky"); got != "locked\nunknown\nwaits" {
		t.Errorf("a missing answer while waiting: %q", got)
	}
	// right after the sign-in, "free" is asked twice and no answer three times
	if got := run(`locked_now || echo free; cat "$COUNT.lock"`, "ENABLED=false"); got != "free\n2" {
		t.Errorf("an open tailnet's looks: %q", got)
	}
	if got := run(`locked_now || echo free; cat "$COUNT.lock"`, "MODE=old"); got != "free\n3" {
		t.Errorf("an older Tailscale's looks: %q", got)
	}
}
