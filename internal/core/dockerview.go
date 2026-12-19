package core

import "sync/atomic"

// dockerView is how a Docker that doesn't run over this host's filesystem sees it (an agent's
// Docker VM: uids shifted, its own device numbers, a lookup cache). Only the tests set it
// (dockertesthost_test.go); nil on any host Switchboard serves from.
type dockerView struct {
	owner Owner             // who a container runs as to be this process's user on its files
	devs  map[uint64]uint64 // a device here: its number in a container
	fresh func()            // makes the next container see the files as they are now
}

var dockerShift atomic.Pointer[dockerView]

// RunAs is Docker's --user value for a container that is o on this host's files.
func (o Owner) RunAs() string {
	if v := dockerShift.Load(); v != nil && o == procOwner() {
		return v.owner.Flag()
	}
	return o.Flag()
}

// dockerDev is the number a container sees a device here as.
func dockerDev(dev uint64) uint64 {
	if v := dockerShift.Load(); v != nil {
		if d, ok := v.devs[dev]; ok {
			return d
		}
	}
	return dev
}

// dockerFresh is run before each container Docker starts or enters (docker).
func dockerFresh(args []string) {
	if v := dockerShift.Load(); v != nil && v.fresh != nil && len(args) > 0 && (args[0] == "run" || args[0] == "create" || args[0] == "start" || args[0] == "exec") {
		v.fresh()
	}
}
