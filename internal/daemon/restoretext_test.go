package daemon

import (
	"strings"
	"testing"
)

// Review finding 23: the restore's machine steps name the machine's env file as the machine
// reads it (its service user's ~/.config, or $XDG_CONFIG_HOME), never a path of the computer
// that runs the restore, and say how soon a running machine picks a new token up.
func TestRestoreNextStepsNameTheMachinesFiles(t *testing.T) {
	for _, want := range []string{"on the machine", "~/.config/switchboard-machine/env", "$XDG_CONFIG_HOME/switchboard-machine/env", "SB_TOKEN_FILE", "within 5 minutes"} {
		if !strings.Contains(restoreNextSteps, want) {
			t.Errorf("the restore's steps don't say %q", want)
		}
	}
	if strings.Contains(restoreNextSteps, "/root/") || strings.Contains(restoreNextSteps, "/home/") {
		t.Error("the restore's steps name a path of the computer it runs on")
	}
}
