package api

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Browsing and deleting a project's artifacts (the app's Artifacts browser). Deleting is
// permanent; the user's deletes show in no transcript, but every app's lists follow the
// artifacts_deleted event.
func (a *API) artifactRoutes(h func(string, func(http.ResponseWriter, *http.Request) error)) {
	// A bare array, as before: newest first, 200 at a time unless limit says otherwise (at
	// most 1000). The number matching (before limit and offset) is in X-Total-Count.
	h("GET /api/v1/projects/{id}/artifacts", func(w http.ResponseWriter, r *http.Request) error {
		f, err := artifactFilter(r)
		if err != nil {
			return err
		}
		as, total, err := a.st.ListArtifacts(r.PathValue("id"), f)
		if err != nil {
			return err
		}
		w.Header().Set("X-Total-Count", strconv.Itoa(total))
		writeJSON(w, 200, nonNil(as))
		return nil
	})
	h("DELETE /api/v1/artifacts/{id}", func(w http.ResponseWriter, r *http.Request) error {
		ar, err := a.st.Artifact(r.PathValue("id"), 0)
		if err != nil {
			return err
		}
		deleted, err := a.e.DeleteArtifacts(ar.ProjectID, "", "user", []string{ar.ID}, "")
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"deleted": ids(deleted)})
		return nil
	})
	// Several at once; all or nothing (an id of another project deletes none).
	h("POST /api/v1/projects/{id}/artifacts/delete", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			IDs []string `json:"ids"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		deleted, err := a.e.DeleteArtifacts(r.PathValue("id"), "", "user", req.IDs, "")
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"deleted": ids(deleted)})
		return nil
	})
}

func ids(as []store.Artifact) []string {
	out := make([]string, len(as))
	for i, a := range as {
		out[i] = a.ID
	}
	return out
}

// artifactFilter reads ?q=&kind=&chat=&updated_after=&updated_before=&sort=&order=&limit=&offset=
// (kind may repeat or be comma separated; times are unix milliseconds).
func artifactFilter(r *http.Request) (store.ArtifactFilter, error) {
	q := r.URL.Query()
	f := store.ArtifactFilter{Query: q.Get("q"), ThreadID: q.Get("chat"), Sort: q.Get("sort"), Order: q.Get("order")}
	for _, k := range q["kind"] {
		for _, k := range strings.Split(k, ",") {
			if k = strings.TrimSpace(k); k != "" {
				f.Kinds = append(f.Kinds, k)
			}
		}
	}
	num := func(name string, dst *int64) error {
		if v := q.Get(name); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n < 0 {
				return fmt.Errorf("%s is a non-negative number", name)
			}
			*dst = n
		}
		return nil
	}
	var limit, offset int64
	for name, dst := range map[string]*int64{"updated_after": &f.UpdatedAfter, "updated_before": &f.UpdatedBefore, "limit": &limit, "offset": &offset} {
		if err := num(name, dst); err != nil {
			return f, err
		}
	}
	if limit == 0 {
		limit = 200
	}
	if limit > 1000 {
		limit = 1000
	}
	f.Limit, f.Offset = int(limit), int(offset)
	return f, nil
}
