package api

import (
	"errors"
	"net/http"
)

// Work cards: a coordinator's work, one card a piece (core/work.go), and the user's read marks.
// Changes ride the event stream as an ephemeral `work` event: the apps read the list again.

func (a *API) workRoutes(h func(string, func(http.ResponseWriter, *http.Request) error)) {
	h("GET /api/v1/projects/{id}/work", func(w http.ResponseWriter, r *http.Request) error {
		chat := r.URL.Query().Get("chat")
		if chat == "" {
			return errors.New("chat is required: the coordinator whose work to list")
		}
		v, err := a.e.Work(r.PathValue("id"), chat)
		if err != nil {
			return err
		}
		writeJSON(w, 200, v)
		return nil
	})
	// Every project's top rows and what waits on the server itself (core/worksummary.go).
	h("GET /api/v1/work", func(w http.ResponseWriter, r *http.Request) error {
		v, err := a.e.WorkSummary(r.URL.Query().Get("project"), deviceFrom(r))
		if err != nil {
			return err
		}
		writeJSON(w, 200, v)
		return nil
	})
	h("POST /api/v1/projects/{id}/work/seen", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Chat  string `json:"chat"`
			Cards []struct {
				ID      string `json:"id"`
				Through int64  `json:"through"`
			} `json:"cards"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		if req.Chat == "" || len(req.Cards) == 0 {
			return errors.New("chat and cards are required: each card's id, and the through it was read with")
		}
		through := map[string]int64{}
		for _, c := range req.Cards {
			if c.ID == "" || c.Through < 0 {
				return errors.New("each card needs its id and the through it was read with")
			}
			through[c.ID] = max(through[c.ID], c.Through)
		}
		n, err := a.e.MarkWorkSeen(r.PathValue("id"), req.Chat, through)
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]int{"changed": n})
		return nil
	})
}
