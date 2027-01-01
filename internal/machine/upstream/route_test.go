package upstream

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

func TestSecureServer(t *testing.T) {
	for u, ok := range map[string]bool{"https://box.tail1.ts.net": true, "http://127.0.0.1:7777": true,
		"http://100.101.102.103:7777": true, "http://box.example.com": false, "http://192.168.1.5:7777": false, "ftp://x": false} {
		if (secureServer(u, false) == nil) != ok {
			t.Errorf("secureServer(%q) ok = %v", u, !ok)
		}
	}
	// SB_PLAIN_OK=1 (the install command for a mesh listener): http to a private IP too, never
	// to a name or a public address
	for u, ok := range map[string]bool{"http://10.8.0.1:7777": true, "http://192.168.50.1:7777": true, "http://172.20.0.1:7777": true,
		"http://[fd00:8::1]:7777": true, "http://100.101.102.103:7777": true, "https://box.example.com": true,
		"http://box.wg:7777": false, "http://8.8.8.8:7777": false, "http://[2001:db8::1]:7777": false, "http://169.254.1.1": false,
		"http://[fe80::1%25wg0]:7777": false, "http://10.8.0.1.nip.io:7777": false} {
		if (secureServer(u, true) == nil) != ok {
			t.Errorf("secureServer(%q, plain) ok = %v", u, !ok)
		}
	}
}
