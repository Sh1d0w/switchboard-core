package sidecar

import (
	"bufio"
	"net"
	"strings"
	"testing"
	"time"
)

// A head that has all come, on a connection that stays open, is read without waiting for more;
// one that comes in pieces is read once whole; the bytes stay for whoever reads next.
func TestPeekHead(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	head := "GET /json/version HTTP/1.1\r\nHost: 127.0.0.1:9222\r\n\r\n"
	go func() {
		b.Write([]byte(head[:10]))
		time.Sleep(50 * time.Millisecond)
		b.Write([]byte(head[10:] + "body"))
	}()
	br := bufio.NewReaderSize(a, 4096)
	a.SetDeadline(time.Now().Add(5 * time.Second))
	got, err := PeekHead(br)
	if err != nil || string(got) != head {
		t.Fatalf("%q %v", got, err)
	}
	if first, _ := br.Peek(3); string(first) != "GET" {
		t.Errorf("taken: %q", first)
	}
	// too long, and a connection that ends first
	if _, err := PeekHead(bufio.NewReaderSize(strings.NewReader(strings.Repeat("x", 5000)), 4096)); err == nil {
		t.Error("a head past the buffer")
	}
	if _, err := PeekHead(bufio.NewReader(strings.NewReader("GET / HTTP/1.1\r\n"))); err == nil {
		t.Error("half a head")
	}
}
