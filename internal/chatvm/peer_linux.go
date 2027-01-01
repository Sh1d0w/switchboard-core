package chatvm

import (
	"errors"
	"fmt"
	"net"

	"golang.org/x/sys/unix"
)

// enginePeerCheck: the peer is uid's, and a process of the unit (tests: their own).
var enginePeerCheck = func(c net.Conn, uid int, inUnit func(pid int) bool) error {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return errors.New("not a unix socket")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return err
	}
	var cred *unix.Ucred
	var cerr error
	if err := raw.Control(func(fd uintptr) { cred, cerr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED) }); err != nil {
		return err
	}
	if cerr != nil {
		return cerr
	}
	if int(cred.Uid) != uid {
		return fmt.Errorf("the engine's socket answers as uid %d, not the chat's", cred.Uid)
	}
	if !inUnit(int(cred.Pid)) {
		return errors.New("the engine's socket answers from outside the chat's unit")
	}
	return nil
}
