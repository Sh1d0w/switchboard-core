package api

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// mcpRoutes: connected tools (remote MCP servers). A server is signed in once, and is global
// (on for every project, or only where a project switches it on) or one project's own; each
// project has a policy per tool. No route ever returns a token, a key or a client secret.
//
//	GET    /api/v1/mcp/catalog                      built-in presets
//	GET    /api/v1/mcp/servers                      every server (global and each project's own) with status, tool count, projects using it
//	POST   /api/v1/mcp/servers                      {name, url, preset?, auth, header?, client?, scope?: global|project:<id>, global_on?}
//	PATCH  /api/v1/mcp/servers/{id}                 {global_on?, name?, url?, header?, client?, timeout_s?}
//	DELETE /api/v1/mcp/servers/{id}                 revoke (best effort) and remove
//	POST   /api/v1/mcp/servers/{id}/auth            {callback_url} → {url, state, callback_url, scopes, issuer}
//	DELETE /api/v1/mcp/auth/{state}                 cancel a sign-in
//	POST   /api/v1/mcp/auth/complete                {state, code, iss?, error?} or {state?, redirect}
//	POST   /api/v1/mcp/servers/{id}/disconnect      revoke and drop the sign-in
//	POST   /api/v1/mcp/servers/{id}/refresh-tools   re-list tools → {added, removed, changed}
//	GET    /api/v1/projects/{id}/mcp                the servers it sees (global, its own), whether each is on for it, each tool's policy, context
//	PUT    /api/v1/projects/{id}/mcp/{server}       {enabled?, tools?: {name: allow|ask|off}} (enabled left out: as it is)
//	DELETE /api/v1/projects/{id}/mcp/{server}       forget its choices for a global server (it follows the global switch again)
//	GET    /api/v1/projects/{id}/mcp/calls          the call log (?limit=&before=)
func (a *API) mcpRoutes(h func(pattern string, fn func(w http.ResponseWriter, r *http.Request) error)) {
	h("GET /api/v1/mcp/catalog", func(w http.ResponseWriter, r *http.Request) error {
		writeJSON(w, 200, map[string]any{"presets": core.McpCatalog, "callback_port": core.McpPreferredCallbackPort})
		return nil
	})
	h("GET /api/v1/mcp/servers", func(w http.ResponseWriter, r *http.Request) error {
		xs, err := a.e.McpServers()
		if err != nil {
			return err
		}
		writeJSON(w, 200, xs)
		return nil
	})
	h("POST /api/v1/mcp/servers", func(w http.ResponseWriter, r *http.Request) error {
		var req core.McpServerReq
		if err := decode(r, &req); err != nil {
			return err
		}
		v, err := a.e.AddMcpServer(r.Context(), req)
		if err != nil {
			return err
		}
		writeJSON(w, 201, v)
		return nil
	})
	h("PATCH /api/v1/mcp/servers/{id}", func(w http.ResponseWriter, r *http.Request) error {
		var req core.McpServerPatch
		if err := decode(r, &req); err != nil {
			return err
		}
		v, err := a.e.PatchMcpServer(r.Context(), r.PathValue("id"), req)
		if err != nil {
			return err
		}
		writeJSON(w, 200, v)
		return nil
	})
	h("DELETE /api/v1/mcp/servers/{id}", func(w http.ResponseWriter, r *http.Request) error {
		return ok(w, a.e.DeleteMcpServer(r.Context(), r.PathValue("id")))
	})
	h("POST /api/v1/mcp/servers/{id}/auth", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			CallbackURL string `json:"callback_url"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		st, err := a.e.StartMcpAuth(r.Context(), r.PathValue("id"), req.CallbackURL)
		if err != nil {
			return err
		}
		writeJSON(w, 200, st)
		return nil
	})
	h("DELETE /api/v1/mcp/auth/{state}", func(w http.ResponseWriter, r *http.Request) error {
		a.e.CancelMcpAuth(r.PathValue("state"))
		return ok(w, nil)
	})
	h("POST /api/v1/mcp/auth/complete", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			core.McpAuthReturn
			Iss *string `json:"iss"` // present (even empty) or absent: RFC 9207 tells them apart
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		in := req.McpAuthReturn
		if req.Iss != nil {
			in.Iss, in.HasIss = *req.Iss, true
		}
		if in.State == "" && in.Redirect == "" {
			return errors.New("state and code, or the address the browser ended on, are required")
		}
		srv, err := a.e.CompleteMcpAuth(r.Context(), in)
		if err != nil {
			return err
		}
		v, err := a.e.McpServerView(srv.ID)
		if err != nil {
			return err
		}
		writeJSON(w, 200, v)
		return nil
	})
	h("POST /api/v1/mcp/servers/{id}/disconnect", func(w http.ResponseWriter, r *http.Request) error {
		v, err := a.e.DisconnectMcp(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, v)
		return nil
	})
	h("POST /api/v1/mcp/servers/{id}/refresh-tools", func(w http.ResponseWriter, r *http.Request) error {
		ch, err := a.e.RefreshMcpTools(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, ch)
		return nil
	})
	h("GET /api/v1/projects/{id}/mcp", func(w http.ResponseWriter, r *http.Request) error {
		p, err := a.st.Project(r.PathValue("id"))
		if err != nil {
			return err
		}
		xs, err := a.e.ProjectMcp(p.ID)
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"servers": xs, "network": p.Network, "permission": p.Permission, "context": a.e.McpContext(p)})
		return nil
	})
	h("PUT /api/v1/projects/{id}/mcp/{server}", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Enabled *bool             `json:"enabled"`
			Tools   map[string]string `json:"tools"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		return ok(w, a.e.SetProjectMcpChoice(r.PathValue("id"), r.PathValue("server"), req.Enabled, req.Tools))
	})
	h("DELETE /api/v1/projects/{id}/mcp/{server}", func(w http.ResponseWriter, r *http.Request) error {
		return ok(w, a.e.DetachProjectMcp(r.PathValue("id"), r.PathValue("server")))
	})
	h("GET /api/v1/projects/{id}/mcp/calls", func(w http.ResponseWriter, r *http.Request) error {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
		xs, err := a.e.McpCalls(r.PathValue("id"), limit, before)
		if err != nil {
			return err
		}
		writeJSON(w, 200, xs)
		return nil
	})
}
