package chatvm

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

// LaunchSpec is what the manager hands the launcher (spec.json in the VM's run folder), with
// paths as the unit sees them.
type LaunchSpec struct {
	Kernel, Initrd, Root string // the guest image (read-only)
	Data                 string // the chat's disk (qcow2)
	Backing              string `json:",omitempty"` // its backing disk (raw), if any
	Seed                 string // the seed disk
	Work                 string // the chat's workspace (shared over virtiofs)
	Run                  string // the run folder: virtiofsd's socket, the console log, QEMU's temporary files
	CID                  uint32
	MemMB, CPUs          int
	UID, GID             int // the chat's user: guest root's files are its
	SubUID, SubGID       int // the first of 65535 subordinate ids for the guest's other users (0: none)
}

// virtiofsdPath finds virtiofsd (Debian and Ubuntu put it in /usr/libexec; others in PATH).
func virtiofsdPath() string {
	for _, p := range []string{"/usr/libexec/virtiofsd", "/usr/lib/qemu/virtiofsd", "/usr/lib/virtiofsd"} {
		if fi, err := os.Stat(p); err == nil && fi.Mode()&0o111 != 0 {
			return p
		}
	}
	if p, err := exec.LookPath("virtiofsd"); err == nil {
		return p
	}
	return ""
}

func qemuPath() string {
	name := qemuProgram(runtime.GOARCH)
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	for _, d := range []string{"/usr/bin", "/usr/local/bin"} {
		if _, err := os.Stat(filepath.Join(d, name)); err == nil {
			return filepath.Join(d, name)
		}
	}
	return ""
}

// EngineSpec is an engine's settings, written by the host (engine.json in the chat's folder),
// with the paths as the unit sees them.
type EngineSpec struct {
	Token   string `json:"token"`   // asked of every connection to the agent
	Bin     string `json:"bin"`     // the engine's programs (dockerd, rootlesskit, …)
	Program string `json:"program"` // swbctl
	Chat    string `json:"chat"`    // the chat's folder: data/ (Docker's), run/ (the engine's own)
	Egress  string `json:"egress"`  // the host's socket for the egress proxy
	Mirror  string `json:"mirror"`  // the host's socket for the registry cache ("": none)
	// UID and GID: the engine is in a container (boxUnits), started as its root, and goes on as
	// these (0: a systemd unit, which has the chats' user already)
	UID int `json:"uid,omitempty"`
	GID int `json:"gid,omitempty"`
}

// GuestStats is what the guest tells the host about itself.
type GuestStats struct {
	Containers int      `json:"containers"` // running
	Ports      []uint16 `json:"ports"`      // TCP ports its containers publish
	MemUsed    int64    `json:"mem_used"`   // bytes (total less available)
}
