package chatdev

import "github.com/Sh1d0w/switchboard-core/internal/sidecar"

// LaunchSpec is what the manager hands the launcher (spec.json in the device folder).
type LaunchSpec struct {
	Mode     string `json:"mode"`     // device (a chat's) | base (build a base device, then shut it down)
	Dev      string `json:"dev"`      // the device folder (writable)
	Emulator string `json:"emulator"` // the emulator's folder (has emulator, qemu/…)
	Image    string `json:"image"`    // the system image folder
	SDK      string `json:"sdk"`      // ANDROID_SDK_ROOT (a folder with platforms/)
	LibPath  string `json:"lib_path,omitempty"`
	API      int    `json:"api"`
	Profile  string `json:"profile"`
	IdleS    int    `json:"idle_s"`        // stop after this long without adb traffic (0: never)
	AgentS   int    `json:"agent_gone_s"`  // stop after this long without the machine agent on ctl.sock
	BootS    int    `json:"boot_s"`        // give up the boot after this long
	Net      string `json:"net,omitempty"` // the folder of the chat's egress socket ("": no network)
	OwnNS    bool   `json:"own_ns"`        // make its own user and network namespace (no root: ns_linux.go)
}

// Files in a device's runtime folder (<dev>/run).
const (
	ctlSock    = "ctl.sock"    // the machine agent's: status, stop, screen
	adbSock    = "adb.sock"    // the device's adb (the manager relays the chat's to it)
	egressSock = "egress.sock" // the chat's egress, in spec.Net, served by the manager (absent: no network)
	stateFile  = "state.json"  // the launcher's last word (why it stopped)
	consoleLog = "console.log"
)

// launchState is what the launcher says about the device (ctl.sock status, state.json).
type launchState struct {
	State     string `json:"state"` // starting | running | stopping | stopped | failed
	Reason    string `json:"reason,omitempty"`
	By        string `json:"by,omitempty"`
	StartedAt int64  `json:"started_at"`
	BootMs    int64  `json:"boot_ms,omitempty"`
	LastADB   int64  `json:"last_adb,omitempty"` // ms since the epoch
	Booted    bool   `json:"booted"`
	Width     int    `json:"width,omitempty"`
	Height    int    `json:"height,omitempty"`
	Version   string `json:"version,omitempty"` // the emulator's
}

type stopReq struct{ by, reason string }

// ScreenType is the screen stream's content type.
const ScreenType = sidecar.ScreenType
