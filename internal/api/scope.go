package api

import (
	"sort"
	"strings"
	"sync"
)

// classifyRoute gives a registered route's scope: the appendix's table (route scopes,
// guards and client changes) as rules, so every route of this package is covered and a new
// one can't slip in unclassified (route_scope_test.go checks the whole set). The special
// cases (answer, messages) keep their finer rules: answering an approval needs an Owner or
// the approve capability; a message's push/PR grant needs an Owner.

// classifyRoute: "public" (in publicRoutes), "owner+confirm" (a confirm token), "owner",
// "device" (any paired device).
func classifyRoute(pattern string) string {
	if _, ok := publicRoutes[pattern]; ok {
		return "public"
	}
	// owner+confirm (32): the changes that hand out access, move backups, replace a server
	// or change what a project may do; plus the vault's export, rotate and the forgetting of
	// retired keys (the new-routes table: each needs a confirmation)
	switch pattern {
	case "PUT /api/v1/backup/destination",
		"POST /api/v1/backup/enable",
		"POST /api/v1/backup/forget",
		"POST /api/v1/connections/github",
		"POST /api/v1/connections/github/token",
		"POST /api/v1/connections/gitlab",
		"DELETE /api/v1/connections/{id}",
		"PATCH /api/v1/connections/{id}",
		"DELETE /api/v1/machines/{id}",
		"POST /api/v1/mcp/servers",
		"DELETE /api/v1/mcp/servers/{id}",
		"PATCH /api/v1/mcp/servers/{id}",
		"POST /api/v1/openrouter/auth",
		"POST /api/v1/openrouter/connect",
		"DELETE /api/v1/projects/{id}",
		"PATCH /api/v1/projects/{id}",
		"POST /api/v1/projects/{id}/build",
		"DELETE /api/v1/projects/{id}/registry-logins/{host}",
		"PUT /api/v1/projects/{id}/registry-logins/{host}",
		"DELETE /api/v1/projects/{id}/secrets/{name}",
		"PUT /api/v1/projects/{id}/secrets/{name}",
		"POST /api/v1/providers",
		"DELETE /api/v1/providers/{id}",
		"PATCH /api/v1/providers/{id}",
		"POST /api/v1/restore",
		"POST /api/v1/restore/list",
		"POST /api/v1/server/restart",
		"POST /api/v1/server/update",
		"PUT /api/v1/settings/repositories",
		"POST /api/v1/vault/export",
		"POST /api/v1/vault/retired-keys/forget",
		"POST /api/v1/vault/rotate":
		return "owner+confirm"
	}
	// the Owner's own surface: everything that changes the pool, the models, the projects'
	// shape, Operator, the backups' settings and the server's own settings
	if ownerRoute(pattern) {
		return "owner"
	}
	// any paired device (Owner included) reads and works the chats, projects, feed and inbox
	return "device"
}

// ownerRoute: the routes an Owner device alone may use (the appendix's owner table).
func ownerRoute(pattern string) bool {
	m, p, _ := strings.Cut(pattern, " ")
	switch m {
	case "GET":
		switch p {
		case "/api/v1/backup", "/api/v1/backup/list", "/api/v1/export", "/api/v1/export/preview",
			"/api/v1/log", "/api/v1/machines", "/api/v1/machines/{id}/resources", "/api/v1/machines/{id}/storage",
			"/api/v1/machines/{id}/usage", "/api/v1/mcp/catalog", "/api/v1/mcp/servers",
			"/api/v1/operator", "/api/v1/operator/conversations/{id}/events", "/api/v1/operator/proposals",
			"/api/v1/operator/stream", "/api/v1/projects/{id}/mcp", "/api/v1/projects/{id}/memory-tidy",
			"/api/v1/projects/{id}/pulls", "/api/v1/projects/{id}/registry-logins",
			"/api/v1/projects/{id}/pulls/{repo}/{n}/preview", "/api/v1/projects/{id}/pulls/{repo}/{n}/media",
			"/api/v1/projects/{id}/pulls/{repo}/{n}/diff",
			// GET /api/v1/providers is NOT here: every paired device reads it (metadata
			// only — the key is json:"-"); both apps' main UI needs it for model labels,
			// and a Device-scope phone that can't read it dead-ends at the model gate
			// (adding a provider is owner+confirm). The account and catalog reads stay
			// the Owner's. (access-decisions.md, 2026-12-17.)
			"/api/v1/providers/{id}/account", "/api/v1/providers/{id}/catalog",
			"/api/v1/resources", "/api/v1/resources/setup", "/api/v1/restore",
			"/api/v1/settings/resources", "/api/v1/settings/uploads", "/api/v1/vault",
			"/api/v1/websearch",
			// the Owner's device management (the appendix's new routes)
			"/api/v1/auth/audit", "/api/v1/auth/confirmations", "/api/v1/auth/confirmations/{id}",
			"/api/v1/auth/devices":
			return true
		}
	case "POST":
		switch p {
		case "/api/v1/automations", "/api/v1/automations/preview", "/api/v1/automations/restore",
			"/api/v1/automations/{id}/run", "/api/v1/backup/run", "/api/v1/backup/test", "/api/v1/backup/verify",
			"/api/v1/machines", "/api/v1/machines/{id}/resources/setup", "/api/v1/machines/{id}/resources/stop",
			"/api/v1/machines/{id}/rotate", "/api/v1/machines/{id}/storage/clean",
			"/api/v1/mcp/auth/complete", "/api/v1/mcp/servers/{id}/auth",
			"/api/v1/mcp/servers/{id}/disconnect", "/api/v1/mcp/servers/{id}/refresh-tools",
			"/api/v1/models/test", "/api/v1/operator/conversations", "/api/v1/operator/conversations/{id}/messages",
			"/api/v1/operator/conversations/{id}/stop", "/api/v1/operator/proposals/{id}/answer",
			"/api/v1/projects", "/api/v1/projects/{id}/archive/delete", "/api/v1/projects/{id}/artifacts/delete",
			"/api/v1/projects/{id}/memory-tidy", "/api/v1/projects/{id}/memory/revert",
			// a merge from the Ready to merge lane: the user's click, gated (core/prpreview.go)
			"/api/v1/projects/{id}/pulls/{repo}/{n}/merge",
			// the user's comment on a request, posted by the project's connection (core/prdiff.go)
			"/api/v1/projects/{id}/pulls/{repo}/{n}/comments",
			"/api/v1/projects/{id}/repos/{repo}/resync",
			"/api/v1/projects/{id}/schedules", "/api/v1/projects/{id}/skill-imports",
			"/api/v1/projects/{id}/skill-imports/{iid}/install",
			"/api/v1/providers/{id}/refresh", "/api/v1/resources/setup", "/api/v1/schedules/{id}/run",
			"/api/v1/websearch/restart", "/api/v1/websearch/test",
			// the client's acknowledgement that it kept a vault export (no confirm: it hands
			// out nothing, and the export it names was confirmed)
			"/api/v1/vault/export/ack",
			// the Owner's device management (the appendix's new routes)
			// (POST /api/v1/auth/devices/{id}/revoke is NOT here: any paired device signs
			// itself out with it; the handler keeps revoking another device the Owner's)
			"/api/v1/auth/pair/code", "/api/v1/auth/confirmations", "/api/v1/auth/confirmations/{id}/answer",
			"/api/v1/auth/enforce":
			return true
		}
	case "PUT":
		switch p {
		case "/api/v1/artifacts/{id}", "/api/v1/backup/schedule",
			"/api/v1/machines/{id}/resources/android-limit", "/api/v1/machines/{id}/resources/browser-limit",
			"/api/v1/memory-search", "/api/v1/operator/settings",
			"/api/v1/projects/{id}/mcp/{server}", "/api/v1/projects/{id}/memory-tidy",
			"/api/v1/projects/{id}/memory/{path...}", "/api/v1/projects/{id}/skills/{name}",
			"/api/v1/projects/{id}/skills/{name}/files/{path...}", "/api/v1/providers/{id}/models",
			// staging an update: the POST that installs it is confirmed, and names these
			// files' SHA-256s, so one confirmation covers the whole update
			"/api/v1/server/update/{file}",
			"/api/v1/schedules/{id}", "/api/v1/settings/advisor", "/api/v1/settings/resources",
			"/api/v1/settings/retention", "/api/v1/settings/uploads", "/api/v1/websearch":
			return true
		}
	case "PATCH":
		switch p {
		case "/api/v1/automations/{id}", "/api/v1/models/{id...}",
			"/api/v1/threads/{id}", "/api/v1/threads/{id}/review/comments/{cid}",
			// the machine's own settings (name, capacity, drain, price, docker_no_vm):
			// the pool is the Owner's to shape
			"/api/v1/machines/{id}",
			// the Owner's device management (the appendix's new routes)
			"/api/v1/auth/devices/{id}":
			return true
		}
	case "DELETE":
		switch p {
		case "/api/v1/artifacts/{id}", "/api/v1/automations/{id}", "/api/v1/mcp/auth/{state}",
			"/api/v1/openrouter/auth/{state}",
			"/api/v1/operator/conversations", "/api/v1/operator/conversations/{id}",
			"/api/v1/projects/{id}/cache", "/api/v1/projects/{id}/mcp/{server}",
			"/api/v1/projects/{id}/memory/{path...}", "/api/v1/projects/{id}/skill-imports/{iid}",
			"/api/v1/projects/{id}/skills/{name}", "/api/v1/projects/{id}/skills/{name}/files/{path...}",
			"/api/v1/schedules/{id}", "/api/v1/threads/{id}",
			// a machine's shared resources (its caches) are the pool's, not any device's
			"/api/v1/machines/{id}/resources/shared/{item}",
			// the Owner's device management: cancelling a confirmation this device raised
			"/api/v1/auth/confirmations/{id}":
			return true
		}
	}
	return false
}

// adminRoutes: the Owner's surface the device-auth hardening added (device management,
// confirmations, the audit log, enforce, the vault, machine token rotation). No released
// client calls them, so an unpaired caller is refused them in every mode: optional and grace
// serve old clients on the pre-hardening owner routes only (the middleware checks this before
// it lets an unpaired caller through).
var adminRoutes = []string{
	"GET /api/v1/auth/audit",
	"GET /api/v1/auth/confirmations",
	"GET /api/v1/auth/confirmations/{id}",
	"GET /api/v1/auth/devices",
	"PATCH /api/v1/auth/devices/{id}",
	"POST /api/v1/auth/pair/code",
	"POST /api/v1/auth/confirmations",
	"POST /api/v1/auth/confirmations/{id}/answer",
	"DELETE /api/v1/auth/confirmations/{id}",
	"POST /api/v1/auth/devices/{id}/revoke",
	"POST /api/v1/auth/enforce",
	"GET /api/v1/vault",
	"POST /api/v1/vault/export",
	"POST /api/v1/vault/export/ack",
	"POST /api/v1/vault/retired-keys/forget",
	"POST /api/v1/vault/rotate",
	"POST /api/v1/machines/{id}/rotate",
}

// isAdminRoute is whether a registered pattern is one of the hardening's admin routes
// (resolveScope hands the matched pattern over, so an exact match is the whole test).
func isAdminRoute(pattern string) bool {
	for _, p := range adminRoutes {
		if p == pattern {
			return true
		}
	}
	return false
}

// registered records the routes the server serves (every registration path records itself:
// the h closure, the connect pages and the machine routes). The contract test reads it: a
// route without a scope entry fails the build, and a scope entry that serves nothing is
// stale.
var registered struct {
	mu sync.Mutex
	m  map[string]bool
}

func recordRegistered(pattern string) {
	registered.mu.Lock()
	defer registered.mu.Unlock()
	if registered.m == nil {
		registered.m = map[string]bool{}
	}
	registered.m[pattern] = true
}

func registeredRoutes() []string {
	registered.mu.Lock()
	defer registered.mu.Unlock()
	out := make([]string, 0, len(registered.m))
	for p := range registered.m {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func scopeEntries() []string {
	scopes.mu.RLock()
	defer scopes.mu.RUnlock()
	out := make([]string, 0, len(scopes.m))
	for p := range scopes.m {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}
