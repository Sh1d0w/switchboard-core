package link

import "github.com/Sh1d0w/switchboard-core/internal/machine"

// What the computer that holds the token answers itself; its control plane answers the rest
// (/machine/v1/…).
const (
	PathHello    = "/link/v1/hello"
	PathReload   = "/link/v1/token/reload"
	PathRotate   = "/link/v1/token/rotate"
	PathAccepted = "/link/v1/token/accepted"
	PathUpdate   = "/link/v1/update"
	PathRemoved  = "/link/v1/removed"
)

// Hello is what a helper is told as its link begins.
type Hello struct {
	Build  string           `json:"build"`  // both ends are of one build
	Server string           `json:"server"` // the control plane's address
	Host   machine.HostInfo `json:"host"`
}

// Reloaded answers PathReload.
type Reloaded struct {
	Another bool `json:"another"` // there is another token to try
}

// Rotate asks PathRotate; its answer never holds the token.
type Rotate struct {
	Boot string `json:"boot"`
}
