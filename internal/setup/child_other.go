//go:build !linux

package setup

import "syscall"

// diesWithUs is Linux's only: elsewhere a killed process's child ends when its pipes close.
func diesWithUs(a *syscall.SysProcAttr) *syscall.SysProcAttr { return a }
