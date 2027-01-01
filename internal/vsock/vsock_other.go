//go:build !linux

package vsock

import (
	"context"
	"errors"
	"fmt"
)

var errNone = fmt.Errorf("vsock: %w on this system", errors.ErrUnsupported)

func Listen(cid, port uint32) (*Listener, error)                { return nil, errNone }
func Dial(ctx context.Context, cid, port uint32) (*Conn, error) { return nil, errNone }
func (l *Listener) AcceptVsock() (*Conn, error)                 { return nil, errNone }
