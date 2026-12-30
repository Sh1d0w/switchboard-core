// Package claudecode is the official Claude Code binary, for the chats whose model is a Claude
// subscription's (internal/core/claudesub.go): npm's platform package, pinned by
// claude-code.lock (only scripts/bump-claude-code moves it). Claude Code never updates itself in
// a chat (DISABLE_AUTOUPDATER, DISABLE_UPDATES, and the folder is read-only); a new pin comes
// with a Switchboard release.
package claudecode

import (
	_ "embed"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/pinnedbin"
)

//go:embed claude-code.lock
var lockJSON []byte

var program = pinnedbin.Program{Name: "Claude Code", Folder: "claude-code", File: "claude", Entry: "package/claude",
	Lock: pinnedbin.ReadLock("Claude Code", lockJSON),
	Allowed: func(u string) bool {
		return strings.HasPrefix(u, "https://registry.npmjs.org/@anthropic-ai/claude-code-linux-")
	}}

// Pin is the pinned release.
func Pin() pinnedbin.Lock { return program.Lock }

// Version is the pinned version.
func Version() string { return program.Lock.Version }

// MountPath is where containers see its folder, and Binary the program in it (OpenCode
// runs it: OPENCODE_CLAUDE_PATH).
const (
	MountPath = "/sb/claude"
	Binary    = MountPath + "/claude"
)

// Installer keeps it in a machine's data directory.
type Installer = pinnedbin.Installer

// New is the installer for dataDir.
func New(dataDir string) *Installer { return pinnedbin.New(program, dataDir) }
