package chatvm

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A proxy request for the containers' registry cache (a client that ignores NO_PROXY) is
// served in the guest, never sent to the host's proxy.
func TestRelayProxyMirror(t *testing.T) {
	cache := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "cache "+r.URL.RequestURI())
	}))
	t.Cleanup(cache.Close)
	prevMirror, prevDial := relayMirror, dialHost
	relayMirror = cache.Listener.Addr().String()
	dialed := make(chan struct{}, 1)
	dialHost = func(context.Context, uint32) (net.Conn, error) {
		dialed <- struct{}{}
		return nil, errors.New("not the host's proxy")
	}
	t.Cleanup(func() { relayMirror, dialHost = prevMirror, prevDial })
	c, guest := net.Pipe()
	defer c.Close()
	go relayProxy(guest, 1)
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	go func() {
		_, _ = io.WriteString(c, "GET http://"+relayMirror+"/v2/lib/x/manifests/latest?ns=gcr.io HTTP/1.1\r\nHost: "+relayMirror+"\r\n\r\n")
	}()
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(b) != "cache /v2/lib/x/manifests/latest?ns=gcr.io" {
		t.Fatalf("%d %q", resp.StatusCode, b)
	}
	select {
	case <-dialed:
		t.Fatal("sent to the host's proxy")
	default:
	}
}
