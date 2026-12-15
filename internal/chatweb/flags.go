package chatweb

import (
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
)

// chromeArgs is Chrome's command line, as run in the browser spikes (browser-spikes/files/
// launch.sh; RESULTS.md S2 checked each switch against chrome://version and the binary): the
// plan's three switches that Chrome 159 doesn't have are not here (--crash-dumps-dir is
// --breakpad-dump-location; --force-webrtc-ip-handling-policy is the WebRtcIPHandling policy).
// width × height is the page's viewport: headless Chrome's window is that plus the 200 px it
// keeps for its own frame (spike S2: --window-size=1280,800 gave a 1280 × 600 viewport).
// webgl adds software WebGL (D15, the project's switch: without the flag getContext("webgl")
// is null, spike S2; the EnableUnsafeSwiftShader policy would be machine-wide, so not that).
func chromeArgs(width, height int, webgl bool) []string {
	args := []string{
		"--headless=new",
		"--user-data-dir=" + viewProfile, "--disk-cache-dir=" + viewCache, "--disk-cache-size=268435456",
		// (on the unit's own loopback: only the launcher reaches it, and it relays cdp.sock)
		"--remote-debugging-port=9222",
		// every request through the launcher's proxy, the chat's own localhost included: to the
		// chat's loopback or its egress (loop.go)
		"--proxy-server=http://" + proxyAddr, "--proxy-bypass-list=<-loopback>",
		"--no-first-run", "--no-default-browser-check", "--disable-search-engine-choice-screen",
		// (no keyring in the unit: cookies are kept as the chat's workspace is, spike S2)
		"--password-store=basic",
		"--disable-sync", "--disable-background-networking", "--disable-component-update",
		"--disable-default-apps", "--disable-domain-reliability", "--no-pings",
		// crash dumps hold page memory: into the cache, which goes at every stop, never uploaded
		"--disable-breakpad", "--breakpad-dump-location=" + viewCache + "/crash",
		"--noerrdialogs", "--hide-crash-restore-bubble",
		"--disable-extensions", "--disable-notifications", "--deny-permission-prompts",
		"--disable-prompt-on-repost", "--disable-popup-blocking",
		"--disable-features=Translate,MediaRouter,OptimizationHints,DialMediaRouteProvider,AutofillServerCommunication",
		"--disable-quic",
		"--enable-automation",
		fmt.Sprintf("--window-size=%d,%d", width, height+headlessFrame), "--force-device-scale-factor=1",
		"--lang=en-US", "--force-color-profile=srgb",
		"--disable-gpu",
	}
	if webgl {
		args = append(args, "--enable-unsafe-swiftshader")
	}
	return append(args, "about:blank")
}

// headlessFrame is what headless Chrome takes off its window's height for its frame.
const headlessFrame = 200

// proxyAddr is the launcher's proxy, in the unit's network namespace.
const proxyAddr = "127.0.0.1:3128"

// Viewport limits (a desktop's or a phone's page).
const (
	minSide = 200
	maxSide = 4096
)

// proxyTarget is where one of Chrome's proxy requests goes: Chrome sends names (it resolves
// nothing itself through a proxy) or address literals. A name of the chat's localhost goes to
// the chat's loopback (loopbackHost), any other to the chat's egress, which decides as it does
// for the chat itself (loop.go). Refused here, for a clear page: an unspecified address
// (Chrome refuses 0.0.0.0 and [::] itself; this doesn't rely on it), an interface's zone, and
// Switchboard's own ports on the chat's localhost (the runner and the manager refuse those
// again, outside the unit, which is what holds).
func proxyTarget(hostport string) (host, port string, err error) {
	h, p, err := net.SplitHostPort(hostport)
	if err != nil {
		return "", "", err
	}
	n, err := strconv.Atoi(p)
	if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != p {
		return "", "", fmt.Errorf("%q isn't a port", p)
	}
	if a, err := netip.ParseAddr(strings.Trim(h, "[]")); err == nil {
		if a.Zone() != "" { // (an interface of this machine's is nothing a page may name)
			return "", "", fmt.Errorf("%q names an interface", h)
		}
		if a.IsUnspecified() {
			return "", "", fmt.Errorf("%s is no address to connect to", h)
		}
		h = a.String()
	} else {
		h = strings.ToLower(strings.TrimSuffix(h, "."))
		if !hostName(h) {
			return "", "", fmt.Errorf("%q isn't a host name", h)
		}
	}
	if loopbackHost(h) && switchboardPort(n) {
		return "", "", fmt.Errorf("port %d of the chat's localhost is Switchboard's own: its browser can't open it", n)
	}
	return h, p, nil
}

// hostName: letters, digits, '-' and '_' in dot-separated labels of 1 to 63, at most 253.
func hostName(h string) bool {
	if h == "" || len(h) > 253 {
		return false
	}
	for _, l := range strings.Split(h, ".") {
		if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return false
		}
		for _, c := range l {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
				return false
			}
		}
	}
	return true
}
