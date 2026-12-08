package core

import (
	"context"
	"errors"
	"net/netip"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func TestPublicAddr(t *testing.T) {
	for addr, want := range map[string]bool{
		"93.184.215.14": true, "2606:4700::1": true,
		"10.1.2.3": false, "172.16.0.1": false, "192.168.1.1": false, "127.0.0.1": false,
		"100.100.100.100": false, "169.254.1.1": false, "0.0.0.0": false, "::1": false,
		"fd7a:115c:a1e0::1": false, "::ffff:192.168.1.1": false, "224.0.0.1": false,
		"64:ff9b::a01:203": false, "2002:c0a8:101::1": false, "198.18.0.1": false, "240.0.0.1": false,
	} {
		if got := publicAddr(netip.MustParseAddr(addr)); got != want {
			t.Errorf("publicAddr(%s) = %v, want %v", addr, got, want)
		}
	}
	// this computer's own addresses (a server's public IP, the LAN's global IPv6) never
	for _, p := range localNets() {
		if publicAddr(p.Addr()) {
			t.Errorf("an address of this computer's network (%s) counts as public", p)
		}
	}
}

func TestHostAllowed(t *testing.T) {
	allow := []string{"@npm", "*.example.com", "api.github.com"}
	for host, want := range map[string]bool{
		"registry.npmjs.org": true, "a.b.example.com": true, "example.com": false,
		"api.github.com": true, "github.com": false, "evil-example.com": false, "API.GITHUB.COM.": true,
	} {
		if got := hostAllowed(host, allow); got != want {
			t.Errorf("hostAllowed(%s) = %v, want %v", host, got, want)
		}
	}
}

func TestPolicyDialRefusals(t *testing.T) {
	ctx := context.Background()
	var pe policyError
	if _, err := policyDial(ctx, NetPolicy{Network: "none"}, "example.com:443"); !errors.As(err, &pe) {
		t.Errorf("network none: want policy error, got %v", err)
	}
	if _, err := policyDial(ctx, NetPolicy{Network: "restricted", Allow: []string{"@npm"}}, "example.com:443"); !errors.As(err, &pe) {
		t.Errorf("restricted: want policy error, got %v", err)
	}
	if _, err := policyDial(ctx, NetPolicy{Network: "open"}, "192.168.1.1:80"); !errors.As(err, &pe) {
		t.Errorf("open to LAN: want policy error, got %v", err)
	}
}

func TestConnectionServesOnlyItsHost(t *testing.T) {
	gl := &store.Connection{Kind: "gitlab", BaseURL: "https://gitlab.example.com"}
	gh := &store.Connection{Kind: "github", BaseURL: "https://github.com"}
	for _, c := range []struct {
		conn *store.Connection
		host string
		want bool
	}{
		{gl, "gitlab.example.com", true}, {gl, "evil.example", false}, {gl, "gitlab.com", false},
		{gh, "github.com", true}, {gh, "gist.github.com", false}, {gh, "evil.example", false},
	} {
		if got := connectionServes(c.conn, c.host); got != c.want {
			t.Errorf("%s serves %s = %v, want %v", c.conn.Kind, c.host, got, c.want)
		}
	}
}
