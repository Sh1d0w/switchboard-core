// Package antigravity is Google's official Antigravity CLI (agy), unmodified, for the chats on the
// user's Antigravity plan. antigravity.lock pins it to the archives Google's release manifest
// names, whose SHA-512 were checked when the lock was written. It never updates itself in a
// container (AGY_CLI_DISABLE_AUTO_UPDATE, and the folder is read-only).
package antigravity

import (
	_ "embed"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/pinnedbin"
)

//go:embed antigravity.lock
var lockJSON []byte

var program = pinnedbin.Program{Name: "Antigravity", Folder: "antigravity", File: "agy", Entry: "antigravity",
	Lock: pinnedbin.ReadLock("Antigravity", lockJSON),
	Allowed: func(u string) bool {
		return strings.HasPrefix(u, "https://storage.googleapis.com/antigravity-public/antigravity-cli/")
	}}

// Pin is the pinned release.
func Pin() pinnedbin.Lock { return program.Lock }

// Version is the pinned version.
func Version() string { return program.Lock.Version }

// MountPath is where containers see its folder, and Binary the program in it.
const (
	MountPath = "/sb/agy"
	Binary    = MountPath + "/agy"
)

// Installer keeps it in a machine's data directory.
type Installer = pinnedbin.Installer

// New is the installer for dataDir.
func New(dataDir string) *Installer { return pinnedbin.New(program, dataDir) }
