// Package api is the client-facing HTTP API: REST for commands and one SSE stream for
// events. There are no accounts or client tokens: the server listens on 127.0.0.1 and is
// reached from other devices through the user's mesh (tailscale serve, or a listener on a
// mesh interface), and everything that reaches it may use it. HostGuard refuses unknown host
// names (DNS rebinding) and guard refuses changes sent by web pages. Pool machines are the
// exception: their /machine/ routes need the machine's token.
package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	logo "github.com/Sh1d0w/switchboard-core/docs/images"
	"github.com/Sh1d0w/switchboard-core/internal/chatdev"
	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

type API struct {
	e    *core.Engine
	st   *store.Store
	base string // e.g. http://127.0.0.1:7777, for browser redirects
	up   *updater
	net  *Network // how it's reached (network.go)
	once sentOnce // messages sent with a client_id (sentonce.go)
}

// New serves the API with today's flags: one base URL. restart, when given, restarts the server
// into what's installed (an update); nil when it can't.
func New(e *core.Engine, base string, restart func()) http.Handler {
	return NewWithNetwork(e, &Network{PublicURLs: []string{base}}, Updates{Restart: restart})
}

// NewWithNetwork serves the API, reached as n says, taking updates as up says.
func NewWithNetwork(e *core.Engine, n *Network, up Updates) http.Handler {
	a := &API{e: e, st: e.Store(), base: n.Primary(), net: n, up: newUpdater(filepath.Join(e.DataDir(), "update"), up)}
	mux := http.NewServeMux()
	h := func(pattern string, fn func(w http.ResponseWriter, r *http.Request) error) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if err := fn(w, r); err != nil {
				code := http.StatusBadRequest
				switch {
				case errors.Is(err, store.ErrNotFound):
					code = http.StatusNotFound
				case errors.Is(err, store.ErrConflict):
					code = http.StatusConflict
				}
				writeJSON(w, code, map[string]string{"error": err.Error()})
			}
		})
	}
	h("GET /api/v1/whoami", func(w http.ResponseWriter, r *http.Request) error {
		out := a.up.info() // the server's version, and whether it can update itself
		out["url"] = a.base
		out["network"] = a.net.Summary() // read-only: it changes only from the server's shell
		writeJSON(w, 200, out)
		return nil
	})
	a.updateRoutes(h)
	a.webSearchRoutes(h)
	a.backupRoutes(h)
	a.feedRoutes(h)
	h("GET /api/v1/health", func(w http.ResponseWriter, r *http.Request) error {
		writeJSON(w, 200, map[string]any{"ok": true, "mode": "local", "version": core.Build, "api": core.APIVersion, "api_min": core.APIMin, "time": time.Now().UTC()})
		return nil
	})
	// providers & models
	h("GET /api/v1/providers", a.listProviders)
	h("POST /api/v1/providers", a.createProvider)
	h("DELETE /api/v1/providers/{id}", func(w http.ResponseWriter, r *http.Request) error {
		return ok(w, a.st.DeleteProvider(r.PathValue("id")))
	})
	h("POST /api/v1/providers/{id}/refresh", func(w http.ResponseWriter, r *http.Request) error {
		ms, err := a.e.RefreshModels(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, ms)
		return nil
	})
	// A provider's new name, service tier (OpenRouter) or key (a pasted replacement): any of
	// them, all checked before any is applied.
	h("PATCH /api/v1/providers/{id}", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			APIKey      *string `json:"api_key"`
			Name        *string `json:"name"`
			ServiceTier *string `json:"service_tier"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		if req.APIKey == nil && req.Name == nil && req.ServiceTier == nil {
			return fmt.Errorf("nothing to change: send name, service_tier or api_key")
		}
		p, err := a.st.Provider(r.PathValue("id"))
		if err != nil {
			return err
		}
		key := ""
		if req.APIKey != nil {
			if key = strings.TrimSpace(*req.APIKey); key == "" {
				return fmt.Errorf("an API key is required")
			}
		}
		var name string
		if req.Name != nil {
			if name, err = core.ProviderName(*req.Name); err != nil {
				return err
			}
		}
		if req.ServiceTier != nil {
			if err := core.CheckServiceTier(p, *req.ServiceTier); err != nil {
				return err
			}
		}
		if key != "" {
			if err := core.CheckProviderKey(r.Context(), p, key); err != nil {
				return err
			}
		}
		if req.Name != nil && name != p.Name {
			if err := a.st.RenameProvider(p.ID, name); err != nil {
				return err
			}
		}
		if req.ServiceTier != nil {
			if err := a.st.SetProviderTier(p.ID, *req.ServiceTier); err != nil {
				return err
			}
		}
		if key != "" {
			if err := a.st.SetProviderKey(p.ID, key); err != nil {
				return err
			}
		}
		if p, err = a.st.Provider(p.ID); err != nil {
			return err
		}
		a.e.Emit("", "", "provider", p, true) // (every app's model lists and mentions show the name)
		var models []store.Model
		if key != "" {
			models, _ = a.e.RefreshModels(r.Context(), p.ID)
		} else {
			models = a.e.ProviderModels(p.ID)
		}
		writeJSON(w, 200, map[string]any{"provider": p, "models": nonNil(models)})
		return nil
	})
	// A curated provider's whole catalog (OpenRouter), and which of it the user enabled.
	h("GET /api/v1/providers/{id}/catalog", func(w http.ResponseWriter, r *http.Request) error {
		cat, err := a.e.Catalog(r.Context(), r.PathValue("id"), r.URL.Query().Get("fresh") == "1")
		if err != nil {
			return err
		}
		writeJSON(w, 200, cat)
		return nil
	})
	h("PUT /api/v1/providers/{id}/models", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Enabled []string `json:"enabled"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		ms, err := a.e.SetEnabledModels(r.Context(), r.PathValue("id"), req.Enabled)
		if err != nil {
			return err
		}
		writeJSON(w, 200, nonNil(ms))
		return nil
	})
	h("GET /api/v1/providers/{id}/account", func(w http.ResponseWriter, r *http.Request) error {
		acc, err := a.e.OpenRouterAccount(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, acc)
		return nil
	})
	// Connecting an OpenRouter account: the app listens on a loopback port of its own and
	// asks for the sign-in page (the PKCE verifier stays here); the browser brings the
	// code back to the app, which hands it over with the state to finish.
	h("POST /api/v1/openrouter/auth", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			CallbackURL string `json:"callback_url"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		u, nonce, callback, err := a.e.StartOpenRouterAuth(req.CallbackURL)
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]string{"url": u, "state": nonce, "callback_url": callback})
		return nil
	})
	h("DELETE /api/v1/openrouter/auth/{state}", func(w http.ResponseWriter, r *http.Request) error {
		a.e.CancelOpenRouterAuth(r.PathValue("state"))
		return ok(w, nil)
	})
	h("POST /api/v1/openrouter/connect", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			State      string `json:"state"`
			Code       string `json:"code"`
			ProviderID string `json:"provider_id"` // reconnecting: replace this provider's key
			Name       string `json:"name"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		p, err := a.e.CompleteOpenRouterAuth(r.Context(), req.State, req.Code, req.ProviderID, req.Name)
		if err != nil {
			return err
		}
		models, err := a.e.RefreshModels(r.Context(), p.ID)
		resp := map[string]any{"provider": p, "models": nonNil(models)}
		if err != nil {
			resp["warning"] = "connected, but could not list models: " + err.Error()
		}
		writeJSON(w, 201, resp)
		return nil
	})
	// What a model name ("opus 5.5") resolves to, by the rules spawn_agent uses.
	h("GET /api/v1/models/resolve", func(w http.ResponseWriter, r *http.Request) error {
		m, err := a.e.ResolveModel(r.URL.Query().Get("q"), r.URL.Query().Get("prefer"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, m)
		return nil
	})
	h("GET /api/v1/models", func(w http.ResponseWriter, r *http.Request) error {
		ms, err := a.e.Models()
		if err != nil {
			return err
		}
		writeJSON(w, 200, nonNil(ms))
		return nil
	})
	// The user's prices for a model (USD per million tokens), for the usage report.
	h("PATCH /api/v1/models/{id...}", func(w http.ResponseWriter, r *http.Request) error {
		// Prices (USD per million tokens) and/or the context size, whichever are sent.
		var req struct {
			PriceIn     *float64 `json:"price_in"`
			PriceOut    *float64 `json:"price_out"`
			PriceCached *float64 `json:"price_cached"`
			Context     *int     `json:"context"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		m, err := a.st.Model(r.PathValue("id"))
		if err != nil {
			return err
		}
		// everything is checked before anything is saved
		price := func(v *float64, cur float64) (float64, error) {
			if v == nil {
				return cur, nil
			}
			if *v < 0 || *v > 10000 {
				return 0, fmt.Errorf("prices are USD per million tokens, from 0 to 10000")
			}
			return *v, nil
		}
		in, err1 := price(req.PriceIn, m.Caps.PriceIn)
		out, err2 := price(req.PriceOut, m.Caps.PriceOut)
		cached, err3 := price(req.PriceCached, m.Caps.PriceCached)
		if err := errors.Join(err1, err2, err3); err != nil {
			return err
		}
		if req.Context != nil && *req.Context != 0 && (*req.Context < 4096 || *req.Context > 10_000_000) {
			return fmt.Errorf("a context size is between 4096 and 10,000,000 tokens (0 uses what the endpoint reports)")
		}
		if req.PriceIn != nil || req.PriceOut != nil || req.PriceCached != nil {
			if err := a.st.SetModelPrices(m.ID, in, out, cached); err != nil {
				return err
			}
		}
		if req.Context != nil && *req.Context != m.Caps.ContextUser {
			if err := a.st.SetModelContext(m.ID, *req.Context); err != nil {
				return err
			}
			// running chats on this provider get the new size (their config lists all its models)
			a.e.ReloadAgents(func(t *store.Thread) bool { return strings.HasPrefix(t.ModelID, m.ProviderID+"/") })
		}
		return ok(w, nil)
	})
	h("POST /api/v1/models/test", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			ID string `json:"id"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		m, err := a.e.TestModel(r.Context(), req.ID)
		if err != nil {
			return err
		}
		writeJSON(w, 200, m)
		return nil
	})
	// projects
	h("GET /api/v1/projects", func(w http.ResponseWriter, r *http.Request) error {
		ps, err := a.st.Projects()
		if err != nil {
			return err
		}
		writeJSON(w, 200, nonNil(ps))
		return nil
	})
	h("POST /api/v1/projects", a.createProject)
	h("GET /api/v1/projects/{id}", a.getProject)
	// a chat's model requests one by one (input, cached, output…), oldest first: what each
	// request cost, and whether the prompt cache held (?limit=, default 500, at most 5000)
	h("GET /api/v1/threads/{id}/usage", func(w http.ResponseWriter, r *http.Request) error {
		if _, err := a.st.Thread(r.PathValue("id")); err != nil {
			return err
		}
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit <= 0 {
			limit = 500
		}
		rows, err := a.st.ThreadUsage(r.PathValue("id"), min(limit, 5000))
		if err != nil {
			return err
		}
		writeJSON(w, 200, rows)
		return nil
	})
	// the pull and merge requests its helpers opened, newest first: the open ones and the latest
	// closed or merged (core/pulls.go); ?chat= for every one of a chat's
	h("GET /api/v1/projects/{id}/pulls", func(w http.ResponseWriter, r *http.Request) error {
		if _, err := a.st.Project(r.PathValue("id")); err != nil {
			return err
		}
		var prs []store.PullRequest
		var err error
		if r.URL.Query().Get("refresh") == "1" && r.URL.Query().Get("chat") == "" {
			prs, err = a.e.RefreshPulls(r.Context(), r.PathValue("id"))
		} else {
			prs, err = a.e.PullRequests(r.PathValue("id"), r.URL.Query().Get("chat"))
		}
		if err != nil {
			return err
		}
		writeJSON(w, 200, prs)
		return nil
	})
	h("PATCH /api/v1/projects/{id}", a.patchProject)
	// deleting removes everything the project or chat made, everywhere (cleanup.go)
	// (in the background: stopping containers and removing files can take a while; the apps
	// hear of it through project_deleted / thread_deleted)
	h("DELETE /api/v1/projects/{id}", func(w http.ResponseWriter, r *http.Request) error {
		if _, err := a.st.Project(r.PathValue("id")); err != nil {
			return err
		}
		go a.e.DeleteProjectLogged(r.PathValue("id"))
		return ok(w, nil)
	})
	h("DELETE /api/v1/threads/{id}", func(w http.ResponseWriter, r *http.Request) error {
		t, err := a.st.Thread(r.PathValue("id"))
		if err != nil {
			return err
		}
		if t.Kind == "orchestrator" && t.ParentID == "" { // (it goes with its project)
			return core.ErrDeleteMain
		}
		go a.e.DeleteChatLogged(r.PathValue("id"))
		return ok(w, nil)
	})
	// the project's image built ahead of its chats, on one machine (core/workerbuilds.go);
	// force (Rebuild): built anew everywhere
	h("POST /api/v1/projects/{id}/build", func(w http.ResponseWriter, r *http.Request) error {
		id := r.PathValue("id")
		if _, err := a.st.Project(id); err != nil {
			return err
		}
		force := r.URL.Query().Get("force") == "1"
		if force {
			if err := a.e.Rebuild(id); err != nil {
				return err
			}
		} else if a.e.ImageUpToDate(id) {
			writeJSON(w, 200, map[string]string{"status": "ready"})
			return nil
		}
		if a.e.BuildProjectImage(id, "") == "none" { // no machine online to build it
			writeJSON(w, 202, map[string]string{"status": "none", "reason": "no_machine"})
			return nil
		}
		writeJSON(w, 202, map[string]string{"status": "building"})
		return nil
	})
	h("PUT /api/v1/projects/{id}/secrets/{name}", a.putSecret)
	// the project's package caches (Go, npm, pip, uv, Composer, Bundler) on this server,
	// emptied: its chats download again (core/caches.go)
	h("DELETE /api/v1/projects/{id}/cache", func(w http.ResponseWriter, r *http.Request) error {
		return ok(w, a.e.ClearProjectCache(r.PathValue("id")))
	})
	// the project's registry logins (the image cache's, core/registrylogins.go): host and
	// username, never the password
	h("GET /api/v1/projects/{id}/registry-logins", func(w http.ResponseWriter, r *http.Request) error {
		if _, err := a.st.Project(r.PathValue("id")); err != nil {
			return err
		}
		writeJSON(w, 200, a.e.RegistryLogins(r.PathValue("id")))
		return nil
	})
	h("PUT /api/v1/projects/{id}/registry-logins/{host}", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		host, err := a.e.SetRegistryLogin(r.PathValue("id"), r.PathValue("host"), req.Username, req.Password)
		if err != nil {
			return err
		}
		writeJSON(w, 200, store.RegistryLogin{Host: host, Username: strings.TrimSpace(req.Username)}) // (as kept)
		return nil
	})
	h("DELETE /api/v1/projects/{id}/registry-logins/{host}", func(w http.ResponseWriter, r *http.Request) error {
		return ok(w, a.e.RemoveRegistryLogin(r.PathValue("id"), r.PathValue("host")))
	})
	h("DELETE /api/v1/projects/{id}/secrets/{name}", func(w http.ResponseWriter, r *http.Request) error {
		if strings.HasPrefix(r.PathValue("name"), store.RegistryLoginPrefix) {
			return fmt.Errorf("that's a registry login: remove it with DELETE /api/v1/projects/{id}/registry-logins/{host}")
		}
		defer a.e.InvalidateSecrets(r.PathValue("id"))
		before := a.e.ImageKey(r.PathValue("id"))
		if err := a.st.DeleteSecret(r.PathValue("id"), r.PathValue("name")); err != nil {
			return err
		}
		a.e.ImageInputsChanged(r.PathValue("id"), before) // (a build secret: the image is built again)
		return ok(w, nil)
	})
	h("GET /api/v1/projects/{id}/threads", func(w http.ResponseWriter, r *http.Request) error {
		ts, err := a.st.Threads(r.PathValue("id"))
		if err != nil {
			return err
		}
		pending, err := a.st.PendingMailCounts() // (one read of the open mail's index, not one per chat)
		if err != nil {
			return err
		}
		for i := range ts {
			ts[i].Pending = pending[ts[i].ID]
			ts[i].ModelWait = a.e.ModelWaitOf(ts[i].ID)
			ts[i].Resources = a.e.ResourceSummary(ts[i].ID)
		}
		writeJSON(w, 200, nonNil(ts))
		return nil
	})
	h("POST /api/v1/projects/{id}/threads", a.createThread)
	// spawns the coordinator asked for and the agent limit refused, still pending (core/state.go),
	// oldest first: the coordinator starts or drops them, and the user may drop one from an app
	// (open like other deletes: access-decisions.md)
	h("GET /api/v1/pending-spawns", func(w http.ResponseWriter, r *http.Request) error {
		ps, err := a.st.AllPendingSpawns()
		if err != nil {
			return err
		}
		writeJSON(w, 200, ps)
		return nil
	})
	h("DELETE /api/v1/pending-spawns/{id}", func(w http.ResponseWriter, r *http.Request) error {
		return ok(w, a.e.DropPendingSpawn(r.PathValue("id"), r.URL.Query().Get("reason")))
	})
	h("GET /api/v1/projects/{id}/pending-spawns", func(w http.ResponseWriter, r *http.Request) error {
		if _, err := a.st.Project(r.PathValue("id")); err != nil {
			return err
		}
		ps, err := a.st.ProjectPendingSpawns(r.PathValue("id"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, ps)
		return nil
	})
	h("GET /api/v1/projects/{id}/memory", func(w http.ResponseWriter, r *http.Request) error {
		if _, err := a.st.Project(r.PathValue("id")); err != nil {
			return err
		}
		files, err := a.e.MemoryList(r.PathValue("id"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, nonNil(files))
		return nil
	})
	h("GET /api/v1/projects/{id}/memory/{path...}", func(w http.ResponseWriter, r *http.Request) error {
		if _, err := a.st.Project(r.PathValue("id")); err != nil {
			return err
		}
		c, err := a.e.MemoryRead(r.PathValue("id"), r.PathValue("path"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]string{"path": r.PathValue("path"), "content": c})
		return nil
	})
	h("PUT /api/v1/projects/{id}/memory/{path...}", func(w http.ResponseWriter, r *http.Request) error {
		if _, err := a.st.Project(r.PathValue("id")); err != nil {
			return err
		}
		var req struct {
			Content string `json:"content"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		return ok(w, a.e.MemoryWrite(r.PathValue("id"), "", r.PathValue("path"), req.Content, "edited by user"))
	})
	h("GET /api/v1/projects/{id}/memory-search", func(w http.ResponseWriter, r *http.Request) error {
		if _, err := a.st.Project(r.PathValue("id")); err != nil {
			return err
		}
		hits, err := a.e.MemorySearch(r.Context(), r.PathValue("id"), r.URL.Query().Get("q"), 20)
		if err != nil {
			return err
		}
		writeJSON(w, 200, hits)
		return nil
	})
	// how memory is searched: keyword (always) plus an optional embedding model
	h("GET /api/v1/memory-search", func(w http.ResponseWriter, r *http.Request) error {
		st, err := a.e.MemorySearchStatus()
		if err != nil {
			return err
		}
		writeJSON(w, 200, st)
		return nil
	})
	h("PUT /api/v1/memory-search", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			EmbeddingModel string `json:"embedding_model"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		return ok(w, a.e.SetEmbeddingModel(r.Context(), req.EmbeddingModel))
	})
	h("DELETE /api/v1/projects/{id}/memory/{path...}", func(w http.ResponseWriter, r *http.Request) error {
		if _, err := a.st.Project(r.PathValue("id")); err != nil {
			return err
		}
		return ok(w, a.e.MemoryDelete(r.PathValue("id"), r.PathValue("path")))
	})
	a.memoryTidyRoutes(h) // memtidy.go
	a.automationRoutes(h) // (and the schedules routes from before, as aliases)
	a.artifactRoutes(h)   // list, search and delete
	a.uploadRoutes(h)     // large files, in chunks (uploads.go)
	a.reviewRoutes(h)     // code review comments on a chat's diff
	a.exportRoutes(h)     // chats as JSON Lines (export.go)
	// All chats of all projects (the sidebar), with their undelivered-message counts.
	h("GET /api/v1/threads", func(w http.ResponseWriter, r *http.Request) error {
		ts, err := a.st.Threads("")
		if err != nil {
			return err
		}
		pending, err := a.st.PendingMailCounts()
		if err != nil {
			return err
		}
		queued, err := a.st.QueuedEvents("")
		if err != nil {
			return err
		}
		for i := range ts {
			ts[i].Pending, ts[i].Queued = pending[ts[i].ID], queued[ts[i].ID]
			ts[i].ModelWait = a.e.ModelWaitOf(ts[i].ID)
			ts[i].Resources = a.e.ResourceSummary(ts[i].ID)
		}
		writeJSON(w, 200, nonNil(ts))
		return nil
	})
	h("GET /api/v1/usage", func(w http.ResponseWriter, r *http.Request) error {
		days, _ := strconv.Atoi(r.URL.Query().Get("days"))
		if days <= 0 || days > 366 {
			days = 30
		}
		u, err := a.e.Usage(days)
		if err != nil {
			return err
		}
		writeJSON(w, 200, u)
		return nil
	})
	h("GET /api/v1/last_event", func(w http.ResponseWriter, r *http.Request) error {
		id, err := a.st.LastEventID("")
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]int64{"id": id})
		return nil
	})
	h("GET /api/v1/projects/{id}/last_event", func(w http.ResponseWriter, r *http.Request) error {
		id, err := a.st.LastEventID(r.PathValue("id"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]int64{"id": id})
		return nil
	})
	h("GET /api/v1/projects/{id}/events", func(w http.ResponseWriter, r *http.Request) error {
		since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
		evs, err := a.st.Events(r.PathValue("id"), "", since, 5000)
		if err != nil {
			return err
		}
		writeJSON(w, 200, nonNil(evs))
		return nil
	})
	// threads
	h("GET /api/v1/threads/{id}/changes", func(w http.ResponseWriter, r *http.Request) error {
		c, err := a.e.Changes(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, c)
		return nil
	})
	h("GET /api/v1/threads/{id}", func(w http.ResponseWriter, r *http.Request) error {
		t, err := a.st.Thread(r.PathValue("id"))
		if err != nil {
			return err
		}
		todos, _ := a.st.Todos(t.ID)
		if q, err := a.st.QueuedEvents(t.ID); err == nil { // (the bubbles still "Queued")
			t.Queued = q[t.ID]
		}
		if n, err := a.st.PendingMail(t.ID); err == nil {
			t.Pending = n
		}
		t.ModelWait = a.e.ModelWaitOf(t.ID)
		t.Resources = a.e.ResourceSummary(t.ID)
		resp := map[string]any{"thread": t, "todos": todos}
		if c := a.e.RunningCommandOf(t.ID); c != nil { // the shell command its agent runs (runcmd.go)
			resp["command"] = c
		}
		if s, ok := a.e.Stats(t.ID); ok {
			resp["stats"] = s
		}
		if pl := a.e.Placement(t.ID); pl != nil { // why it runs where it does
			resp["placement"] = pl
		}
		if sp := a.e.StartPhaseOf(t.ID); sp != nil { // where its start is (startphase.go)
			resp["start"] = sp
		}
		writeJSON(w, 200, resp)
		return nil
	})
	h("PATCH /api/v1/threads/{id}", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			ModelID  *string `json:"model_id"`
			Title    *string `json:"title"`
			Archived *bool   `json:"archived"`
			Effort   *string `json:"effort"` // a level the chat's (new) model takes; "" clears
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		id := r.PathValue("id")
		if req.Effort != nil { // checked against the model it will have, before anything changes
			model := ""
			if req.ModelID != nil {
				model = *req.ModelID
			} else if t, err := a.st.Thread(id); err == nil {
				model = t.ModelID
			} else {
				return err
			}
			if err := a.e.CheckEffort(model, *req.Effort); err != nil {
				return err
			}
		}
		if req.Title != nil {
			if err := a.st.SetThreadField(id, "title", strings.TrimSpace(*req.Title)); err != nil {
				return err
			}
			if t, err := a.st.Thread(id); err == nil { // (every app shows the new title, not only the one that renamed it)
				a.e.Emit(t.ProjectID, t.ID, "thread", t, false)
			}
		}
		if req.ModelID != nil {
			if err := a.e.SetModel(id, *req.ModelID); err != nil {
				return err
			}
		}
		if req.Effort != nil {
			if err := a.e.SetEffort(id, *req.Effort); err != nil {
				return err
			}
		}
		if req.Archived != nil {
			if err := a.e.UserSetArchived(id, *req.Archived); err != nil {
				return err
			}
		}
		t, err := a.st.Thread(id)
		if err != nil {
			return err
		}
		writeJSON(w, 200, t)
		return nil
	})
	// ?since=N: the events after N, oldest first, at most 5000 a page. ?last=N: the newest N
	// instead (with &before=ID, the newest N before that id), still oldest first: the apps
	// open a chat at its end and read further back as it's scrolled up.
	h("GET /api/v1/threads/{id}/events", func(w http.ResponseWriter, r *http.Request) error {
		q := r.URL.Query()
		eq := store.EventsQuery{Lean: q.Get("lean") == "1"}
		if last, _ := strconv.Atoi(q.Get("last")); last > 0 {
			eq.Last = last
			eq.Before, _ = strconv.ParseInt(q.Get("before"), 10, 64)
		} else {
			eq.Since, _ = strconv.ParseInt(q.Get("since"), 10, 64)
		}
		return writeEvents(w, func(page func([]store.Event) error) error {
			return a.st.ThreadEvents(r.PathValue("id"), eq, page)
		})
	})
	h("POST /api/v1/threads/{id}/messages", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Text        string             `json:"text"`
			Grant       store.Grant        `json:"grant"`
			Attachments []store.Attachment `json:"attachments"` // sha and name; the rest is the server's
			Mentions    []core.Mention     `json:"mentions"`    // models picked with @ (mentions.go)
			// Now: Send now (Ctrl+Enter while the agent works): its current step is stopped and
			// this message starts its next turn at once (core/interrupt.go)
			Now bool `json:"now"`
			// Defer: with now, a shell command the agent runs ends first (runcmd.go)
			Defer bool `json:"defer"`
			// ClientID: the client's own id for this message (up to 64 characters): the same
			// one sent again with the same text within 10 minutes isn't posted again, and
			// answers {"ok":true,"duplicate":true}; with another text it's 409 (sentonce.go)
			ClientID string `json:"client_id"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		if len(req.ClientID) > clientIDMax {
			writeJSON(w, 400, map[string]string{"error": fmt.Sprintf("client_id is over %d characters", clientIDMax)})
			return nil
		}
		post := func() error {
			return a.e.PostUserMessageWith(r.PathValue("id"), req.Text, req.Grant, req.Attachments, req.Mentions)
		}
		if req.ClientID != "" {
			dup, err := a.once.do(r.Context(), r.PathValue("id"), req.ClientID, req.Text, post)
			if errors.Is(err, errClientIDReused) {
				writeJSON(w, 409, map[string]string{"error": err.Error()})
				return nil
			}
			if err != nil {
				return err
			}
			if dup {
				writeJSON(w, 200, map[string]bool{"ok": true, "duplicate": true})
				return nil
			}
		} else if err := post(); err != nil {
			return err
		}
		if !req.Now {
			return ok(w, nil)
		}
		_, err := a.e.SendNow(r.PathValue("id"), req.Defer)
		return ok(w, err)
	})
	// Send now for the messages already queued: the chat's current step is stopped and they
	// start its next turn at once. {"interrupted": false}: it wasn't working, or the agent
	// took them meanwhile. With {"defer": true} (the apps that know it), while its agent runs a
	// shell command, they wait for the command instead ({"deferred": true, "command": …}: they go
	// to the agent as soon as it ends; runcmd.go).
	h("POST /api/v1/threads/{id}/interrupt", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Defer bool `json:"defer"`
		}
		if r.ContentLength != 0 {
			if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil && err != io.EOF {
				writeJSON(w, 400, map[string]string{"error": "bad request"})
				return nil
			}
		}
		res, err := a.e.SendNow(r.PathValue("id"), req.Defer)
		if err != nil {
			return err
		}
		writeJSON(w, 200, res)
		return nil
	})
	// A file removed from the message being written: gone from the server at once.
	h("DELETE /api/v1/threads/{id}/attachments/{sha}", func(w http.ResponseWriter, r *http.Request) error {
		return ok(w, a.e.DropAttachment(r.PathValue("id"), r.PathValue("sha")))
	})
	// A file to send with a message: the raw bytes, ?name= the file's name. The answer is
	// the ref to send ({sha, name, mime, size}); the type is sniffed from the bytes.
	h("POST /api/v1/threads/{id}/attachments", func(w http.ResponseWriter, r *http.Request) error {
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, core.MaxAttachmentSize))
		if tooBig := (*http.MaxBytesError)(nil); errors.As(err, &tooBig) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": fmt.Sprintf("file too large (max %d MB)", core.MaxAttachmentSize>>20)})
			return nil
		} else if err != nil {
			return err
		}
		att, err := a.e.UploadAttachment(r.PathValue("id"), r.URL.Query().Get("name"), data)
		if err != nil {
			return err
		}
		writeJSON(w, 201, att)
		return nil
	})
	h("POST /api/v1/threads/{id}/stop", func(w http.ResponseWriter, r *http.Request) error {
		return ok(w, a.e.UserStop(r.PathValue("id"), r.URL.Query().Get("tree") == "1"))
	})
	// End a consult agent (core/consult.go): its runner and everything of it is freed, its chat
	// stays as a read-only archive, and the chat that asked it hears of it with what it changed.
	h("POST /api/v1/threads/{id}/end-consult", func(w http.ResponseWriter, r *http.Request) error {
		return ok(w, a.e.EndConsult(r.PathValue("id")))
	})
	// A chat's timers (its agent set them to be woken later: core/timers.go), the next due
	// first; the user can cancel one (the agent hears of it with its next turn).
	h("GET /api/v1/threads/{id}/timers", func(w http.ResponseWriter, r *http.Request) error {
		if _, err := a.e.Store().Thread(r.PathValue("id")); err != nil {
			return err
		}
		tms, err := a.e.Timers(r.PathValue("id"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, tms)
		return nil
	})
	h("DELETE /api/v1/threads/{id}/timers/{tid}", func(w http.ResponseWriter, r *http.Request) error {
		return ok(w, a.e.CancelTimer(r.PathValue("id"), r.PathValue("tid")))
	})
	// The composer's /compact and /clear: summarise the chat's context now, or start its
	// agent's next turn from a fresh session (the transcript stays). 202: under way, or
	// after_turn when the chat is at work (it happens when the turn ends). 409: nothing to
	// compact. The chat shows context_compacted / context_cleared when it's done.
	h("POST /api/v1/threads/{id}/compact", func(w http.ResponseWriter, r *http.Request) error {
		res, err := a.e.CompactContext(r.PathValue("id"))
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusAccepted, res)
		return nil
	})
	h("POST /api/v1/threads/{id}/clear", func(w http.ResponseWriter, r *http.Request) error {
		res, err := a.e.ClearContext(r.PathValue("id"))
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusAccepted, res)
		return nil
	})
	// Done: archive the chat and its helpers and free their disk. 409 when it can't be done
	// now (a helper still working, unsaved work: listed in "uncommitted"); ?discard=1 frees
	// workspaces with unsaved work anyway.
	// Delete archived chats (with their helpers): the ones given, or all archived more than
	// older_than_days ago (0: all). It answers what goes and what stays (and why) at once;
	// the deleting itself runs on, and the apps hear thread_deleted.
	h("POST /api/v1/projects/{id}/archive/delete", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			IDs       []string `json:"ids"`
			OlderThan *int     `json:"older_than_days"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		if len(req.IDs) == 0 && (req.OlderThan == nil || *req.OlderThan < 0) {
			return fmt.Errorf("give ids, or older_than_days")
		}
		if req.OlderThan != nil && *req.OlderThan > 36500 {
			return fmt.Errorf("older_than_days: at most 36500")
		}
		older := 0
		if req.OlderThan != nil {
			older = *req.OlderThan
		}
		plan, err := a.e.PlanArchiveDelete(r.PathValue("id"), req.IDs, time.Duration(older)*24*time.Hour)
		if err != nil {
			return err
		}
		go a.e.DeleteArchived(plan)
		writeJSON(w, 200, plan)
		return nil
	})
	// Archived chats are deleted on their own this many days after they were archived or
	// last active (0: never).
	// The server's default advisor model ("" for none); a project can choose another or none.
	h("GET /api/v1/settings/advisor", func(w http.ResponseWriter, r *http.Request) error {
		writeJSON(w, 200, map[string]string{"model": a.e.AdvisorModel()})
		return nil
	})
	h("PUT /api/v1/settings/advisor", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Model string `json:"model"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		before := a.e.AdvisorModel()
		if err := a.e.SetAdvisorModel(strings.TrimSpace(req.Model)); err != nil {
			return err
		}
		if a.e.AdvisorModel() != before { // chats of projects on the server's default learn of it
			a.e.ReloadAgents(func(t *store.Thread) bool {
				p, err := a.st.Project(t.ProjectID)
				return err == nil && p.Advisor == ""
			})
		}
		a.e.Emit("", "", "advisor", map[string]string{"model": a.e.AdvisorModel()}, true) // (every app's settings follow)
		writeJSON(w, 200, map[string]string{"model": a.e.AdvisorModel()})
		return nil
	})
	h("GET /api/v1/settings/retention", func(w http.ResponseWriter, r *http.Request) error {
		writeJSON(w, 200, map[string]int{"days": a.e.RetentionDays()})
		return nil
	})
	// The repository policy: where local repositories may live, and the user's own git
	// servers (core/repopolicy.go). PUT replaces the lists it's given (a list left out stays)
	// and answers both as saved.
	h("GET /api/v1/settings/repositories", func(w http.ResponseWriter, r *http.Request) error {
		writeJSON(w, 200, a.e.RepoPolicy())
		return nil
	})
	h("PUT /api/v1/settings/repositories", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			LocalFolders *[]string `json:"local_folders"`
			PrivateHosts *[]string `json:"private_hosts"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		pol := a.e.RepoPolicy()
		if req.LocalFolders != nil {
			pol.LocalFolders = *req.LocalFolders
		}
		if req.PrivateHosts != nil {
			pol.PrivateHosts = *req.PrivateHosts
		}
		saved, err := a.e.SetRepoPolicy(pol)
		if err != nil {
			return err
		}
		writeJSON(w, 200, saved)
		return nil
	})
	h("PUT /api/v1/settings/retention", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Days int `json:"days"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		return ok(w, a.e.SetRetentionDays(req.Days))
	})
	h("POST /api/v1/threads/{id}/done", func(w http.ResponseWriter, r *http.Request) error {
		res, err := a.e.UserMarkDone(r.Context(), r.PathValue("id"), r.URL.Query().Get("discard") == "1")
		var refusal *core.DoneRefusal
		if errors.As(err, &refusal) {
			writeJSON(w, http.StatusConflict, refusal)
			return nil
		}
		if err != nil {
			return err
		}
		writeJSON(w, 200, res)
		return nil
	})
	// artifacts
	h("GET /api/v1/artifacts/{id}", func(w http.ResponseWriter, r *http.Request) error {
		v, _ := strconv.Atoi(r.URL.Query().Get("version"))
		ar, err := a.st.Artifact(r.PathValue("id"), v)
		if err != nil {
			return err
		}
		writeArtifact(w, ar)
		return nil
	})
	h("PUT /api/v1/artifacts/{id}", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Content     string `json:"content"`
			BaseVersion int    `json:"base_version"`
			Title       string `json:"title"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		content, canvas, refused := req.Content, 0, ""
		if cur, err := a.st.Artifact(r.PathValue("id"), 0); err == nil && cur.Kind == "html" {
			// a canvas the user edited is built again by the server (core.UserCanvasPage); one
			// the check refuses is saved as a plain page, and the answer says why
			// (one sent back with its definitions' marks broken isn't saved at all: 400)
			var err error
			if content, canvas, refused, err = core.UserCanvasPage(req.Content, cur.Content); err != nil {
				return err
			}
		}
		ar, err := a.st.UpdateArtifactPage(r.PathValue("id"), req.BaseVersion, content, "user", req.Title, canvas)
		if err != nil {
			return err
		}
		a.e.Emit(ar.ProjectID, ar.ThreadID, "artifact", map[string]any{"id": ar.ID, "title": ar.Title, "kind": ar.Kind, "version": ar.Version, "action": "updated", "by": "user"}, false)
		if refused != "" {
			writeJSON(w, 200, struct {
				*store.Artifact
				CanvasRefused string `json:"canvas_refused"`
			}{ar, refused})
			return nil
		}
		writeArtifact(w, ar) // (with its page: the apps show the saved plan as the page again)
		return nil
	})
	// inbox
	h("GET /api/v1/inbox", func(w http.ResponseWriter, r *http.Request) error {
		items, err := a.st.Inbox(r.URL.Query().Get("all") != "1")
		if err != nil {
			return err
		}
		writeJSON(w, 200, nonNil(items))
		return nil
	})
	// a push or PR approval's staged commit, as approving publishes it (read on the host)
	h("GET /api/v1/inbox/{id}/diff", func(w http.ResponseWriter, r *http.Request) error {
		d, err := a.e.ApprovalDiff(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, d)
		return nil
	})
	h("POST /api/v1/inbox/{id}/answer", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Text   string `json:"text"`
			Always bool   `json:"always"` // a connected tool's call: approve and always allow that tool
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		return ok(w, a.e.AnswerInboxAlways(r.PathValue("id"), req.Text, req.Always))
	})
	// blobs
	h("GET /api/v1/blobs/{sha}", func(w http.ResponseWriter, r *http.Request) error {
		b, err := a.st.Blob(r.PathValue("sha"))
		if err != nil {
			return err
		}
		f, err := os.Open(a.e.BlobPath(b.SHA))
		if err != nil {
			return store.ErrNotFound
		}
		defer f.Close()
		w.Header().Set("Content-Type", b.Mime)
		w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
		http.ServeContent(w, r, b.Name, time.Time{}, f) // supports Range for video seeking
		return nil
	})
	h("GET /api/v1/presets", func(w http.ResponseWriter, r *http.Request) error {
		writeJSON(w, 200, core.Presets)
		return nil
	})
	h("GET /api/v1/stream", a.stream)
	// connections (GitHub / GitLab)
	h("GET /api/v1/connections", func(w http.ResponseWriter, r *http.Request) error {
		v, err := a.e.ConnectionViews(r.Context())
		if err != nil {
			return err
		}
		writeJSON(w, 200, v)
		return nil
	})
	h("POST /api/v1/connections/gitlab", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Name    string `json:"name"`
			BaseURL string `json:"base_url"`
			Token   string `json:"token"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		c, err := a.e.ConnectGitLab(r.Context(), req.Name, req.BaseURL, req.Token)
		if err != nil {
			return err
		}
		a.e.Emit("", "", "connection", map[string]string{"id": c.ID, "kind": "gitlab"}, true)
		writeJSON(w, 201, a.e.ConnectionView(r.Context(), *c))
		return nil
	})
	h("POST /api/v1/connections/github", func(w http.ResponseWriter, r *http.Request) error {
		// The user's browser finishes the setup on github.com; see connectRoutes.
		var req struct {
			Name string `json:"name"`
		}
		if err := decode(r, &req); err != nil { // older clients send no body
			return err
		}
		name, err := a.e.GitHubSetupName(req.Name)
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]string{"url": a.base + "/connect/github/start?state=" + a.e.NewGitHubSetup(name)})
		return nil
	})
	h("POST /api/v1/connections/github/token", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Name  string `json:"name"`
			Token string `json:"token"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		c, err := a.e.ConnectGitHubToken(r.Context(), req.Name, req.Token)
		if err != nil {
			return err
		}
		a.e.Emit("", "", "connection", map[string]string{"id": c.ID, "kind": "github"}, true)
		writeJSON(w, 201, a.e.ConnectionView(r.Context(), *c))
		return nil
	})
	h("PATCH /api/v1/connections/{id}", func(w http.ResponseWriter, r *http.Request) error {
		// {name}: rename; {token}: replace a personal access token (same account); or both.
		var req struct {
			Name  *string `json:"name"`
			Token *string `json:"token"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		if req.Name == nil && req.Token == nil {
			return errors.New("send a name or a token")
		}
		// both or neither: the token is checked, then name and token change together
		c, err := a.e.UpdateConnection(r.Context(), r.PathValue("id"), req.Name, req.Token)
		if err != nil {
			return err
		}
		a.e.Emit("", "", "connection", map[string]string{"id": c.ID, "kind": c.Kind}, true)
		writeJSON(w, 200, a.e.ConnectionView(r.Context(), *c))
		return nil
	})
	h("GET /api/v1/connections/{id}/repos", func(w http.ResponseWriter, r *http.Request) error {
		repos, err := a.e.Repos(r.Context(), r.PathValue("id"), r.URL.Query().Get("q"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, nonNil(repos))
		return nil
	})
	h("DELETE /api/v1/connections/{id}", func(w http.ResponseWriter, r *http.Request) error {
		a.e.ForgetConnection(r.PathValue("id"))
		return ok(w, a.st.DeleteConnection(r.PathValue("id")))
	})
	// The project's one main chat: its orchestrator (created on first use).
	h("POST /api/v1/projects/{id}/main", func(w http.ResponseWriter, r *http.Request) error {
		t, err := a.e.MainThread(r.PathValue("id"))
		if err != nil {
			return err
		}
		a.e.WarmUp(t) // the project was opened: its next message shouldn't wait
		writeJSON(w, 200, t)
		return nil
	})
	root := http.NewServeMux()
	a.connectRoutes(root)
	a.machineRoutes(h, root)
	a.resourceRoutes(h)
	a.skillRoutes(h)
	a.mcpRoutes(h) // connected tools (mcp.go)
	root.Handle("/", a.guard(gzipJSON(mux)))
	return apiLevels(root) // (compat.go: the Switchboard-Api header, and 426 for a too-old client)
}

// connectRoutes serve the browser side of the GitHub App setup. GitHub sends the browser
// here, so they sit outside the web-page guard; each step that changes something is
// authorised by a single-use random state instead. The pages that only show something (the
// last page, the icon step and the icon itself) show what any request to the server may read.
func (a *API) connectRoutes(mux *http.ServeMux) {
	page := func(w http.ResponseWriter, title, body string) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; img-src 'self'; form-action https://github.com; script-src 'unsafe-inline'")
		fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><title>%s</title><body style="font:16px system-ui;background:#1a1b26;color:#c0caf5;display:grid;place-items:center;min-height:90vh"><div style="max-width:520px;text-align:center"><h2>%s</h2>%s</div>`, html.EscapeString(title), html.EscapeString(title), body)
	}
	mux.HandleFunc("GET /connect/github/start", func(w http.ResponseWriter, r *http.Request) {
		name, valid := a.e.TakeGitHubState(r.URL.Query().Get("state"))
		if !valid {
			page(w, "Link expired", "<p>Start again from Switchboard's settings.</p>")
			return
		}
		next := a.e.NewGitHubSetup(name) // the callback step gets its own state
		manifest, _ := json.Marshal(core.GitHubManifest(a.base))
		page(w, "Creating your Switchboard GitHub App…", fmt.Sprintf(`<p>GitHub will ask you to confirm. The app is private to your account.</p>
<form id="f" method="post" action="https://github.com/settings/apps/new?state=%s"><input type="hidden" name="manifest" value="%s"><button>Continue to GitHub</button></form>
<script>document.getElementById("f").submit()</script>`, url.QueryEscape(next), html.EscapeString(string(manifest))))
	})
	mux.HandleFunc("GET /connect/github/callback", func(w http.ResponseWriter, r *http.Request) {
		name, valid := a.e.TakeGitHubState(r.URL.Query().Get("state"))
		if !valid {
			page(w, "Link expired", "<p>Start again from Switchboard's settings.</p>")
			return
		}
		c, slug, err := a.e.CompleteGitHubApp(r.Context(), r.URL.Query().Get("code"), name)
		if err != nil {
			page(w, "GitHub setup failed", "<p>"+html.EscapeString(err.Error())+"</p>")
			return
		}
		a.e.Emit("", "", "connection", map[string]string{"id": c.ID, "kind": "github"}, true)
		http.Redirect(w, r, "https://github.com/apps/"+url.PathEscape(slug)+"/installations/new", http.StatusFound)
	})
	mux.HandleFunc("GET /connect/github/installed", func(w http.ResponseWriter, r *http.Request) {
		// Installing (or changing repositories) on github.com lands here. Nothing is recorded:
		// installations are read live from GitHub with the app's key, so this only refreshes.
		a.e.ForgetConnection("")
		a.e.Emit("", "", "connection", map[string]string{"kind": "github"}, true)
		page(w, "GitHub is connected", "<p>You can close this tab. Your repositories are now available in Switchboard.</p>"+
			`<section style="margin-top:28px;padding:16px 18px;border:1px solid #3b4261;border-radius:12px;text-align:left"><h3 style="margin:0 0 12px">Give the app Switchboard's icon</h3>`+
			a.iconStep("")+"</section>")
	})
	// The same step for an app connected before (Settings → Git hosts); connection keeps it to one.
	mux.HandleFunc("GET /connect/github/icon", func(w http.ResponseWriter, r *http.Request) {
		page(w, "Give the app Switchboard's icon", `<div style="text-align:left">`+a.iconStep(r.URL.Query().Get("connection"))+"</div>")
	})
	mux.HandleFunc("GET /connect/github/logo.png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		_, _ = w.Write(logo.LogoPNG)
	})
}

// iconStep is the optional last step of the GitHub App setup: giving the app Switchboard's
// logo, so what agents post on GitHub shows it instead of GitHub's generated pattern. GitHub
// has no manifest field or API for an app's logo, only an upload on the app's settings page, so
// the page offers the PNG and a link to that page for each GitHub App connection (only: one
// connection's id, or all). It reads the store only, so it can't fail or wait on GitHub.
func (a *API) iconStep(only string) string {
	link := func(href, text string) string {
		return `<a href="` + html.EscapeString(href) + `" target="_blank" rel="noopener" style="color:#7aa2f7">` + html.EscapeString(text) + "</a>"
	}
	apps, _ := a.e.GitHubApps(only) // (a store error: the step without a link to the app)
	var b strings.Builder
	b.WriteString(`<div style="display:flex;gap:16px;align-items:center"><img src="/connect/github/logo.png" width="64" height="64" alt="Switchboard's icon" style="border-radius:14px;flex:none">`)
	b.WriteString(`<p style="margin:0">Optional. Until the app has a logo, GitHub shows a generated pattern next to what your agents post there, such as pull requests and comments. Download the icon, open the app's settings on GitHub, and under <b>Display information</b> click <b>Upload a logo</b>.</p></div>`)
	b.WriteString(`<p style="margin:14px 0 0"><a href="/connect/github/logo.png" download="switchboard-icon.png" style="color:#7aa2f7">Download the icon</a></p>`)
	switch {
	case len(apps) == 1:
		b.WriteString(`<p style="margin:8px 0 0">` + link(apps[0].Settings, "Open the app's settings on GitHub") + "</p>")
	case len(apps) > 1:
		for _, app := range apps {
			b.WriteString(`<p style="margin:8px 0 0">` + link(app.Settings, "Open the settings of “"+app.Name+"” on GitHub") + "</p>")
		}
	default:
		b.WriteString(`<p style="margin:8px 0 0">` + link("https://github.com/settings/apps", "Open your GitHub Apps") + " and click <b>Edit</b> next to the app.</p>")
	}
	return b.String()
}

// guard: there are no accounts or tokens, since the server is reached on the user's mesh (or
// this computer) only, and everything that reaches it may use and manage it. Agents can't
// reach it: their containers have no network, and their proxy refuses local and mesh
// addresses. A web page in a browser could send it requests (though not read the answers), so
// one that changes something is refused when a page sent it (browsers mark those with Origin
// or Sec-Fetch-Site), unless it's one of the server's own pages. Reading stays open to
// navigations, like GitHub sending the browser back after connecting.
func (a *API) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		changes := r.Method != http.MethodGet && r.Method != http.MethodHead
		site := r.Header.Get("Sec-Fetch-Site")
		if o := r.Header.Get("Origin"); changes && (o != "" && !a.ownOrigin(o) || site == "cross-site" || site == "same-site") {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "requests from web pages aren't accepted"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ---------- handlers ----------

func (a *API) listProviders(w http.ResponseWriter, r *http.Request) error {
	ps, err := a.st.Providers()
	if err != nil {
		return err
	}
	writeJSON(w, 200, nonNil(ps))
	return nil
}

func (a *API) createProvider(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Name    string `json:"name"`
		Kind    string `json:"kind"`
		BaseURL string `json:"base_url"`
		APIKey  string `json:"api_key"`
	}
	err := decode(r, &req)
	if err != nil {
		return err
	}
	if req.Name, err = core.ProviderName(req.Name); err != nil {
		return err
	}
	kind, base, err := core.NormalizeProvider(req.Kind, strings.TrimSpace(req.BaseURL), strings.TrimSpace(req.APIKey))
	if err != nil {
		return err
	}
	if kind == core.KindOpenRouter { // (a new vendor provider may name its own address; this one can't)
		if err := core.CheckProviderKey(r.Context(), &store.Provider{Name: req.Name, Kind: kind, BaseURL: base}, strings.TrimSpace(req.APIKey)); err != nil {
			return err
		}
	}
	p, err := a.st.CreateProvider(req.Name, kind, base, strings.TrimSpace(req.APIKey))
	if err != nil {
		return err
	}
	models, err := a.e.RefreshModels(r.Context(), p.ID)
	resp := map[string]any{"provider": p, "models": nonNil(models)}
	if err != nil {
		resp["warning"] = "saved, but could not list models: " + err.Error()
	}
	writeJSON(w, 201, resp)
	return nil
}

type projectReq struct {
	Name         *string            `json:"name"`
	Repos        *[]store.Repo      `json:"repos"`
	Bootstrap    *string            `json:"bootstrap"`
	StartHook    *string            `json:"start_hook"`
	Env          *map[string]string `json:"env"`
	DefaultModel *string            `json:"default_model"`
	Network      *string            `json:"network"`
	Allow        *[]string          `json:"allow"`
	Permission   *string            `json:"permission"`
	// chats run only on machines with all of these labels
	MachineLabels *[]string `json:"machine_labels"`
	FallbackModel *string   `json:"fallback_model"`
	// the advisor its chats consult: "" the server's default, "off" none, or a model id
	Advisor *string `json:"advisor"`
	// its chats' reasoning effort when they set none (for models that take it); "" the model's
	DefaultEffort *string `json:"default_effort"`
	// the model agents start on when none is named; "" the model of the chat that starts them
	DefaultAgentModel *string `json:"default_agent_model"`
	// Docker for agents: "on" or "off" (set explicitly), "" (back to the default, on)
	Docker *string `json:"docker"`
	// Android devices for agents: "on" or "off" (the default); the API level (0: the
	// default) and the shape ("": the default)
	Android        *string `json:"android"`
	AndroidAPI     *int    `json:"android_api"`
	AndroidProfile *string `json:"android_profile"`
}

func (req projectReq) apply(p *store.Project, st *store.Store) error {
	if req.Name != nil {
		p.Name = strings.TrimSpace(*req.Name)
	}
	if req.Repos != nil {
		core.CleanRepos(*req.Repos)
		if err := core.ValidateRepos(*req.Repos); err != nil {
			return err
		}
		p.Repos = *req.Repos
	}
	if req.Bootstrap != nil {
		p.Bootstrap = *req.Bootstrap
	}
	if req.StartHook != nil {
		p.StartHook = *req.StartHook
	}
	if req.Env != nil {
		for k := range *req.Env {
			if !envNameOK(k) {
				return fmt.Errorf("invalid variable name %q", k)
			}
		}
		p.Env = *req.Env
	}
	if req.DefaultModel != nil {
		if *req.DefaultModel != "" {
			if _, err := st.Model(*req.DefaultModel); err != nil {
				return fmt.Errorf("unknown model %q", *req.DefaultModel)
			}
		}
		p.DefaultModel = *req.DefaultModel
	}
	if req.Network != nil {
		switch *req.Network {
		case "open", "restricted", "none":
			p.Network = *req.Network
		default:
			return fmt.Errorf("network must be open, restricted or none")
		}
	}
	if req.Permission != nil {
		if *req.Permission != "auto" && *req.Permission != "ask" {
			return fmt.Errorf("permission must be auto or ask")
		}
		p.Permission = *req.Permission
	}
	if req.Allow != nil {
		p.Allow = *req.Allow
	}
	if req.MachineLabels != nil {
		p.MachineLabels = core.CleanLabels(*req.MachineLabels)
	}
	if req.FallbackModel != nil {
		if *req.FallbackModel != "" {
			if _, err := st.Model(*req.FallbackModel); err != nil {
				return fmt.Errorf("unknown fallback model %q", *req.FallbackModel)
			}
		}
		p.FallbackModel = *req.FallbackModel
	}
	if req.Android != nil {
		switch v := strings.TrimSpace(*req.Android); v {
		case "on":
			p.Android = "on"
		case "off", "":
			p.Android = ""
		default:
			return fmt.Errorf("android: on or off, not %q", v)
		}
	}
	if req.AndroidAPI != nil {
		if _, ok := chatdev.Pins().Image(*req.AndroidAPI); !ok && *req.AndroidAPI != 0 {
			return fmt.Errorf("android_api: %d isn't offered (offered: %v)", *req.AndroidAPI, chatdev.Pins().APIs())
		}
		p.AndroidAPI = *req.AndroidAPI
	}
	if req.AndroidProfile != nil {
		if _, ok := chatdev.ProfileByID(*req.AndroidProfile); !ok && *req.AndroidProfile != "" {
			return fmt.Errorf("android_profile: phone, phone_hd or tablet, not %q", *req.AndroidProfile)
		}
		p.AndroidProfile = *req.AndroidProfile
	}
	if req.Docker != nil {
		switch v := strings.TrimSpace(*req.Docker); v {
		case "": // (back to the default)
			p.Docker = ""
		case "on", "off": // (set: it reads back with docker_default false)
			p.Docker = v
		default:
			return fmt.Errorf("docker: on or off, not %q", v)
		}
	}
	if req.DefaultAgentModel != nil {
		v := strings.TrimSpace(*req.DefaultAgentModel)
		if v != "" {
			m, err := st.Model(v)
			if err != nil {
				return fmt.Errorf("unknown agent model %q", v)
			}
			if !core.CanRunAgents(*m) {
				return fmt.Errorf("%s can't run agents (it doesn't use tools, or is an embedding model)", m.Name)
			}
		}
		p.DefaultAgentModel = v
	}
	if req.Advisor != nil {
		v := strings.TrimSpace(*req.Advisor)
		if v != "" && v != "off" {
			if _, err := st.Model(v); err != nil {
				return fmt.Errorf("unknown advisor model %q (use a model id, \"off\", or empty for the server's default)", v)
			}
		}
		p.Advisor = v
	}
	if req.DefaultEffort != nil {
		if err := core.ValidEffortLevel(*req.DefaultEffort); err != nil {
			return err
		}
		p.DefaultEffort = *req.DefaultEffort
	}
	if p.Name == "" {
		return fmt.Errorf("name is required")
	}
	return nil
}

func envNameOK(k string) bool {
	if k == "" {
		return false
	}
	for i, c := range k {
		if !(c == '_' || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (i > 0 && c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}

func (a *API) createProject(w http.ResponseWriter, r *http.Request) error {
	var req projectReq
	if err := decode(r, &req); err != nil {
		return err
	}
	p := &store.Project{Network: "open"}
	if err := req.apply(p, a.st); err != nil {
		return err
	}
	if err := a.e.ValidateRepoConns(p.Repos); err != nil {
		return err
	}
	if err := a.e.CheckNewRepos(r.Context(), p.Repos, nil); err != nil {
		return err
	}
	if p.DefaultModel == "" { // pick the first tool-capable model
		ms, _ := a.st.Models()
		for _, m := range ms {
			if m.Caps.Tools == nil || *m.Caps.Tools {
				p.DefaultModel = m.ID
				break
			}
		}
	}
	if err := a.st.CreateProject(p); err != nil {
		return err
	}
	a.e.Emit(p.ID, "", "project", p, false)
	if p.DefaultModel != "" {
		_, _ = a.e.MainThread(p.ID) // every project has one main chat
	}
	writeJSON(w, 201, p)
	return nil
}

func (a *API) getProject(w http.ResponseWriter, r *http.Request) error {
	p, err := a.st.Project(r.PathValue("id"))
	if err != nil {
		return err
	}
	all, _ := a.st.Secrets(p.ID)
	secs := []store.Secret{}
	for _, x := range all { // (registry logins have their own list: registry_logins)
		if x.Scope != store.ScopeRegistry {
			secs = append(secs, x)
		}
	}
	// registry_logins: its registry logins for the image cache (host and username)
	// repo_problems: the repositories the repository policy doesn't allow (name → message);
	// the project's chats won't start until they're allowed or changed
	// mcp_hosts / mcp_reach: what its chats reach through Switchboard's connected tools (the
	// Network section says so)
	reach := a.e.McpHosts(p.ID)
	hosts := []string{}
	for _, x := range reach {
		hosts = append(hosts, x.Host)
	}
	writeJSON(w, 200, map[string]any{"project": p, "secrets": secs, "registry_logins": a.e.RegistryLogins(p.ID),
		"repo_problems": a.e.RepoProblems(r.Context(), p), "mcp_hosts": hosts, "mcp_reach": reach})
	return nil
}

func (a *API) patchProject(w http.ResponseWriter, r *http.Request) error {
	var req projectReq
	if err := decode(r, &req); err != nil {
		return err
	}
	p, err := a.st.Project(r.PathValue("id"))
	if err != nil {
		return err
	}
	permission, advisor, agentModel, docker, android := p.Permission, p.Advisor, p.DefaultAgentModel, p.Docker, p.Android
	before := p.Repos
	if err := req.apply(p, a.st); err != nil {
		return err
	}
	if err := a.e.ValidateRepoConns(p.Repos); err != nil {
		return err
	}
	if err := a.e.CheckNewRepos(r.Context(), p.Repos, before); err != nil {
		return err
	}
	if err := a.e.CheckRepoBranches(r.Context(), p, before); err != nil {
		return err
	}
	if err := a.st.UpdateProject(p); err != nil {
		return err
	}
	a.e.RepoBranchesChanged(p, before) // (sb/main follows a repository's new branch while it holds no accepted work)
	a.e.Emit(p.ID, "", "project", p, false)
	a.e.ProjectUpdated(p)
	if p.Docker != docker {
		a.e.DockerSwitched(p)
	}
	if p.Android != android {
		a.e.AndroidSwitched(p)
	}
	// running chats switch modes, or learn of their advisor (its tool and instructions), after
	// their current turn
	if p.Permission != permission || p.Advisor != advisor {
		a.e.ReloadAgents(func(t *store.Thread) bool { return t.ProjectID == p.ID })
	} else if p.DefaultAgentModel != agentModel { // (those that start agents: their models list names it)
		a.e.ReloadAgents(func(t *store.Thread) bool { return t.ProjectID == p.ID && a.e.CanSpawn(t) })
	}
	if req.Bootstrap != nil && !a.e.ImageUpToDate(p.ID) {
		// built on a machine in the background (no script: the base image, recorded here;
		// core/workerbuilds.go); running chats keep their container until they're next given
		// work while idle
		a.e.BuildProjectImage(p.ID, "")
	}
	writeJSON(w, 200, p)
	return nil
}

func (a *API) putSecret(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Value string `json:"value"`
		Scope string `json:"scope"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	name := r.PathValue("name")
	if !envNameOK(name) {
		return fmt.Errorf("invalid secret name %q", name)
	}
	switch req.Scope {
	case "":
		req.Scope = "chat"
	case "chat", "start", "build":
	default:
		return fmt.Errorf("scope must be chat, start or build")
	}
	if _, err := a.st.Project(r.PathValue("id")); err != nil {
		return err
	}
	defer a.e.InvalidateSecrets(r.PathValue("id"))
	before := a.e.ImageKey(r.PathValue("id"))
	if err := a.st.PutSecret(r.PathValue("id"), name, req.Value, req.Scope); err != nil {
		return err
	}
	a.e.ImageInputsChanged(r.PathValue("id"), before) // (a build secret: the image is built again)
	return ok(w, nil)
}

func (a *API) createThread(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Title    string         `json:"title"`
		ModelID  string         `json:"model_id"`
		Kind     string         `json:"kind"` // orchestrator | chat
		Text     string         `json:"text"` // optional first message
		Grant    store.Grant    `json:"grant"`
		Mentions []core.Mention `json:"mentions"` // the first message's
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	p, err := a.st.Project(r.PathValue("id"))
	if err != nil {
		return err
	}
	if req.Kind == "" {
		req.Kind = "chat"
	}
	if req.Kind != "chat" && req.Kind != "orchestrator" {
		return fmt.Errorf("kind must be chat or orchestrator")
	}
	if req.ModelID == "" {
		req.ModelID = p.DefaultModel
	}
	if _, err := a.st.Model(req.ModelID); err != nil {
		return fmt.Errorf("pick a model (add a provider first): %q is unknown", req.ModelID)
	}
	if req.Title == "" {
		req.Title = map[string]string{"orchestrator": "Orchestrator", "chat": "New chat"}[req.Kind]
	}
	t := &store.Thread{ProjectID: p.ID, Kind: req.Kind, Title: req.Title, ModelID: req.ModelID}
	// (no chat is made for a bad first message; one that mentions a model starts on it, and
	// mentions without a token have the server write it into the text)
	switchTo, first, err := a.e.CheckMentions(t, req.Text, req.Mentions)
	if err != nil {
		return err
	}
	if switchTo != "" {
		t.ModelID = switchTo
	}
	if err := a.st.CreateThread(t); err != nil {
		return err
	}
	a.e.Emit(p.ID, t.ID, "thread", t, false)
	if strings.TrimSpace(first) != "" {
		if err := a.e.PostUserMessageWith(t.ID, req.Text, req.Grant, nil, req.Mentions); err != nil {
			return err
		}
	}
	writeJSON(w, 201, t)
	return nil
}

// stream is the SSE event feed: replay stored events after ?since=, then live events
// (including ephemeral text deltas). Filter with ?project=. Every write has a deadline
// (streamWriteWait): a client that stops reading ends its stream instead of holding it.
func (a *API) stream(w http.ResponseWriter, r *http.Request) error {
	rc := http.NewResponseController(w)
	project := r.URL.Query().Get("project")
	since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	if v := r.Header.Get("Last-Event-ID"); v != "" {
		since, _ = strconv.ParseInt(v, 10, 64)
	}
	sub := a.e.Hub().SubscribeWire(project)
	defer a.e.Hub().Unsubscribe(sub)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)
	var buf bytes.Buffer // what goes with the next flush
	add := func(ev *store.Event) {
		b := ev.Wire // (encoded once for every stream: Hub.SubscribeWire)
		if b == nil {
			b, _ = json.Marshal(ev)
		}
		if ev.ID > 0 {
			fmt.Fprintf(&buf, "id: %d\n", ev.ID)
		}
		buf.WriteString("data: ")
		buf.Write(b)
		buf.WriteString("\n\n")
	}
	flush := func() bool { // false: the client is gone or stopped reading
		if err := rc.SetWriteDeadline(time.Now().Add(streamWriteWait)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return false
		}
		_, err := w.Write(buf.Bytes())
		buf.Reset()
		return err == nil && rc.Flush() == nil
	}
	last := since
	replay := func() bool { // stored events after `last`, in pages
		for {
			evs, err := a.st.StreamEvents(project, last, 1000)
			if err != nil {
				return false
			}
			for i := range evs {
				add(&evs[i])
				last = evs[i].ID
			}
			if len(evs) > 0 && !flush() {
				return false
			}
			if len(evs) < 1000 {
				return true
			}
		}
	}
	if !replay() {
		return nil
	}
	fmt.Fprintf(&buf, "event: ready\ndata: {\"last\":%d}\n\n", last)
	if !flush() {
		return nil
	}
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return nil
		case <-ping.C:
			buf.WriteString(": ping\n\n")
			if !flush() {
				return nil
			}
		case ev := <-sub.C:
			// this event and those already waiting (up to 256 KB) go with one flush
			for {
				if sub.TakeLagged() && !replay() {
					return nil
				}
				if ev.ID == 0 || ev.ID > last { // (else already replayed)
					if ev.ID > 0 {
						last = ev.ID
					}
					add(ev)
				}
				if buf.Len() >= 256<<10 {
					break
				}
				next, ok := tryRecv(sub.C)
				if !ok {
					break
				}
				ev = next
			}
			if buf.Len() > 0 && !flush() {
				return nil
			}
		}
	}
}

func tryRecv(c chan *store.Event) (*store.Event, bool) {
	select {
	case ev := <-c:
		return ev, true
	default:
		return nil, false
	}
}

// streamWriteWait bounds each write to the event stream (pings come every 20 s).
var streamWriteWait = 30 * time.Second

// ---------- helpers ----------

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 4<<20))
	if err := dec.Decode(v); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("invalid JSON: %v", err)
	}
	return nil
}

func ok(w http.ResponseWriter, err error) error {
	if err != nil {
		return err
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
	return nil
}

// writeEvents answers with a JSON array of events written as they're read, a page at a time
// (a long transcript isn't held whole). An error before the first page is the answer; one
// after it cuts the array short (the status is sent), and the client sees broken JSON.
func writeEvents(w http.ResponseWriter, read func(page func([]store.Event) error) error) error {
	started := false
	var werr error
	var buf bytes.Buffer // (a page's worth, reused)
	enc := json.NewEncoder(&buf)
	err := read(func(evs []store.Event) error {
		buf.Reset()
		for i := range evs {
			if !started {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(200)
				buf.WriteByte('[')
				started = true
			} else {
				buf.WriteByte(',')
			}
			if err := enc.Encode(&evs[i]); err != nil {
				return err
			}
			buf.Truncate(buf.Len() - 1) // (Encode's newline)
		}
		_, werr = w.Write(buf.Bytes())
		return werr
	})
	if !started {
		if err != nil {
			return err
		}
		writeJSON(w, 200, []store.Event{})
		return nil
	}
	if err != nil {
		if err != werr { // (a client that went away isn't news)
			log.Printf("events: cut short: %v", err)
		}
		return nil
	}
	_, _ = io.WriteString(w, "]\n")
	return nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// writeArtifact answers with an artifact; a plan with the page the apps show for it (its
// content stays the markdown to edit).
func writeArtifact(w http.ResponseWriter, ar *store.Artifact) {
	if ar.Kind == "plan" {
		writeJSON(w, 200, struct {
			*store.Artifact
			Page string `json:"page"`
		}{ar, core.PlanPage(ar.Title, ar.Content)})
		return
	}
	if ar.Kind == "html" && ar.Canvas == 2 {
		// a design canvas built by an older server gets this one's bar and script (the fixes
		// reach the canvases already saved); what is stored is left as it is. Only one the
		// server says it built: a page stored as it is keeps what it has. And one it can't
		// serve with its own start and script is no canvas (0), whatever the table says
		fresh, hosted := core.CanvasServe(ar.Content)
		c := *ar
		if hosted {
			// (with the artboards' shared SVG definitions sent once: canvas.js puts the copies
			// back, and a page sent back, an edit, is put back first: UserCanvasPage)
			c.Content = core.DeflateCanvasDefs(fresh)
		} else {
			c.Canvas = 0
		}
		ar = &c
	}
	writeJSON(w, 200, ar)
}
