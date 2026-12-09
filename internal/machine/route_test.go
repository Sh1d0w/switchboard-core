package machine

import (
	"context"
	"strings"
	"testing"
)

// Plain http to a mesh address is dialled only through a mesh interface: from this test's
// computer the route to 10.255.255.1 is the LAN (or nothing), so nothing is sent. A dial to
// anything but the server's address is refused too; https and loopback dial normally.
func TestServerTransportMeshOnly(t *testing.T) {
	tr := serverTransport("http://10.255.255.1:7777")
	if tr.DialContext == nil {
		t.Fatal("plain http to a mesh address dials without the route check")
	}
	if c, err := tr.DialContext(context.Background(), "tcp", "10.255.255.1:7777"); err == nil {
		c.Close()
		t.Fatal("dialled through an interface that isn't a mesh one")
	} else if !strings.Contains(err.Error(), "route") {
		t.Errorf("error: %v", err)
	}
	if _, err := tr.DialContext(context.Background(), "tcp", "10.255.255.2:7777"); err == nil || !strings.Contains(err.Error(), "only the server's mesh address") {
		t.Errorf("another address: %v", err)
	}
	for _, s := range []string{"https://box.tail1.ts.net", "http://127.0.0.1:7777", "http://[::1]:7777"} {
		if serverTransport(s).DialContext != nil {
			t.Errorf("%s: route-checked", s)
		}
	}
	if _, err := CheckServer("http://10.255.255.1:7777", true); err == nil {
		t.Error("CheckServer passed without a mesh")
	}
}
