// Package hostsvc: where Switchboard lives on a computer it was set up on. One binary,
// ~/.local/bin/swbctl, run by two user units: switchboard.service (the control plane,
// `swbctl serve`) and switchboard-machine.service (a machine of a pool, `swbctl machine
// serve`). install-machine.sh and setup-host.sh write the same names; data directories are
// ~/.local/share/switchboard and ~/.local/share/switchboard-machine.
package hostsvc

import "path/filepath"

const (
	BinName     = "swbctl"                      // the whole product, one binary
	ServerUnit  = "switchboard.service"         // the control plane: swbctl serve
	MachineUnit = "switchboard-machine.service" // a machine of a pool: swbctl machine serve
	// MachineExec is what the machine unit's ExecStart runs (after the binary's path).
	MachineExec = "swbctl machine serve"
)

// BinPath is swbctl's path under home.
func BinPath(home string) string { return filepath.Join(home, ".local", "bin", BinName) }
