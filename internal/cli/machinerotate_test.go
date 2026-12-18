package cli

import (
	"strings"
	"testing"
)

// Review finding 23: swbctl machine rotate runs wherever the Owner is: the paths it prints
// are the machine's (its service user's env file, or SB_TOKEN_FILE's), never this computer's,
// and a running machine picks the token up within 5 minutes (its wait after a refusal), not
// "within its next poll".
func TestMachineRotatedTextNamesTheMachinesFiles(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "/operator/xdg")
	t.Setenv("HOME", "/operator/home")
	tok := "sbm_" + strings.Repeat("a", 64)
	out := machineRotatedText(tok)
	for _, want := range []string{tok, "On the machine", "~/.config/switchboard-machine/env", "$XDG_CONFIG_HOME/switchboard-machine/env", "SB_TOKEN_FILE", "within 5 minutes"} {
		if !strings.Contains(out, want) {
			t.Errorf("the rotate's text doesn't say %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "/operator/") || strings.Contains(out, "next poll") {
		t.Errorf("the rotate's text names this computer's paths or the old timing:\n%s", out)
	}
}
