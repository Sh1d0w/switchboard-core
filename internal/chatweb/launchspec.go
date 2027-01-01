package chatweb

import (
	"errors"
	"fmt"
	"path/filepath"
)

// LaunchSpec is what the manager hands the launcher (/sb/spec.json in the unit).
type LaunchSpec struct {
	Mode string `json:"mode"` // system | user | chain (units.go)
	// OwnPIDs: Chrome in a user and pid namespace of its own (systemd before 257; the chain)
	OwnPIDs bool `json:"own_pids"`
	// PIDsUnit: the launcher is pid 1 of the unit's own pid namespace (PrivatePIDs=yes)
	PIDsUnit bool   `json:"pids_unit"`
	Chrome   string `json:"chrome"` // the pinned version (the profile's downgrade check)
	Width    int    `json:"width"`  // the viewport
	Height   int    `json:"height"`
	WebGL    bool   `json:"webgl,omitempty"` // software WebGL (the project's switch, D15)
	IdleS    int    `json:"idle_s"`          // stop after this long without CDP use (0: never)
	AgentS   int    `json:"agent_gone_s"`    // stop after this long without the machine agent on ctl.sock
	StartS   int    `json:"start_s"`         // give up Chrome's start (and its gate) after this long
	// Chain only (host paths, read before the launcher moves into the root): the root and the
	// chat's folder; UID is Chrome's user inside (Chrome refuses uid 0)
	Root string `json:"root,omitempty"`
	Chat string `json:"chat,omitempty"`
	UID  int    `json:"uid,omitempty"`
}

func (s LaunchSpec) check() error {
	switch s.Mode {
	case "system", "user":
	case "chain":
		if !filepath.IsAbs(s.Root) || !filepath.IsAbs(s.Chat) || s.UID <= 0 {
			return errors.New("launch: a chain needs the root, the chat's folder and a user")
		}
	default:
		return fmt.Errorf("launch: mode %q", s.Mode)
	}
	if !versionRe.MatchString(s.Chrome) {
		return errors.New("launch: no Chrome version")
	}
	if s.Width < minSide || s.Width > maxSide || s.Height < minSide || s.Height > maxSide {
		return fmt.Errorf("launch: a viewport of %d × %d", s.Width, s.Height)
	}
	return nil
}

// launchState is what the launcher says about its browser (ctl.sock status, state.json).
type launchState struct {
	State     string `json:"state"` // starting | running | stopping | stopped | failed
	Reason    string `json:"reason,omitempty"`
	By        string `json:"by,omitempty"`
	StartedAt int64  `json:"started_at"`
	StartMs   int64  `json:"start_ms,omitempty"`
	LastUse   int64  `json:"last_use,omitempty"` // ms since the epoch: CDP use
	Version   string `json:"version,omitempty"`  // Chrome's, as it says
	// Note is one line for the chat (the profile was reset, …)
	Note string `json:"note,omitempty"`
}

// chatBinds are a chat's folders and where the unit sees them (host path, view path).
func chatBinds(chat string) [][2]string {
	return [][2]string{
		{filepath.Join(chat, "profile"), viewProfile},
		{filepath.Join(chat, "cache"), viewCache},
		{filepath.Join(chat, "share"), viewShare},
		{filepath.Join(chat, "run"), viewRun},
		{filepath.Join(chat, "net"), viewNet},
	}
}
