package chatweb

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Ubuntu 23.10 and later (kernel.apparmor_restrict_unprivileged_userns = 1) give a program's
// user namespaces no capabilities unless an AppArmor profile allows `userns`, and Chrome's
// sandbox then fails ("No usable sandbox!", spike S1 case 3). The profile is named and
// attached to no path: a path attachment would have to name the path inside the unit's root
// (/opt/chrome/chrome), which hands user namespaces to whatever any host has there; a unit asks
// for it by name (AppArmorProfile=), which passed on Ubuntu 24.04, NoNewPrivileges= or not.
// One thing it gives away, as Ubuntu's own profiles for Chrome do: an unconfined local user
// can ask for it by name (aa-exec -p) and get user namespaces back on a host whose default
// withholds them.

// AppArmorName is the profile's name.
const AppArmorName = "switchboard-browser"

// AppArmorPath is where Set up writes it.
const AppArmorPath = "/etc/apparmor.d/" + AppArmorName

// AppArmorProfile is the profile (verified in spike S1 case 3: Chrome's sandbox active, its
// processes labelled switchboard-browser).
const AppArmorProfile = `# ` + AppArmorPath + ` (written by Switchboard)
# Lets agents' browser (Chrome for Testing in Switchboard's browser units, which ask for it by
# name) make its sandbox's user namespaces where kernel.apparmor_restrict_unprivileged_userns=1.
# Nothing else is granted: the profile is unconfined apart from that rule, as Ubuntu's own
# profiles for Chrome are.
abi <abi/4.0>,
include <tunables/global>

profile ` + AppArmorName + ` flags=(unconfined) {
  userns,

  include if exists <local/` + AppArmorName + `>
}
`

// InstallAppArmor writes the profile and loads it (as root; Set up says so before it does).
func InstallAppArmor(ctx context.Context) error {
	if err := os.WriteFile(AppArmorPath, []byte(AppArmorProfile), 0o644); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "apparmor_parser", "-r", AppArmorPath).CombinedOutput(); err != nil {
		return fmt.Errorf("apparmor_parser: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// apparmorFS is AppArmor's own folder (tests point it elsewhere).
var apparmorFS = "/sys/kernel/security/apparmor"

// profileLoaded: the profile is loaded. AppArmor lists loaded profiles in profiles (one
// "name (mode)" a line; root may read it), and gives each a folder "<name>.<n>" under
// policy/profiles. Neither readable: not loaded, as far as this process can tell (the start
// gate is the last word: Chrome's sandbox fails without it).
func profileLoaded() bool {
	if b, err := os.ReadFile(filepath.Join(apparmorFS, "profiles")); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			if name, _, _ := strings.Cut(l, " ("); name == AppArmorName {
				return true
			}
		}
		return false
	}
	ents, err := os.ReadDir(filepath.Join(apparmorFS, "policy", "profiles"))
	if err != nil {
		return false
	}
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), AppArmorName+".") {
			return true
		}
	}
	return false
}
