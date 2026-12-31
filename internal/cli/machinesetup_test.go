package cli

import (
	"os"
	"strings"
	"testing"
)

func TestMachineSetupFlags(t *testing.T) {
	for _, args := range []string{"", "--memory 4G", "--kvm --memory 4G", "--limits --check", "--limits --user u", "--limits x", "--kvm --check --limits"} {
		if err := machineSetup(strings.Fields(args)); err == nil || !strings.Contains(err.Error(), "usage: ") {
			t.Errorf("%q: %v", args, err)
		}
	}
	if os.Geteuid() != 0 {
		if err := machineSetup([]string{"--limits", "--memory", "4G"}); err == nil || !strings.Contains(err.Error(), "root") {
			t.Errorf("as a user: %v", err)
		}
	}
}
