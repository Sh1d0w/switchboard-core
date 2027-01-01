//go:build !linux

package chatvm

import (
	"errors"
	"net"
)

var enginePeerCheck = func(net.Conn, int, func(int) bool) error { return errors.ErrUnsupported }
