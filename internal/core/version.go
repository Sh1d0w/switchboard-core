package core

// Build is this build's version (scripts/version.sh), set at build time with
// -ldflags "-X switchboard/internal/core.Build=...": the same for the app, the control plane
// and its machines. "dev" when built without it.
var Build = "dev"

// SameBuild says whether a machine runs this control plane's build. A "dev" build on either
// side matches any (only the runner and protocol, Version, must then agree).
func SameBuild(other string) bool {
	return Build == "dev" || other == "dev" || other == Build
}

// APIVersion is the level of the client API (/api/v1) this server speaks, in /health and
// /whoami as "api". It goes up when a client must be updated to work with the server. Apps from
// another repository (Android) compare it instead of Build, whose commit count is this
// repository's alone. 2: @model in a chat other than the coordinator asks a consult agent
// instead of switching the chat's model (threads' consult, the consult events, end-consult).
const APIVersion = 2
