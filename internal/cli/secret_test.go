package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

// fakeSecrets sets what stdin holds and whether it's a terminal, and captures the prompts and
// warnings.
func fakeSecrets(t *testing.T, stdin string, tty bool, typed string) *bytes.Buffer {
	t.Helper()
	oldIn, oldOut, oldTTY, oldErrTTY, oldHidden := secretIn, secretOut, stdinTerminal, stderrTerminal, readHidden
	var out bytes.Buffer
	secretIn, secretOut = strings.NewReader(stdin), &out
	stdinTerminal = func() bool { return tty }
	stderrTerminal = func() bool { return tty }
	readHidden = func() (string, error) {
		if !tty {
			t.Error("asked without a terminal")
		}
		return typed, nil
	}
	t.Cleanup(func() {
		secretIn, secretOut, stdinTerminal, stderrTerminal, readHidden = oldIn, oldOut, oldTTY, oldErrTTY, oldHidden
	})
	return &out
}

// capture records the JSON bodies the commands send.
func capture(t *testing.T) *[]map[string]any {
	var bodies []map[string]any
	fakeServer(t, "1-2", `{}`, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		bodies = append(bodies, m)
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/providers"):
			fmt.Fprint(w, `{"provider":{"id":"p1"},"models":[]}`)
		case strings.HasPrefix(r.URL.Path, "/api/v1/mcp"):
			fmt.Fprint(w, `{"id":"m1","slug":"x","status":"ok"}`)
		default:
			fmt.Fprint(w, `{}`)
		}
	})
	return &bodies
}

func TestProviderKey(t *testing.T) {
	for _, c := range []struct {
		name, stdin, typed string
		tty                bool
		args               []string
		want               string
		warned, prompted   bool
	}{
		{"asked on a terminal", "", "sk-typed", true, []string{"add", "p", "http://x/v1"}, "sk-typed", false, true},
		{"empty on a terminal: none", "", "", true, []string{"add", "p", "http://x/v1"}, "", false, true},
		{"from stdin", "sk-stdin\n", "", false, []string{"add", "p", "http://x/v1", "--key-stdin"}, "sk-stdin", false, false},
		{"stdin without a newline", "sk-eof", "", false, []string{"add", "p", "--kind", "anthropic", "--key-stdin"}, "sk-eof", false, false},
		{"--key still works, warned", "", "", true, []string{"add", "p", "http://x/v1", "--key", "sk-argv"}, "sk-argv", true, false},
		{"no terminal, nothing: none, as before", "", "", false, []string{"add", "p", "http://x/v1"}, "", false, false},
	} {
		out := fakeSecrets(t, c.stdin, c.tty, c.typed)
		bodies := capture(t)
		if err := providerCmd(c.args); err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if len(*bodies) == 0 || (*bodies)[len(*bodies)-1]["api_key"] != c.want {
			t.Errorf("%s: sent %v, want key %q", c.name, *bodies, c.want)
		}
		if got := strings.Contains(out.String(), "warning: --key puts the secret in your shell history"); got != c.warned {
			t.Errorf("%s: warned %v (%q)", c.name, got, out)
		}
		if got := strings.Contains(out.String(), "API key for p"); got != c.prompted {
			t.Errorf("%s: prompted %v (%q)", c.name, got, out)
		}
		if strings.Contains(out.String(), c.want) && c.want != "" && !c.warned {
			t.Errorf("%s: the key was echoed: %q", c.name, out)
		}
	}
	fakeSecrets(t, "x\n", false, "")
	capture(t)
	if err := providerCmd([]string{"add", "p", "--key", "a", "--key-stdin"}); err == nil {
		t.Error("--key with --key-stdin was taken")
	}
}

func TestMcpKey(t *testing.T) {
	out := fakeSecrets(t, "", true, "tok-typed")
	bodies := capture(t)
	if err := mcpCmd([]string{"add", "jira", "https://mcp.example/x"}); err != nil {
		t.Fatal(err)
	}
	h, _ := (*bodies)[0]["header"].(map[string]any)
	if (*bodies)[0]["auth"] != "header" || h["value"] != "tok-typed" {
		t.Errorf("sent %v", (*bodies)[0])
	}
	if strings.Contains(out.String(), "tok-typed") {
		t.Errorf("echoed: %q", out)
	}
	// --key-stdin
	fakeSecrets(t, "tok-stdin\n", false, "")
	bodies = capture(t)
	if err := mcpCmd([]string{"add", "jira", "https://mcp.example/x", "--key-stdin"}); err != nil {
		t.Fatal(err)
	}
	if h, _ := (*bodies)[0]["header"].(map[string]any); h["value"] != "tok-stdin" {
		t.Errorf("sent %v", (*bodies)[0])
	}
	// --none and --oauth don't ask
	fakeSecrets(t, "", false, "")
	bodies = capture(t)
	for _, f := range []string{"--none", "--oauth"} {
		if err := mcpCmd([]string{"add", "x", "https://mcp.example/x", f}); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
	// nothing chosen, no terminal: a usage error, nothing sent
	n := len(*bodies)
	if err := mcpCmd([]string{"add", "x", "https://mcp.example/x"}); err == nil || exitCode(err, io.Discard) != ExitUsage {
		t.Errorf("no choice: %v", err)
	}
	// nothing typed at the prompt: the same
	fakeSecrets(t, "", true, "")
	if err := mcpCmd([]string{"add", "x", "https://mcp.example/x"}); err == nil {
		t.Error("an empty answer was taken")
	}
	if len(*bodies) != n {
		t.Error("sent without a choice")
	}
	// --key on argv: warned
	out = fakeSecrets(t, "", false, "")
	capture(t)
	_ = mcpCmd([]string{"add", "x", "https://mcp.example/x", "--key", "k"})
	if !strings.Contains(out.String(), "warning: --key") {
		t.Errorf("no warning: %q", out)
	}
	out = fakeSecrets(t, "", false, "")
	capture(t)
	_ = mcpCmd([]string{"add", "x", "https://mcp.example/x", "--oauth", "--client-id", "c", "--client-secret", "s"})
	if w := out.String(); !strings.Contains(w, "warning: --client-secret puts the secret") || !strings.Contains(w, "--client-secret-stdin") {
		t.Errorf("client secret warning: %q", w)
	}
}

func TestProjectSecretValue(t *testing.T) {
	fakeSecrets(t, "", true, "s3cret")
	bodies := capture(t)
	if err := projectCmd([]string{"secret", "p1", "TOKEN"}); err != nil {
		t.Fatal(err)
	}
	if (*bodies)[0]["value"] != "s3cret" || (*bodies)[0]["scope"] != "chat" {
		t.Errorf("sent %v", (*bodies)[0])
	}
	fakeSecrets(t, "from-stdin\n", false, "")
	bodies = capture(t)
	if err := projectCmd([]string{"secret", "p1", "TOKEN", "--value-stdin", "--scope", "build"}); err != nil {
		t.Fatal(err)
	}
	if (*bodies)[0]["value"] != "from-stdin" || (*bodies)[0]["scope"] != "build" {
		t.Errorf("sent %v", (*bodies)[0])
	}
	out := fakeSecrets(t, "", false, "")
	bodies = capture(t)
	if err := projectCmd([]string{"secret", "p1", "TOKEN", "argv-value"}); err != nil || (*bodies)[0]["value"] != "argv-value" || !strings.Contains(out.String(), "warning") {
		t.Errorf("argv value: %v %v %q", err, *bodies, out)
	}
	// several lines on stdin: all of them, one trailing newline dropped
	fakeSecrets(t, "-----BEGIN KEY-----\nabc\n-----END KEY-----\n", false, "")
	bodies = capture(t)
	if err := projectCmd([]string{"secret", "p1", "PEM", "--value-stdin"}); err != nil || (*bodies)[0]["value"] != "-----BEGIN KEY-----\nabc\n-----END KEY-----" {
		t.Errorf("several lines: %v %q", err, (*bodies)[0]["value"])
	}
	fakeSecrets(t, "", false, "")
	if err := projectCmd([]string{"secret", "p1", "TOKEN"}); exitCode(err, io.Discard) != ExitUsage {
		t.Errorf("no value and no terminal: %v", err)
	}
}

// Review fixes: a prompt only where it shows; --…-stdin on a terminal reads without echo; no
// silent cut at 1 MiB; an empty --key-stdin is an error; the OAuth client's secret off argv.
func TestSecretInputEdges(t *testing.T) {
	// stdin a terminal, stderr captured (make smoke's $(…)): exit 2 naming the flag, no prompt
	out := fakeSecrets(t, "", true, "typed")
	stderrTerminal = func() bool { return false }
	readHidden = func() (string, error) { t.Error("asked with stderr captured"); return "", nil }
	capture(t)
	err := providerCmd([]string{"add", "p", "http://x/v1"})
	if err == nil || exitCode(err, io.Discard) != ExitUsage || !strings.Contains(err.Error(), "--key-stdin") || out.Len() != 0 {
		t.Errorf("stderr not a terminal: %v %q", err, out)
	}
	// --key-stdin with stdin a terminal: read without echo (readHidden), not echoed back
	out = fakeSecrets(t, "", true, "sk-hidden")
	bodies := capture(t)
	if err := providerCmd([]string{"add", "p", "http://x/v1", "--key-stdin"}); err != nil {
		t.Fatal(err)
	}
	if (*bodies)[0]["api_key"] != "sk-hidden" || strings.Contains(out.String(), "sk-hidden") {
		t.Errorf("sent %v, printed %q", *bodies, out)
	}
	// an empty --key-stdin: an error, nothing sent
	fakeSecrets(t, "\n", false, "")
	bodies = capture(t)
	if err := providerCmd([]string{"add", "p", "http://x/v1", "--key-stdin"}); err == nil || len(*bodies) != 0 {
		t.Errorf("an empty key: %v %v", err, *bodies)
	}
	// over 1 MiB on stdin: an error, not a cut secret
	if _, err := readAll(strings.NewReader(strings.Repeat("x", maxSecret+1))); err == nil {
		t.Error("cut at 1 MiB silently")
	}
	if v, err := readAll(strings.NewReader(strings.Repeat("x", maxSecret))); err != nil || len(v) != maxSecret {
		t.Errorf("exactly 1 MiB: %v", err)
	}
	// the OAuth client's secret: from stdin, asked on a terminal, never needed on argv
	fakeSecrets(t, "cs-stdin\n", false, "")
	bodies = capture(t)
	if err := mcpCmd([]string{"add", "x", "https://mcp.example/x", "--client-id", "cid", "--client-secret-stdin"}); err != nil {
		t.Fatal(err)
	}
	if c, _ := (*bodies)[0]["client"].(map[string]any); c["id"] != "cid" || c["secret"] != "cs-stdin" || (*bodies)[0]["auth"] != "oauth" {
		t.Errorf("sent %v", (*bodies)[0])
	}
	out = fakeSecrets(t, "", true, "cs-typed")
	bodies = capture(t)
	if err := mcpCmd([]string{"add", "x", "https://mcp.example/x", "--client-id", "cid"}); err != nil {
		t.Fatal(err)
	}
	if c, _ := (*bodies)[0]["client"].(map[string]any); c["secret"] != "cs-typed" || !strings.Contains(out.String(), "Client secret for cid") {
		t.Errorf("sent %v, asked %q", (*bodies)[0], out)
	}
	fakeSecrets(t, "", false, "")
	bodies = capture(t)
	if err := mcpCmd([]string{"add", "x", "https://mcp.example/x", "--client-id", "cid"}); err != nil {
		t.Fatal(err)
	}
	if c, _ := (*bodies)[0]["client"].(map[string]any); c["secret"] != "" {
		t.Errorf("no terminal: %v", (*bodies)[0])
	}
	if err := mcpCmd([]string{"add", "x", "https://mcp.example/x", "--client-secret-stdin"}); err == nil {
		t.Error("a client secret without a client id")
	}
}
