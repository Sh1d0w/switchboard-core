package setup

import "syscall"

// diesWithUs makes a child started with a end when this process does, however it ends.
func diesWithUs(a *syscall.SysProcAttr) *syscall.SysProcAttr {
	a.Pdeathsig = syscall.SIGKILL
	return a
}
