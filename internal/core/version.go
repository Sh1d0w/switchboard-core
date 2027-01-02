package core

import "github.com/Sh1d0w/switchboard-core/internal/release"

// Build is this build's version (scripts/version.sh), set at build time with
// -ldflags "-X github.com/Sh1d0w/switchboard-core/internal/core.Build=...": the same for swbctl,
// the control plane and its machines (one binary). "dev" when built without it.
var Build = "dev"

// SameBuild says whether a machine runs this control plane's build. A control plane that isn't
// a development build (release.IsDevBuild) wants exactly its own build. On a development one, a
// "dev" build on either side matches any (only the runner and protocol, Version, must then agree).
func SameBuild(other string) bool {
	if other == Build {
		return true
	}
	if !release.IsDevBuild(Build) {
		return false
	}
	return Build == "dev" || other == "dev"
}

// The levels below are a public contract: docs/site/reference/versions.md says what each
// means and when it goes up, docs/site/reference/compat.json records them, and
// internal/api/contract_test.go keeps the two equal. A level changes only with its compat.json
// row, in the same change.

// APIVersion is the level of the client API (/api/v1) this server speaks, in /health and
// /whoami as "api", and the level swbctl speaks as a client (Switchboard-Client-Api). It goes
// up whenever a client could need to know (a new endpoint, field or event a client gates a
// feature on, and every breaking change); see versions.md for when an additive raise is
// allowed yet. Apps from another repository (Android) compare it, never Build.
// 2: @model in a chat other than the coordinator asks a consult agent instead of switching
// the chat's model (threads' consult, the consult events, end-consult).
// 3: a project's stage agents (its stages); the server's default advisor is gone.
// 4: the agent model's effort (a project's default_agent_effort).
// 5: a plan page's answer buttons (POST /artifacts/{id}/answer).
// 6: the ChatGPT plan (the kind chatgpt-plan, /chatgpt-plan/…, the usage report's chatgpt_plan).
// 7: the Grok plan (the kind grok-plan, /grok-plan/…, the usage report's grok_plan, plan_kind in a
// plan's error events).
const APIVersion = 7

// APIMin is the oldest client level this server still serves, in /health and /whoami as
// "api_min": a client that declares a lower level (Switchboard-Client-Api) gets 426. It is
// also the oldest server level swbctl works with. It goes up only to a level that removed,
// renamed or changed the meaning of something, and only once released versions of both apps
// speak that level.
const APIMin = 1

// SetupSchema is the schema of `swbctl setup --json`'s NDJSON stream (the hello line's
// "schema"). It goes up only when an existing event changes meaning; new events and fields
// are additive.
const SetupSchema = 1
