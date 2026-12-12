package chatvm

import (
	"io"
	"net"
	"sync"
)

// halfCloser is a connection that can end one direction alone (TCP, unix, vsock), which
// Docker's attach and exec rely on: stdin's end goes through while output still comes back.
type halfCloser interface {
	CloseWrite() error
}

// splice copies a to b and b to a until both directions end, passing each one's end on as
// a half-close, then closes both. ra and rb, when not nil, are what was already read from
// a and b (buffered readers): read from them instead.
func splice(a, b net.Conn, ra, rb io.Reader) {
	if ra == nil {
		ra = a
	}
	if rb == nil {
		rb = b
	}
	var wg sync.WaitGroup
	one := func(dst net.Conn, src io.Reader) {
		defer wg.Done()
		_, _ = io.Copy(dst, src)
		if hc, ok := dst.(halfCloser); ok {
			_ = hc.CloseWrite()
		} else {
			_ = dst.Close()
		}
	}
	wg.Add(2)
	go one(b, ra)
	go one(a, rb)
	wg.Wait()
	_ = a.Close()
	_ = b.Close()
}
