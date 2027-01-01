package chatvm

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/Sh1d0w/switchboard-core/internal/hostlimit"
)

// enginePeerCheck: the peer is uid's, in the unit's control group (tests: their own).
var enginePeerCheck = func(c net.Conn, uid int, unit string) error {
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
	b, err := os.ReadFile("/proc/" + strconv.Itoa(int(cred.Pid)) + "/cgroup")
	if err != nil || !inUnit(string(b), unit) {
		return errors.New("the engine's socket answers from outside the chat's unit")
	}
	return nil
}

// inUnit: a process whose /proc/<pid>/cgroup reads so runs in the unit (a system unit: its
// control group is the chats' slice's, or system.slice's when an older build started it). The path starts with the unit's group: an engine names
// the groups below its own, and one named as another chat's unit there isn't that unit.
func inUnit(procCgroup, unit string) bool {
	for _, l := range strings.Split(procCgroup, "\n") {
		if p, ok := strings.CutPrefix(l, "0::"); ok {
			for _, slice := range []string{hostlimit.Slice, "system.slice"} {
				own := "/" + slice + "/" + unit + ".service"
				if p == own || strings.HasPrefix(p, own+"/") {
					return true
				}
			}
			return false
		}
	}
	return false
}
