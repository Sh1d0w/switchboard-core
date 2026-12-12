package core

import (
	"context"
	"errors"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/chatvm"
)

// A chat's egress handler is what the registry cache fetches through: its policy, and never
// this computer's own addresses (the fetch runs here, not in the VM).
func TestEgressUpstream(t *testing.T) {
	for _, tc := range []struct {
		p       NetPolicy
		host    string
		allowed bool
	}{
		{NetPolicy{Network: "open"}, "registry-1.docker.io", true},
		{NetPolicy{Network: "none"}, "registry-1.docker.io", false},
		{NetPolicy{Network: "restricted", Allow: []string{"ghcr.io"}}, "ghcr.io", true},
		{NetPolicy{Network: "restricted", Allow: []string{"ghcr.io"}}, "quay.io", false},
	} {
		x, ok := NewEgressProxy(func() (NetPolicy, error) { return tc.p, nil }, func(string, string) {}).(chatvm.UpstreamDialer)
		if !ok {
			t.Fatal("the egress proxy isn't the cache's way out")
		}
		if err := x.Allowed(tc.host); (err == nil) != tc.allowed {
			t.Errorf("%+v %s: %v", tc.p, tc.host, err)
		}
	}
	x := NewEgressProxy(func() (NetPolicy, error) { return NetPolicy{Network: "open"}, nil }, func(string, string) {}).(chatvm.UpstreamDialer)
	for _, addr := range []string{"127.0.0.1:443", "localhost:443", "[::1]:443", "169.254.169.254:80", "10.0.0.1:443"} {
		c, err := x.DialUpstream(context.Background(), "tcp", addr)
		var pe policyError
		if err == nil || !errors.As(err, &pe) {
			if c != nil {
				c.Close()
			}
			t.Errorf("%s: %v", addr, err)
		}
	}
	// the engine's own (a local chat's VM) is one too
	e := &Engine{}
	if _, ok := e.egressFor("t").(chatvm.UpstreamDialer); !ok {
		t.Fatal("a local chat's egress isn't the cache's way out")
	}
}
