package chatdev

import "github.com/Sh1d0w/switchboard-core/internal/sidecar"

// (the no-follow helpers' tests below drive the shared ones, as the manager does)
var (
	openBeneath = sidecar.OpenBeneath
	errNotOurs  = sidecar.ErrNotOurs
)
