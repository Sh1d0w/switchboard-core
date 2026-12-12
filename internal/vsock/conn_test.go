package vsock

import (
	"io"
	"net"
	"os"
	"testing"
	"time"
)

// A deadline's error is a net.Error that says it's a timeout (net/http relies on it: anything
// else is a broken connection), and EOF stays io.EOF.
func TestConnErrors(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	c := &Conn{File: r}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(-time.Second))
	_, err = c.Read(make([]byte, 1))
	ne, ok := err.(net.Error)
	if !ok || !ne.Timeout() {
		t.Fatalf("deadline: %T %v", err, err)
	}
	_ = c.SetReadDeadline(time.Time{})
	w.Close()
	if _, err := c.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("EOF: %T %v", err, err)
	}
}
