package api

import (
	"net/http"
	"strconv"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// ---------- Operator (docs/site/reference/operator.md) ----------

// operatorRoutes serves Operator: its settings, conversations, proposals and stream. Its
// records are its own (core/operator.go): nothing here reads or writes a chat.
func (a *API) operatorRoutes(h func(string, func(http.ResponseWriter, *http.Request) error)) {
	h("GET /api/v1/operator", func(w http.ResponseWriter, r *http.Request) error {
		last := a.e.LastOperatorEvent() // (read first: the snapshot is at least this new)
		cs, err := a.e.OperatorConversations()
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"settings": a.e.OperatorSettings(), "conversations": nonNil(cs), "last_event": last})
		return nil
	})
	h("PUT /api/v1/operator/settings", func(w http.ResponseWriter, r *http.Request) error {
		var req core.OperatorSettingsPatch
		if err := decode(r, &req); err != nil {
			return err
		}
		s, err := a.e.SetOperatorSettings(req)
		if err != nil {
			return err
		}
		writeJSON(w, 200, s)
		return nil
	})
	h("POST /api/v1/operator/conversations", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Scope string `json:"scope"`
			Chat  string `json:"chat"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		c, err := a.e.CreateOperatorConversation(req.Scope, req.Chat)
		if err != nil {
			return err
		}
		writeJSON(w, 200, c)
		return nil
	})
	h("DELETE /api/v1/operator/conversations/{id}", func(w http.ResponseWriter, r *http.Request) error {
		return ok(w, a.e.DeleteOperatorConversation(r.PathValue("id")))
	})
	h("DELETE /api/v1/operator/conversations", func(w http.ResponseWriter, r *http.Request) error {
		return ok(w, a.e.DeleteOperatorConversations())
	})
	h("GET /api/v1/operator/conversations/{id}/events", func(w http.ResponseWriter, r *http.Request) error {
		q := r.URL.Query()
		var eq store.EventsQuery
		if last, _ := strconv.Atoi(q.Get("last")); last > 0 {
			eq.Last = last
			eq.Before, _ = strconv.ParseInt(q.Get("before"), 10, 64)
		} else {
			eq.Since, _ = strconv.ParseInt(q.Get("since"), 10, 64)
		}
		evs, err := a.e.OperatorEvents(r.PathValue("id"), eq)
		if err != nil {
			return err
		}
		writeJSON(w, 200, nonNil(evs))
		return nil
	})
	h("POST /api/v1/operator/conversations/{id}/messages", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Text        string             `json:"text"`
			Attachments []store.Attachment `json:"attachments"` // sha and name; the rest is the server's
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		return ok(w, a.e.PostOperatorMessage(r.PathValue("id"), req.Text, req.Attachments))
	})
	// Files to send with a message, as a chat's (api.go, uploads.go): one in a request, one
	// begun in chunks (then /uploads/{id}), and one removed before it's sent.
	h("POST /api/v1/operator/conversations/{id}/attachments", uploadHandler(a.e.UploadOperatorAttachment))
	h("POST /api/v1/operator/conversations/{id}/uploads", startUploadHandler(a.e.StartOperatorUpload))
	h("DELETE /api/v1/operator/conversations/{id}/attachments/{sha}", func(w http.ResponseWriter, r *http.Request) error {
		return ok(w, a.e.DropOperatorAttachment(r.PathValue("id"), r.PathValue("sha")))
	})
	h("POST /api/v1/operator/conversations/{id}/stop", func(w http.ResponseWriter, r *http.Request) error {
		return ok(w, a.e.StopOperator(r.PathValue("id")))
	})
	h("DELETE /api/v1/operator/conversations/{id}/following/{chat}", func(w http.ResponseWriter, r *http.Request) error {
		c, err := a.e.OperatorUnfollow(r.PathValue("id"), r.PathValue("chat"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, c)
		return nil
	})
	h("GET /api/v1/operator/proposals", func(w http.ResponseWriter, r *http.Request) error {
		ps, err := a.e.OperatorProposals(r.URL.Query().Get("state"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, nonNil(ps))
		return nil
	})
	h("POST /api/v1/operator/proposals/{id}/answer", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Answer string `json:"answer"`
		}
		if ok, err := a.decodeGuarded(w, r, &req, func() bool { return a.e.OperatorAnswerNeedsConfirm(r.PathValue("id"), req.Answer) }); !ok {
			return err
		}
		p, err := a.e.AnswerOperatorProposal(r.Context(), r.PathValue("id"), req.Answer)
		if err != nil {
			return err
		}
		writeJSON(w, 200, p)
		return nil
	})
	h("GET /api/v1/operator/stream", func(w http.ResponseWriter, r *http.Request) error {
		r, stop := a.guardStream(r) // (ends when the caller loses Owner access)
		defer stop()
		return serveStream(w, r, a.e.OperatorHub(), "", a.st.OpStreamEvents)
	})
}
