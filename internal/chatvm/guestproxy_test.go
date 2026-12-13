package chatvm

import (
	"encoding/json"
	"net"
	"testing"
)

func TestProxyTarget(t *testing.T) {
	for line, want := range map[string][4]string{
		"CONNECT github.com:443 HTTP/1.1\r\n":        {"CONNECT", "github.com", "443", ""},
		"GET http://web/ HTTP/1.1\r\n":               {"GET", "web", "80", "GET / HTTP/1.1\r\n"},
		"POST http://api:8080/v1/x?q=1 HTTP/1.1\r\n": {"POST", "api", "8080", "POST /v1/x?q=1 HTTP/1.1\r\n"},
		"GET http://[fd00::5]:81/a HTTP/1.0\r\n":     {"GET", "fd00::5", "81", "GET /a HTTP/1.0\r\n"},
	} {
		m, h, p, o, ok := proxyTarget(line)
		if !ok || [4]string{m, h, p, o} != want {
			t.Errorf("%q: %v %q %q %q %q", line, ok, m, h, p, o)
		}
	}
	for _, line := range []string{"GET / HTTP/1.1\r\n", "CONNECT nohost HTTP/1.1\r\n", "GET https://x/ HTTP/1.1\r\n", "garbage\r\n"} {
		if _, _, _, _, ok := proxyTarget(line); ok {
			t.Errorf("%q accepted", line)
		}
	}
}

// A compose service by its name or address, from a container on the same network; never
// from one on another network, nor by name on the default bridge (no names there).
func TestLocalAddr(t *testing.T) {
	var cs []guestContainer
	_ = json.Unmarshal([]byte(`[
	 {"Names":["/svc-web-1"],"NetworkSettings":{"Networks":{"svc_default":{"IPAddress":"172.18.0.2","DNSNames":["svc-web-1","web","3f2a"]}}}},
	 {"Names":["/svc-probe-1"],"NetworkSettings":{"Networks":{"svc_default":{"IPAddress":"172.18.0.3","DNSNames":["svc-probe-1","probe"]}}}},
	 {"Names":["/other-db-1"],"NetworkSettings":{"Networks":{"other_default":{"IPAddress":"172.19.0.2","DNSNames":["db"]}}}},
	 {"Names":["/loose"],"NetworkSettings":{"Networks":{"bridge":{"IPAddress":"172.17.0.2"}}}}]`), &cs)
	probe := net.ParseIP("172.18.0.3")
	for host, want := range map[string]string{"web": "172.18.0.2", "WEB.": "172.18.0.2", "svc-web-1": "172.18.0.2", "172.18.0.2": "172.18.0.2", "172.19.0.2": "", "db": "", "loose": "", "github.com": "", "8.8.8.8": ""} {
		got, ok := localAddr(cs, probe, host)
		if got != want || ok != (want != "") {
			t.Errorf("%s: %q %v, want %q", host, got, ok, want)
		}
	}
	if _, ok := localAddr(cs, net.ParseIP("172.17.0.2"), "web"); ok {
		t.Error("a container on another network reached web by name")
	}
	if a, ok := localAddr(cs, net.ParseIP("172.17.0.9"), "172.17.0.2"); ok {
		t.Errorf("a container outside the list reached %s", a)
	}
	// its own loopback is the asking container itself (a healthcheck through the proxy), on
	// any network, the default bridge too; never for an address outside the list
	for _, host := range []string{"127.0.0.1", "127.0.0.11", "::1", "localhost", "LOCALHOST.", "db.localhost"} {
		if got, ok := localAddr(cs, probe, host); !ok || got != "172.18.0.3" {
			t.Errorf("%s from the probe: %q %v", host, got, ok)
		}
		if got, ok := localAddr(cs, net.ParseIP("172.17.0.2"), host); !ok || got != "172.17.0.2" {
			t.Errorf("%s from the bridge's container: %q %v", host, got, ok)
		}
		if got, ok := localAddr(cs, net.ParseIP("172.17.0.9"), host); ok {
			t.Errorf("%s from outside the list: %q", host, got)
		}
	}
}
