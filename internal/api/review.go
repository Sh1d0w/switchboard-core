package api

import (
	"fmt"
	"net/http"
	"strconv"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Code review on a chat's diff (the Changes panel): comments on lines, saved as drafts or
// sent at once; a review sends the drafts to the chat's agent as one message.
func (a *API) reviewRoutes(h func(string, func(http.ResponseWriter, *http.Request) error)) {
	// The comments on the chat's diff (drafts too), oldest first, each with its replies:
	// ?limit= (default and max 1000) and ?offset= page them; total is how many there are.
	h("GET /api/v1/threads/{id}/review", func(w http.ResponseWriter, r *http.Request) error {
		cs, err := a.e.ReviewComments(r.PathValue("id"))
		if err != nil {
			return err
		}
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		if limit <= 0 || limit > 1000 {
			limit = 1000
		}
		total := len(cs)
		offset = min(max(offset, 0), total)
		writeJSON(w, 200, map[string]any{"comments": cs[offset:min(total, offset+limit)], "total": total})
		return nil
	})
	// A comment for the review being written (a draft).
	h("POST /api/v1/threads/{id}/review/comments", func(w http.ResponseWriter, r *http.Request) error {
		var in core.ReviewInput
		if err := decode(r, &in); err != nil {
			return err
		}
		c, err := a.e.AddReviewDraft(r.PathValue("id"), in)
		if err != nil {
			return err
		}
		writeJSON(w, 201, c)
		return nil
	})
	// Edit a draft's text, or resolve / reopen a sent comment.
	h("PATCH /api/v1/threads/{id}/review/comments/{cid}", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Body  *string `json:"body"`
			State *string `json:"state"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		id, cid := r.PathValue("id"), r.PathValue("cid")
		if (req.Body == nil) == (req.State == nil) {
			return fmt.Errorf("send either body (a draft's text) or state (resolved or open), not both")
		}
		if req.Body != nil {
			if err := a.e.EditReviewDraft(id, cid, *req.Body); err != nil {
				return err
			}
		}
		if req.State != nil {
			if err := a.e.SetReviewState(id, cid, *req.State); err != nil {
				return err
			}
		}
		return ok(w, nil)
	})
	// Delete a draft (sent comments stay: the agent has read them).
	h("DELETE /api/v1/threads/{id}/review/comments/{cid}", func(w http.ResponseWriter, r *http.Request) error {
		return ok(w, a.e.DeleteReviewDraft(r.PathValue("id"), r.PathValue("cid")))
	})
	// Discard the review being written: every draft.
	h("DELETE /api/v1/threads/{id}/review/comments", func(w http.ResponseWriter, r *http.Request) error {
		n, err := a.e.DiscardReview(r.PathValue("id"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]int{"deleted": n})
		return nil
	})
	// The user's reply in a comment's thread: sent to the agent at once.
	h("POST /api/v1/threads/{id}/review/comments/{cid}/replies", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Body  string      `json:"body"`
			Grant store.Grant `json:"grant"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		if !a.grantAllowed(w, r, req.Grant) {
			return nil
		}
		rep, err := a.e.ReplyToReviewComment(r.PathValue("id"), r.PathValue("cid"), req.Body, req.Grant)
		if err != nil {
			return err
		}
		writeJSON(w, 201, rep)
		return nil
	})
	// Send a review: body (optional overall message), comments sent with it at once, and
	// with drafts every saved draft too. At most 50 comments in all.
	h("POST /api/v1/threads/{id}/review", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Body     string             `json:"body"`
			Grant    store.Grant        `json:"grant"`
			Comments []core.ReviewInput `json:"comments"`
			Drafts   bool               `json:"drafts"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		if !a.grantAllowed(w, r, req.Grant) {
			return nil
		}
		id, cs, err := a.e.SendReview(r.PathValue("id"), req.Body, req.Grant, req.Comments, req.Drafts)
		if err != nil {
			return err
		}
		writeJSON(w, 201, map[string]any{"review_id": id, "comments": cs})
		return nil
	})
}
