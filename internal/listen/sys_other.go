//go:build !linux && !darwin

package listen

import (
	"errors"
	"net/netip"
	"syscall"
)

var errUnsupported = errors.New("mesh interface listeners need Linux or macOS; use the loopback address with tailscale serve or an SSH tunnel")

func ReadSystem() (System, error) { return System{}, errUnsupported }

func BindToIndex(index int) func(network, address string, c syscall.RawConn) error {
	return func(string, string, syscall.RawConn) error { return errUnsupported }
}

func routeGet(ip netip.Addr) (int, error) { return 0, errUnsupported }
