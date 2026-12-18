package chatweb

import "github.com/Sh1d0w/switchboard-core/internal/sidecar"

// States, as the resource lists show them (the device's).
const (
	Preparing = "preparing"
	Starting  = "starting"
	Running   = "running"
	Stopping  = "stopping"
	Stopped   = "stopped"
	Failed    = "failed"
)

// Who or what stopped a browser (the resource's `by`, as the device's).
const (
	ByAgent   = "agent"
	ByUser    = "user"
	ByIdle    = "idle"
	ByChat    = "chat"
	ByMachine = "machine"
	ByError   = "error"
	// ByDisk: its files passed the disk cap
	ByDisk = "disk"
)

// Files in a browser's run folder (chats/<chat>/run, /sb/run in the unit).
const (
	ctlSock   = "ctl.sock"   // the machine agent's: status, stop
	cdpSock   = "cdp.sock"   // Chrome's debugging port (the manager relays the chat's to it)
	stateFile = "state.json" // the launcher's last word (why it stopped)
	chromeLog = "chrome.log"
	// egressSock is the chat's egress, in the net folder, served by the manager (absent: no
	// network)
	egressSock = "egress.sock"
)

// The unit's view (fixed paths: the image has their mount points).
const (
	viewProfile = "/sb/profile"
	viewCache   = "/sb/cache"
	viewShare   = "/sb/browser"
	viewRun     = "/sb/run"
	viewNet     = "/sb/net"
	viewSpec    = "/sb/spec.json"
	viewProg    = "/sb/swbctl"
	viewChrome  = "/opt/chrome/chrome"
	// rootMarker is the image's own file: the launcher's root is the image's, not the host's
	rootMarker     = "/etc/sb-browser-root"
	rootMarkerText = "switchboard-browser-root\n"
)

var (
	writeFileAtomic = sidecar.WriteFileAtomic
	io64k           = sidecar.IO64k
)

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
