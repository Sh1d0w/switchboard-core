package api

import (
	"strings"
	"testing"
)

// TestRouteScopeGolden: the checked-in golden table — every registered route and the scope it
// must have. The old check compared the scope map to classifyRoute itself, so a route could
// change scope (or ship new and unlisted, defaulting to Device) without any test noticing.
// This one fails on either, and the diff it shows is the review: a scope change updates the
// table here, deliberately.
func TestRouteScopeGolden(t *testing.T) {
	newTestAPI(t)
	isMachine := func(p string) bool { return strings.Contains(p, "/machine/") }
	got := map[string]string{}
	for _, p := range registeredRoutes() {
		if isMachine(p) {
			continue
		}
		sc := scopeOf(p)
		s := sc.scope
		if sc.confirm {
			s += "+confirm"
		}
		got[p] = s
	}
	for p, want := range goldenRouteScopes {
		sc, ok := got[p]
		if !ok {
			t.Errorf("route %s is gone (or never registered): the golden table is stale", p)
			continue
		}
		if sc != want {
			t.Errorf("route %s: scope %q, want %q — a scope change shows here: review it, then update the golden table", p, sc, want)
		}
	}
	for p := range got {
		if _, ok := goldenRouteScopes[p]; !ok {
			t.Errorf("route %s is new: give it a scope in goldenRouteScopes, reviewed as a diff", p)
		}
	}
}

// TestRouteScopeTablesDisjoint: a route the owner+confirm switch covers is not also in
// ownerRoute's list — the switch answers first, and a second entry is dead, misleading the
// next reader about which rule applies.
func TestRouteScopeTablesDisjoint(t *testing.T) {
	newTestAPI(t)
	for _, p := range registeredRoutes() {
		if strings.Contains(p, "/machine/") {
			continue
		}
		if classifyRoute(p) == "owner+confirm" && ownerRoute(p) {
			t.Errorf("route %s is in both the owner+confirm switch and ownerRoute's list: remove it from ownerRoute", p)
		}
	}
}

// goldenRouteScopes is the checked-in route → scope table (the appendix's route scopes).
// Machine protocol routes are out (they keep their own sbm_ tokens and never reach the
// device auth).
var goldenRouteScopes = map[string]string{
	"DELETE /api/v1/artifacts/{id}":                                 "owner",
	"DELETE /api/v1/auth/confirmations/{id}":                        "owner",
	"DELETE /api/v1/automations/{id}":                               "owner",
	"DELETE /api/v1/connections/{id}":                               "owner+confirm",
	"DELETE /api/v1/machines/{id}":                                  "owner+confirm",
	"DELETE /api/v1/machines/{id}/resources/shared/{item}":          "owner",
	"DELETE /api/v1/mcp/auth/{state}":                               "owner",
	"DELETE /api/v1/mcp/servers/{id}":                               "owner+confirm",
	"DELETE /api/v1/openrouter/auth/{state}":                        "owner",
	"DELETE /api/v1/operator/conversations":                         "owner",
	"DELETE /api/v1/operator/conversations/{id}":                    "owner",
	"DELETE /api/v1/operator/conversations/{id}/following/{chat}":   "owner",
	"DELETE /api/v1/operator/conversations/{id}/attachments/{sha}":  "owner",
	"DELETE /api/v1/pending-spawns/{id}":                            "device",
	"DELETE /api/v1/projects/{id}":                                  "owner+confirm",
	"DELETE /api/v1/projects/{id}/cache":                            "owner",
	"DELETE /api/v1/projects/{id}/mcp/{server}":                     "owner",
	"DELETE /api/v1/projects/{id}/memory/{path...}":                 "owner",
	"DELETE /api/v1/projects/{id}/registry-logins/{host}":           "owner+confirm",
	"DELETE /api/v1/projects/{id}/secrets/{name}":                   "owner+confirm",
	"DELETE /api/v1/projects/{id}/skill-imports/{iid}":              "owner",
	"DELETE /api/v1/projects/{id}/skills/{name}":                    "owner",
	"DELETE /api/v1/projects/{id}/skills/{name}/files/{path...}":    "owner",
	"DELETE /api/v1/providers/{id}":                                 "owner+confirm",
	"DELETE /api/v1/schedules/{id}":                                 "owner",
	"DELETE /api/v1/threads/{id}":                                   "owner",
	"DELETE /api/v1/threads/{id}/attachments/{sha}":                 "device",
	"DELETE /api/v1/threads/{id}/resources/{kind}/disk":             "device",
	"DELETE /api/v1/threads/{id}/review/comments":                   "device",
	"DELETE /api/v1/threads/{id}/review/comments/{cid}":             "device",
	"DELETE /api/v1/threads/{id}/timers/{tid}":                      "device",
	"DELETE /api/v1/uploads/{id}":                                   "device",
	"GET /api/v1/artifacts/{id}":                                    "device",
	"GET /api/v1/auth/audit":                                        "owner",
	"GET /api/v1/auth/confirmations":                                "owner",
	"GET /api/v1/auth/confirmations/{id}":                           "owner",
	"GET /api/v1/auth/devices":                                      "owner",
	"GET /api/v1/automations":                                       "device",
	"GET /api/v1/automations/{id}":                                  "device",
	"GET /api/v1/automations/{id}/runs":                             "device",
	"GET /api/v1/backup":                                            "owner",
	"GET /api/v1/backup/list":                                       "owner",
	"GET /api/v1/blobs/{sha}":                                       "device",
	"GET /api/v1/connections":                                       "device",
	"GET /api/v1/connections/{id}/repos":                            "device",
	"GET /api/v1/export":                                            "owner",
	"GET /api/v1/export/preview":                                    "owner",
	"GET /api/v1/feed":                                              "device",
	"GET /api/v1/health":                                            "public",
	"GET /api/v1/inbox":                                             "device",
	"GET /api/v1/inbox/{id}/diff":                                   "device",
	"GET /api/v1/last_event":                                        "device",
	"GET /api/v1/log":                                               "owner",
	"GET /api/v1/machines":                                          "owner",
	"GET /api/v1/machines/{id}/resources":                           "owner",
	"GET /api/v1/machines/{id}/storage":                             "owner",
	"GET /api/v1/machines/{id}/usage":                               "owner",
	"GET /api/v1/mcp/catalog":                                       "owner",
	"GET /api/v1/mcp/servers":                                       "owner",
	"GET /api/v1/memory-search":                                     "device",
	"GET /api/v1/models":                                            "device",
	"GET /api/v1/models/resolve":                                    "device",
	"GET /api/v1/operator":                                          "owner",
	"GET /api/v1/operator/conversations/{id}/events":                "owner",
	"GET /api/v1/operator/proposals":                                "owner",
	"GET /api/v1/operator/stream":                                   "owner",
	"GET /api/v1/pending-spawns":                                    "device",
	"GET /api/v1/presets":                                           "device",
	"GET /api/v1/projects":                                          "device",
	"GET /api/v1/projects/{id}":                                     "device",
	"GET /api/v1/projects/{id}/artifacts":                           "device",
	"GET /api/v1/projects/{id}/events":                              "device",
	"GET /api/v1/projects/{id}/last_event":                          "device",
	"GET /api/v1/projects/{id}/mcp":                                 "owner",
	"GET /api/v1/projects/{id}/mcp/calls":                           "device",
	"GET /api/v1/projects/{id}/memory":                              "device",
	"GET /api/v1/projects/{id}/memory-search":                       "device",
	"GET /api/v1/projects/{id}/memory-tidy":                         "owner",
	"GET /api/v1/projects/{id}/memory/{path...}":                    "device",
	"GET /api/v1/projects/{id}/pending-spawns":                      "device",
	"GET /api/v1/projects/{id}/work":                                "device",
	"POST /api/v1/projects/{id}/work/seen":                          "device",
	"GET /api/v1/work":                                              "device",
	"GET /api/v1/archived":                                          "device",
	"GET /api/v1/projects/{id}/pulls":                               "owner",
	"GET /api/v1/projects/{id}/pulls/{repo}/{n}/preview":            "owner",
	"GET /api/v1/projects/{id}/pulls/{repo}/{n}/media":              "owner",
	"GET /api/v1/projects/{id}/pulls/{repo}/{n}/diff":               "owner",
	"POST /api/v1/projects/{id}/pulls/{repo}/{n}/comments":          "owner",
	"POST /api/v1/projects/{id}/pulls/{repo}/{n}/merge":             "owner",
	"GET /api/v1/projects/{id}/registry-logins":                     "owner",
	"GET /api/v1/projects/{id}/resources":                           "device",
	"GET /api/v1/projects/{id}/schedules":                           "device",
	"GET /api/v1/projects/{id}/skill-imports/{iid}":                 "device",
	"GET /api/v1/projects/{id}/skill-imports/{iid}/files/{path...}": "device",
	"GET /api/v1/projects/{id}/skills":                              "device",
	"GET /api/v1/projects/{id}/skills/{name}":                       "device",
	"GET /api/v1/projects/{id}/skills/{name}/files/{path...}":       "device",
	"GET /api/v1/projects/{id}/threads":                             "device",
	"GET /api/v1/providers":                                         "device",
	"GET /api/v1/providers/{id}/account":                            "owner",
	"GET /api/v1/providers/{id}/catalog":                            "owner",
	"GET /api/v1/resources":                                         "owner",
	"GET /api/v1/resources/setup":                                   "owner",
	"GET /api/v1/restore":                                           "owner",
	"GET /api/v1/settings/advisor":                                  "device",
	"GET /api/v1/settings/repositories":                             "device",
	"GET /api/v1/settings/resources":                                "owner",
	"GET /api/v1/settings/retention":                                "device",
	"GET /api/v1/settings/uploads":                                  "owner",
	"GET /api/v1/stream":                                            "device",
	"GET /api/v1/threads":                                           "device",
	"GET /api/v1/threads/{id}":                                      "device",
	"GET /api/v1/threads/{id}/changes":                              "device",
	"GET /api/v1/threads/{id}/events":                               "device",
	"GET /api/v1/threads/{id}/mail":                                 "device",
	"GET /api/v1/threads/{id}/mail/{mail_id}":                       "device",
	"GET /api/v1/threads/{id}/resources":                            "device",
	"GET /api/v1/threads/{id}/resources/android/screen":             "device",
	"GET /api/v1/threads/{id}/resources/browser/screen":             "device",
	"GET /api/v1/threads/{id}/review":                               "device",
	"GET /api/v1/threads/{id}/timers":                               "device",
	"GET /api/v1/threads/{id}/usage":                                "device",
	"GET /api/v1/threads/{id}/usage/summary":                        "device",
	"GET /api/v1/uploads/limits":                                    "device",
	"GET /api/v1/uploads/{id}":                                      "device",
	"GET /api/v1/usage":                                             "device",
	"GET /api/v1/usage/report":                                      "device",
	"GET /api/v1/vault":                                             "owner",
	"GET /api/v1/websearch":                                         "owner",
	"GET /api/v1/whoami":                                            "public",
	"GET /connect/github/callback":                                  "public",
	"GET /connect/github/icon":                                      "public",
	"GET /connect/github/installed":                                 "public",
	"GET /connect/github/logo.png":                                  "public",
	"GET /connect/github/start":                                     "public",
	"PATCH /api/v1/auth/devices/{id}":                               "owner",
	"PATCH /api/v1/automations/{id}":                                "owner",
	"PATCH /api/v1/connections/{id}":                                "owner",
	"PATCH /api/v1/feed/{id}":                                       "device",
	"PATCH /api/v1/machines/{id}":                                   "owner",
	"PATCH /api/v1/mcp/servers/{id}":                                "owner+confirm",
	"PATCH /api/v1/models/{id...}":                                  "owner",
	"PATCH /api/v1/projects/{id}":                                   "owner",
	"PATCH /api/v1/providers/{id}":                                  "owner",
	"PATCH /api/v1/threads/{id}":                                    "owner",
	"PATCH /api/v1/threads/{id}/review/comments/{cid}":              "owner",
	"PATCH /api/v1/uploads/{id}":                                    "device",
	"POST /api/v1/artifacts/{id}/answer":                            "device",
	"POST /api/v1/auth/claim":                                       "public",
	"POST /api/v1/auth/confirm":                                     "public",
	"POST /api/v1/auth/confirmations":                               "owner",
	"POST /api/v1/auth/confirmations/{id}/answer":                   "owner",
	"POST /api/v1/auth/devices/{id}/revoke":                         "device",
	"POST /api/v1/auth/enforce":                                     "owner",
	"POST /api/v1/auth/pair":                                        "public",
	"POST /api/v1/auth/pair/code":                                   "owner",
	"POST /api/v1/automations":                                      "owner",
	"POST /api/v1/automations/preview":                              "owner",
	"POST /api/v1/automations/restore":                              "owner",
	"POST /api/v1/automations/{id}/run":                             "owner",
	"POST /api/v1/backup/enable":                                    "owner+confirm",
	"POST /api/v1/backup/forget":                                    "owner+confirm",
	"POST /api/v1/backup/run":                                       "owner",
	"POST /api/v1/backup/test":                                      "owner",
	"POST /api/v1/backup/verify":                                    "owner",
	"POST /api/v1/connections/github":                               "owner+confirm",
	"POST /api/v1/connections/github/token":                         "owner+confirm",
	"POST /api/v1/connections/gitlab":                               "owner+confirm",
	"POST /api/v1/feed/read-all":                                    "device",
	"POST /api/v1/inbox/{id}/answer":                                "device",
	"POST /api/v1/machines":                                         "owner+confirm",
	"POST /api/v1/machines/{id}/resources/setup":                    "owner",
	"POST /api/v1/machines/{id}/resources/stop":                     "owner",
	"POST /api/v1/machines/{id}/rotate":                             "owner",
	"POST /api/v1/machines/{id}/storage/clean":                      "owner",
	"POST /api/v1/mcp/auth/complete":                                "owner",
	"POST /api/v1/mcp/servers":                                      "owner+confirm",
	"POST /api/v1/mcp/servers/{id}/auth":                            "owner",
	"POST /api/v1/mcp/servers/{id}/disconnect":                      "owner",
	"POST /api/v1/mcp/servers/{id}/refresh-tools":                   "owner",
	"POST /api/v1/models/test":                                      "owner",
	"POST /api/v1/openrouter/auth":                                  "owner",
	"POST /api/v1/openrouter/connect":                               "owner+confirm",
	"POST /api/v1/operator/conversations":                           "owner",
	"POST /api/v1/operator/conversations/{id}/messages":             "owner",
	"POST /api/v1/operator/conversations/{id}/attachments":          "owner",
	"POST /api/v1/operator/conversations/{id}/uploads":              "owner",
	"POST /api/v1/operator/conversations/{id}/stop":                 "owner",
	"POST /api/v1/operator/proposals/{id}/answer":                   "owner",
	"POST /api/v1/projects":                                         "owner",
	"POST /api/v1/projects/{id}/archive/delete":                     "owner",
	"POST /api/v1/projects/{id}/artifacts/delete":                   "owner",
	"POST /api/v1/projects/{id}/build":                              "owner",
	"POST /api/v1/projects/{id}/main":                               "device",
	"POST /api/v1/projects/{id}/memory-tidy":                        "owner",
	"POST /api/v1/projects/{id}/memory/revert":                      "owner",
	"POST /api/v1/projects/{id}/resources/stop":                     "device",
	"POST /api/v1/projects/{id}/resources/{kind}/prepare":           "device",
	"POST /api/v1/projects/{id}/repos/{repo}/resync":                "owner",
	"POST /api/v1/projects/{id}/schedules":                          "owner",
	"POST /api/v1/projects/{id}/skill-imports":                      "owner",
	"POST /api/v1/projects/{id}/skill-imports/{iid}/install":        "owner",
	"POST /api/v1/projects/{id}/threads":                            "device",
	"POST /api/v1/providers":                                        "owner+confirm",
	"POST /api/v1/providers/{id}/refresh":                           "owner",
	"POST /api/v1/resources/setup":                                  "owner",
	"POST /api/v1/restore":                                          "owner+confirm",
	"POST /api/v1/restore/list":                                     "owner",
	"POST /api/v1/schedules/{id}/run":                               "owner",
	"POST /api/v1/server/restart":                                   "owner",
	"POST /api/v1/server/update":                                    "owner+confirm",
	"POST /api/v1/threads/{id}/attachments":                         "device",
	"POST /api/v1/threads/{id}/clear":                               "device",
	"POST /api/v1/threads/{id}/compact":                             "device",
	"POST /api/v1/threads/{id}/done":                                "device",
	"POST /api/v1/threads/{id}/end-consult":                         "device",
	"POST /api/v1/threads/{id}/interrupt":                           "device",
	"POST /api/v1/threads/{id}/messages":                            "device",
	"POST /api/v1/threads/{id}/resources/browser/control":           "device",
	"POST /api/v1/threads/{id}/resources/browser/input":             "device",
	"POST /api/v1/threads/{id}/resources/browser/start":             "device",
	"POST /api/v1/threads/{id}/resources/{kind}/stop":               "device",
	"POST /api/v1/threads/{id}/review":                              "device",
	"POST /api/v1/threads/{id}/review/comments":                     "device",
	"POST /api/v1/threads/{id}/review/comments/{cid}/replies":       "device",
	"POST /api/v1/threads/{id}/stop":                                "device",
	"POST /api/v1/threads/{id}/uploads":                             "device",
	"POST /api/v1/uploads/{id}/complete":                            "device",
	"POST /api/v1/vault/export":                                     "owner+confirm",
	"POST /api/v1/vault/export/ack":                                 "owner",
	"POST /api/v1/vault/retired-keys/forget":                        "owner+confirm",
	"POST /api/v1/vault/rotate":                                     "owner+confirm",
	"POST /api/v1/websearch/restart":                                "owner",
	"POST /api/v1/websearch/test":                                   "owner",
	"PUT /api/v1/artifacts/{id}":                                    "owner",
	"PUT /api/v1/backup/destination":                                "owner+confirm",
	"PUT /api/v1/backup/schedule":                                   "owner",
	"PUT /api/v1/machines/{id}/resources/android-limit":             "owner",
	"PUT /api/v1/machines/{id}/resources/browser-limit":             "owner",
	"PUT /api/v1/memory-search":                                     "owner",
	"PUT /api/v1/operator/settings":                                 "owner",
	"PUT /api/v1/projects/{id}/mcp/{server}":                        "owner",
	"PUT /api/v1/projects/{id}/memory-tidy":                         "owner",
	"PUT /api/v1/projects/{id}/memory/{path...}":                    "owner",
	"PUT /api/v1/projects/{id}/registry-logins/{host}":              "owner+confirm",
	"PUT /api/v1/projects/{id}/secrets/{name}":                      "owner+confirm",
	"PUT /api/v1/projects/{id}/skills/{name}":                       "owner",
	"PUT /api/v1/projects/{id}/skills/{name}/files/{path...}":       "owner",
	"PUT /api/v1/providers/{id}/models":                             "owner",
	"PUT /api/v1/schedules/{id}":                                    "owner",
	"PUT /api/v1/server/update/{file}":                              "owner",
	"PUT /api/v1/settings/advisor":                                  "owner",
	"PUT /api/v1/settings/repositories":                             "owner+confirm",
	"PUT /api/v1/settings/resources":                                "owner",
	"PUT /api/v1/settings/retention":                                "owner",
	"PUT /api/v1/settings/uploads":                                  "owner",
	"PUT /api/v1/websearch":                                         "owner",
}
