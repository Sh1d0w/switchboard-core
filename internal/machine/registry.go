package machine

import (
	"encoding/json"
	"errors"

	"github.com/Sh1d0w/switchboard-core/internal/chatvm"
)

// The projects' registry logins for this machine's image cache (core/registrylogins.go,
// chatvm/logins.go): the whole set this machine should hold, replacing what it held, kept in
// the cache's memory only: never written to disk, never logged (the errors below never say
// what the payload held). Each poll reports the generations held, and the control plane
// sends the set again when they differ from what it should be.

var errRegistryLogins = errors.New("bad registry logins")

// registryLogins takes a "registry_logins" command.
func (a *Agent) registryLogins(payload json.RawMessage) error {
	var req struct {
		Sets map[string]chatvm.RegistryLoginSet `json:"sets"`
	}
	if json.Unmarshal(payload, &req) != nil || req.Sets == nil {
		return errRegistryLogins
	}
	for p := range req.Sets {
		if !validID(p) {
			return errRegistryLogins
		}
	}
	if a.vms == nil {
		return nil // (no Docker for agents here: nothing pulls through a cache)
	}
	a.vms.SetRegistryLogins(req.Sets)
	return nil
}

// registryGens is what the poll reports: the generation of each project's logins held (nil:
// no image cache here, so none is ever sent).
func (a *Agent) registryGens() map[string]int64 {
	if a.vms == nil {
		return nil
	}
	return a.vms.RegistryGens()
}
