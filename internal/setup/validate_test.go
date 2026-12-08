package setup

import (
	"strings"
	"testing"
)

// Ported from the desktop app's Sh1d0w/switchboard:tests/switchboard_tests.cpp: hostSetupParsesProgress,
// hostSetupParsesSign and hostSetupNetworks, table for table.

func TestParsesProgress(t *testing.T) {
	s := ParseLine("@step docker ok Installed Docker", "")
	if s.Kind != "step" || s.ID != "docker" || s.State != "ok" || s.Text != "Installed Docker" {
		t.Fatalf("%+v", s)
	}
	if got := ParseLine("@auth https://login.tailscale.com/a/abc123", "").URL; got != "https://login.tailscale.com/a/abc123" {
		t.Fatalf("auth %q", got)
	}
	if l := ParseLine("@auth https://evil.example/a", ""); l.Kind != "" { // only Tailscale's sign-in opens
		t.Fatalf("%+v", l)
	}
	r := ParseLine("@result token=sbd_x", "")
	if r.Kind != "result" || r.Key != "token" || r.Value != "sbd_x" {
		t.Fatalf("%+v", r)
	}
	for _, bad := range []string{"random apt output", "@step docker maybe x"} {
		if l := ParseLine(bad, ""); l.Kind != "" {
			t.Fatalf("%q: %+v", bad, l)
		}
	}
	if l := ParseLine("@need sudo", ""); l.Kind != "need" || l.What != "sudo" {
		t.Fatalf("%+v", l)
	}
	if l := ParseLine("@step os run", ""); l.Kind != "step" || l.Text != "" { // (no text)
		t.Fatalf("%+v", l)
	}
}

// Tailnet Lock: setup-host.sh names the new computer's keys (@sign); only well-formed keys
// count, since they go on a command line.
func TestParsesSign(t *testing.T) {
	nk, tl := "nodekey:"+strings.Repeat("ab", 32), "tlpub:"+strings.Repeat("cd", 32)
	s := ParseLine("@sign "+nk+" "+tl, "")
	if s.Kind != "sign" || s.NodeKey != nk || s.TLPub != tl {
		t.Fatalf("%+v", s)
	}
	if got := ParseLine("@sign "+nk, "").TLPub; got != "" {
		t.Fatalf("tlpub %q", got)
	}
	for _, bad := range []string{"@sign nodekey:abcd", "@sign " + nk + "; rm -rf ~", "@sign --help " + nk, "@sign " + strings.ToUpper(nk)} {
		if l := ParseLine(bad, ""); l.Kind != "" {
			t.Fatalf("%q: %+v", bad, l)
		}
	}

	// this computer: a signing device when its own key is trusted; a peer is "locked" while
	// the tailnet holds it back
	mine := []byte(`{"Enabled": true, "PublicKey": "tlpub:11", "TrustedKeys": [{"Public": "tlpub:22"}, {"Public": "tlpub:11"}],
        "VisiblePeers": [{"NodeKey": "nodekey:aa"}], "FilteredPeers": [{"NodeKey": "nodekey:bb"}]}`)
	if !IsSigningDevice(mine) {
		t.Fatal("signing device not seen")
	}
	for _, not := range []string{
		`{"Enabled": true, "PublicKey": "tlpub:33", "TrustedKeys": [{"Public": "tlpub:11"}]}`,
		`{"Enabled": false, "PublicKey": "tlpub:11", "TrustedKeys": [{"Public": "tlpub:11"}]}`,
		"not json",
	} {
		if IsSigningDevice([]byte(not)) {
			t.Fatalf("%s: a signing device?", not)
		}
	}
	for key, want := range map[string]string{"nodekey:bb": "locked", "nodekey:aa": "signed", "nodekey:cc": "", "": ""} {
		if st, _ := LockPeer(mine, key); st != want {
			t.Fatalf("%q: %q, want %q", key, st, want)
		}
	}
	// named as this computer's Tailscale names it: the first label and the first address
	named := []byte(`{"FilteredPeers": [{"NodeKey": "nodekey:bb", "DNSName": "box-3.tail1234.ts.net.", "TailscaleIPs": ["100.64.0.7", "fd7a::7"]}]}`)
	if _, name := LockPeer(named, "nodekey:bb"); name != "box-3 (100.64.0.7)" {
		t.Fatalf("name %q", name)
	}
	if _, name := LockPeer([]byte(`{"FilteredPeers": [{"NodeKey": "nodekey:bbbbbbbbbbbbbbbbbbbbbbbbbbbb"}]}`), "nodekey:bbbbbbbbbbbbbbbbbbbbbbbbbbbb"); name != "nodekey:bbbbbbbb…" {
		t.Fatalf("unnamed %q", name)
	}
}

// Sign-in links open only on login.tailscale.com or the Headscale server given; the network
// arguments that reach the remote command line are a closed set.
func TestNetworks(t *testing.T) {
	hs := "https://hs.example.com"
	if got := ParseLine("@auth https://hs.example.com/register/nodekey:ab12", hs).URL; got != "https://hs.example.com/register/nodekey:ab12" {
		t.Fatalf("%q", got)
	}
	if l := ParseLine("@auth https://hs.example.com/register/nodekey:ab12", ""); l.Kind != "" { // no login server given
		t.Fatalf("%+v", l)
	}
	for _, bad := range []string{"@auth https://hs.example.com.evil.net/register/x", "@auth https://hs.example.com@evil.net/x", "@auth https://hs.example.comx/x",
		"@auth http://hs.example.com/register/x", "@auth https://evil.example/https://hs.example.com/x"} {
		if l := ParseLine(bad, hs); l.Kind != "" {
			t.Fatalf("%q: %+v", bad, l)
		}
	}
	if got := ParseLine("@auth https://login.tailscale.com/a/abc", hs).URL; got != "https://login.tailscale.com/a/abc" {
		t.Fatalf("%q", got)
	}
	eq := func(got []string, want ...string) bool {
		return strings.Join(got, "|") == strings.Join(want, "|") && len(got) == len(want)
	}
	for _, c := range []struct {
		mode, net, arg string
		want           []string
	}{
		{"server", "tailscale", "", []string{"tailscale"}},
		{"server", "local", "", []string{"local"}},
		{"server", "headscale", " https://hs.example.com/ ", []string{"headscale", "https://hs.example.com"}},
		{"server", "headscale", "https://hs.example.com:8443", []string{"headscale", "https://hs.example.com:8443"}},
		{"server", "mesh", "wg0", []string{"mesh", "wg0"}},
		{"machine", "none", "", []string{"none"}},
	} {
		if got := NetworkArgs(c.mode, c.net, c.arg, ""); !eq(got, c.want...) {
			t.Errorf("%s %s %q: %q, want %q", c.mode, c.net, c.arg, got, c.want)
		}
	}
	for _, c := range [][3]string{
		{"server", "headscale", "http://hs.example.com"}, {"server", "headscale", "https://hs.example.com/x"}, {"server", "headscale", "https://a;id"},
		{"server", "headscale", "https://$(id)"}, {"server", "headscale", ""}, {"server", "mesh", "wg0;rm"}, {"server", "mesh", "-x"},
		{"server", "mesh", "a234567890123456"}, {"server", "mesh", "wg 0"}, {"server", "tailscale", "x"}, {"server", "wireguard", "wg0"},
		{"server", "none", ""}, {"machine", "mesh", "wg0"}, {"machine", "local", ""}, {"server", "mesh", "wg0\nid"},
	} {
		if got := NetworkArgs(c[0], c[1], c[2], ""); got != nil {
			t.Errorf("%q: %q, want none", c, got)
		}
	}
	// the mesh's peers' network (setup-host.sh's fourth argument)
	if got := NetworkArgs("server", "mesh", "wg0", "10.8.0.0/24"); !eq(got, "mesh", "wg0", "10.8.0.0/24") {
		t.Errorf("cidr: %q", got)
	}
	for _, bad := range []string{"10.8.0.0", "10.8.0.0/24;id", "10.8.0.0/24\n", "x/24"} {
		if got := NetworkArgs("server", "mesh", "wg0", bad); got != nil {
			t.Errorf("cidr %q: %q", bad, got)
		}
	}
	if got := NetworkArgs("server", "tailscale", "", "10.8.0.0/24"); got != nil {
		t.Errorf("cidr without a mesh: %q", got)
	}
}

func TestValidateTarget(t *testing.T) {
	for _, ok := range []string{"me@box", "box", "pi.local", "user_1@10.0.0.2", " me@box "} {
		if ValidateTarget(ok) != nil {
			t.Errorf("%q refused", ok)
		}
	}
	for _, bad := range []string{"", "-oProxyCommand=id", "me@box;id", "me box", "$(id)", "a/b", "me@box\nid"} {
		if ValidateTarget(bad) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
