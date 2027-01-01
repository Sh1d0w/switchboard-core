//go:build !linux

package chatvm

import (
	"errors"
	"net"
)

var enginePeerCheck = func(net.Conn, int, string) error { return errors.ErrUnsupported }
