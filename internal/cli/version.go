package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/release"
)

// VersionInfo is `swbctl version --json`: this build and the levels it speaks
// (docs/site/reference/versions.md; the release job checks it against compat.json).
type VersionInfo struct {
	Version     string `json:"version"`
	API         int    `json:"api"`
	APIMin      int    `json:"api_min"`
	Protocol    int    `json:"protocol"`
	SetupSchema int    `json:"setup_schema"`
	Go          string `json:"go"`
	OS          string `json:"os"`
	Arch        string `json:"arch"`
	// Keys are the release keys this build trusts (id and status: current, next, retired, or
	// test in a dry-run build); empty while internal/release/keys.go holds the placeholder.
	Keys []release.Key `json:"keys"`
}

func versionInfo() VersionInfo {
	return VersionInfo{Version: core.Build, API: core.APIVersion, APIMin: core.APIMin, Protocol: core.ProtocolVersion,
		SetupSchema: core.SetupSchema, Go: runtime.Version(), OS: runtime.GOOS, Arch: runtime.GOARCH, Keys: release.Keys()}
}

// versionEntry is `swbctl version [--json | --compare A B]`. Plain, it prints this build's
// version alone on one line, and asks no server: the server's updater, the machine's
// self-update and setup-host.sh compare that line.
//
// --compare prints older, same or newer (A against B), or unknown when they can't be ordered
// (a dev build, "none", anything else), and exits 0; anything but two versions exits 2.
func versionEntry(_ context.Context, env *Env, args []string) error {
	switch {
	case len(args) == 0:
		fmt.Fprintln(env.Stdout, core.Build)
	case args[0] == "--json" || args[0] == "-json":
		if len(args) != 1 {
			return usagef("usage: swbctl version --json")
		}
		b, _ := json.Marshal(versionInfo())
		fmt.Fprintln(env.Stdout, string(b))
	case args[0] == "--compare" || args[0] == "-compare":
		if len(args) != 3 {
			return usagef("usage: swbctl version --compare A B")
		}
		fmt.Fprintln(env.Stdout, release.CompareWord(args[1], args[2]))
	default:
		return usagef("usage: swbctl version [--json | --compare A B]")
	}
	return nil
}
