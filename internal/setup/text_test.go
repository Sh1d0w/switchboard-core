package setup_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/setup"
	"github.com/Sh1d0w/switchboard-core/internal/ui"
)

// What the other computer prints never puts an escape sequence on this terminal: an OSC 52
// clipboard write, a window title, CSI colours (7- and 8-bit), a bell.
const (
	osc52 = "\x1b]52;c;ZWNobyBwd25lZA==\x07"
	title = "\x1b]0;you have been owned\x1b\\"
	csi   = "\x1b[31m\u009b2J\x07\x7f"
)

func hasControl(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f || r >= 0x80 && r <= 0x9f })
}

func TestCleanAndParseLine(t *testing.T) {
	if got := setup.Clean("a" + osc52 + "b\tc" + title + csi + "\xff"); hasControl(got) || got != "a]52;c;ZWNobyBwd25lZA==b c]0;you have been owned\\[31m2J" {
		t.Fatalf("Clean: %q", got)
	}
	l := setup.ParseLine("@step docker ok Installed"+osc52+" Docker"+title, "")
	if l.Kind != "step" || hasControl(l.Text) || !strings.HasPrefix(l.Text, "Installed]52;") {
		t.Fatalf("%+v", l)
	}
	for _, line := range []string{
		"@auth https://login.tailscale.com/a/1" + osc52,
		"@auth https://login.tailscale.com/a/\x1b[2J",
		"@result url=http://x" + title,
	} {
		if l := setup.ParseLine(line, "https://hs.example.com"); l.Kind != "" {
			t.Errorf("%q parsed as %+v", line, l)
		}
	}
	if l := setup.ParseLine("@auth https://hs.example.com/register/x\x1b]0;t\x07", "https://hs.example.com"); l.Kind != "" {
		t.Errorf("a Headscale link with an escape: %+v", l)
	}
}

// The engine end to end: escapes in step texts, in the script's stderr and in its failure
// reach no event.
func TestNoEscapeReachesAnEvent(t *testing.T) {
	h := newHarness(t)
	h.sb.Scenario(t, fmt.Sprintf(`IFS= read -r pw
printf '@step os ok Linux%s\n'
printf '@step docker run Docker%s\n'
printf 'stderr %s\n' >&2
exit 1
`, strings.ReplaceAll(osc52, "\x07", `\007`), strings.ReplaceAll(title, `\`, `\\`), csi))
	ev, err := h.run(setup.Options{Mode: "server", Target: "me@box", Network: "tailscale"}, nil)
	if code(err) != ui.ExitFailed {
		t.Fatalf("exit %d", code(err))
	}
	for _, e := range ev {
		if s := fmt.Sprintf("%+v %+v %+v %+v", e.Step, e.Err, e.Sign, e.Need); hasControl(s) {
			t.Fatalf("a control character in %s", s)
		}
	}
	if m := ev[len(ev)-1].Err.Message; !strings.Contains(m, "stderr") {
		t.Fatalf("message %q", m)
	}
}

// The command to run again says everything the run was given, quoted for a shell.
func TestCommandLine(t *testing.T) {
	for _, c := range []struct {
		o    setup.Options
		want string
	}{
		{setup.Options{Mode: "machine", Target: "me@pool-1", Network: "mesh", Iface: "wg0", ServerURL: "http://10.0.0.1:7777/?a=1&b=2",
			PlainOK: true, SignHere: true, SudoStdin: true, TokenStdin: true},
			"swbctl setup machine me@pool-1 --network mesh --iface wg0 --server 'http://10.0.0.1:7777/?a=1&b=2' --plain-ok --sign-here --sudo-stdin --token-stdin"},
		{setup.Options{Mode: "machine", Target: "pool-1", Network: "tailscale", ServerURL: "https://sb.example.com", JSON: true, SudoStdin: true, TokenStdin: true},
			"swbctl setup machine pool-1 --network tailscale --server https://sb.example.com"},
		{setup.Options{Mode: "server", Target: "me@box", Network: "local", Binary: "~/b/swbctl x", TokenStdin: true, PlainOK: true},
			"swbctl setup server me@box --network local --binary '~/b/swbctl x'"},
	} {
		if got := setup.CommandLine(c.o); got != c.want {
			t.Errorf("\n got %s\nwant %s", got, c.want)
		}
	}
}

// Under --json, a missing secret names the stdin line that answers it, not --*-stdin.
func TestMissingUnderJSON(t *testing.T) {
	for _, c := range []struct {
		p    ui.Prompt
		json bool
		want string
	}{
		{ui.Prompt{ID: setup.PromptSudo, Flag: "--sudo-stdin", Choices: "(one line on stdin)", Missing: "box needs the sudo password"}, false, "pass --sudo-stdin (one line on stdin)"},
		{ui.Prompt{ID: setup.PromptSudo, Flag: "--sudo-stdin", Missing: "box needs the sudo password"}, true, `pass a {"type":"sudo","password":"…"} line on stdin`},
		{ui.Prompt{ID: setup.PromptToken, Flag: "--token-stdin", Missing: "the machine token isn't given"}, true, `pass machine_token in a {"type":"secrets"} line on stdin`},
		{ui.Prompt{ID: setup.PromptNetwork, Flag: "--network", Missing: "no network"}, true, "pass --network"},
	} {
		got := (&setup.MissingError{Command: "swbctl setup machine", Prompt: c.p, JSON: c.json}).Error()
		if !strings.HasSuffix(got, c.want) || (c.json && strings.Contains(got, "-stdin")) {
			t.Errorf("%s", got)
		}
	}
}

// Bidi controls and zero-width characters go; ordinary UTF-8 (accents, CJK, emoji, a right-to-
// left script itself) stays.
func TestCleanBidiAndZeroWidth(t *testing.T) {
	for in, want := range map[string]string{
		"Linux, x86_64\u202e46_68x":                     "Linux, x86_6446_68x",
		"a\u202ab\u202bc\u202cd\u202de":                 "abcde",
		"\u2066isolated\u2069 \u2067x\u2068":            "isolated x",
		"zero\u200bwidth\u200c\u200d\u200e\u200f\ufeff": "zerowidth",
		"Café 東京 🚀 שלום":                                "Café 東京 🚀 שלום",
	} {
		if got := setup.Clean(in); got != want {
			t.Errorf("Clean(%q) = %q, want %q", in, got, want)
		}
	}
	l := setup.ParseLine("@step os ok Linux\u202e evil", "")
	if strings.ContainsRune(l.Text, 0x202e) {
		t.Fatalf("a bidi override reached a step: %q", l.Text)
	}
}
