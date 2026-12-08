package daemon

import (
	"flag"
	"testing"
)

func parseNet(t *testing.T, args ...string) (*netFlags, error) {
	t.Helper()
	var nf netFlags
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	nf.register(fs)
	if err := fs.Parse(args); err != nil {
		t.Fatal(err)
	}
	_, err := nf.network()
	return &nf, err
}

// Today's flags give today's network: one base URL, the old host rules (not strict).
func TestNetFlagsLegacy(t *testing.T) {
	for _, args := range [][]string{{}, {"-addr", "127.0.0.1:7777", "-public-url", "https://x.example.ts.net"}, {"-public-url", "https://x.example.ts.net/"}} {
		nf, err := parseNet(t, args...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		n, _ := nf.network()
		if n.Strict || n.Mesh != nil {
			t.Errorf("%v: strict %v", args, n.Strict)
		}
		if len(args) > 2 && n.Primary() != "https://x.example.ts.net" {
			t.Errorf("primary %q", n.Primary())
		}
		if len(args) == 0 && n.Primary() != "http://127.0.0.1:7777" {
			t.Errorf("primary %q", n.Primary())
		}
	}
}

func TestNetFlags(t *testing.T) {
	nf, err := parseNet(t, "-public-url", "http://10.8.0.1:7777", "-public-url", "https://sb.example.org")
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := nf.network(); !n.Strict || n.Primary() != "http://10.8.0.1:7777" || len(n.PublicURLs) != 2 {
		t.Errorf("two public URLs: %+v", n)
	}
	if nf, _ := parseNet(t, "-network", "local"); nf != nil {
		if n, _ := nf.network(); !n.Strict || n.Kind != "local" {
			t.Errorf("-network local: %+v", n)
		}
	}
	for _, args := range [][]string{
		{"-addr", "0.0.0.0:7777"}, {"-addr", "[::]:7777"}, {"-addr", ":7777"}, {"-addr", "192.168.1.5:7777"}, {"-addr", "127.0.0.1"},
		{"-public-url", "ftp://x"}, {"-public-url", "https://x/path"}, {"-public-url", "https://u:p@x"}, {"-public-url", "https://x?y"},
		{"-network", "Tail Scale"}, {"-network", "$(id)"},
	} {
		if _, err := parseNet(t, args...); err == nil {
			t.Errorf("%v: accepted", args)
		}
	}
}

func TestNetFlagsMesh(t *testing.T) {
	nf, err := parseNet(t, "-listen-iface", "wg0", "-listen-iface", "wt0:8080", "-allow-cidr", "10.8.0.0/24", "-public-url", "http://10.8.0.1:7777")
	if err != nil {
		t.Fatal(err)
	}
	n, _ := nf.network()
	if !n.Strict || len(nf.specs) != 2 || nf.specs[0].Port != 7777 || nf.specs[1].Port != 8080 || nf.allow[0].String() != "10.8.0.0/24" {
		t.Errorf("%+v %+v %v", n, nf.specs, nf.allow)
	}
	for _, args := range [][]string{
		{"-listen-iface", "wg0", "-listen-iface", "wg0:8080"}, // twice
		{"-allow-cidr", "10.8.0.0/24"},                        // without a listener
		{"-listen-iface", "wg0", "-allow-cidr", "0.0.0.0/0"},
		{"-listen-iface", "wg0", "-allow-cidr", "8.8.8.0/24"},
		{"-listen-iface", "wg0;id"},
	} {
		if _, err := parseNet(t, args...); err == nil {
			t.Errorf("%v: accepted", args)
		}
	}
}
