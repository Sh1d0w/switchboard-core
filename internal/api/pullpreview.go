package api

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// The Ready to merge lane (core/prpreview.go): a request's preview and diff, the media its
// description shows (through the server: the host's token never reaches the apps), the
// user's comment, and the merge the user clicks, pinned to the head they saw. All the Owner's, as the list is.
func (a *API) pullPreviewRoutes(h func(string, func(http.ResponseWriter, *http.Request) error)) {
	num := func(r *http.Request) (int, error) {
		n, err := strconv.Atoi(r.PathValue("n"))
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("bad request number")
		}
		return n, nil
	}
	h("GET /api/v1/projects/{id}/pulls/{repo}/{n}/preview", func(w http.ResponseWriter, r *http.Request) error {
		n, err := num(r)
		if err != nil {
			return err
		}
		pv, err := a.e.PullPreview(r.Context(), r.PathValue("id"), r.PathValue("repo"), n, r.URL.Query().Get("refresh") == "1")
		if err != nil {
			return hostErr(w, err)
		}
		writeJSON(w, 200, pv)
		return nil
	})
	h("GET /api/v1/projects/{id}/pulls/{repo}/{n}/diff", func(w http.ResponseWriter, r *http.Request) error {
		n, err := num(r)
		if err != nil {
			return err
		}
		d, err := a.e.PullDiff(r.Context(), r.PathValue("id"), r.PathValue("repo"), n, r.URL.Query().Get("refresh") == "1")
		if err != nil {
			return hostErr(w, err)
		}
		writeJSON(w, 200, d)
		return nil
	})
	h("POST /api/v1/projects/{id}/pulls/{repo}/{n}/comments", func(w http.ResponseWriter, r *http.Request) error {
		n, err := num(r)
		if err != nil {
			return err
		}
		var in struct {
			Body string `json:"body"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 512<<10)).Decode(&in); err != nil {
			return fmt.Errorf("bad body: %w", err)
		}
		c, err := a.e.CommentPull(r.Context(), r.PathValue("id"), r.PathValue("repo"), n, in.Body)
		if err != nil {
			return hostErr(w, err)
		}
		writeJSON(w, 201, c)
		return nil
	})
	h("GET /api/v1/projects/{id}/pulls/{repo}/{n}/media", func(w http.ResponseWriter, r *http.Request) error {
		n, err := num(r)
		if err != nil {
			return err
		}
		rng := r.Header.Get("Range")
		resp, err := a.e.PullMedia(r.Context(), r.PathValue("id"), r.PathValue("repo"), n, r.URL.Query().Get("u"), rng)
		if err != nil {
			if errors.Is(err, core.ErrMediaOrigin) {
				writeJSON(w, 403, map[string]string{"error": err.Error()})
				return nil
			}
			return hostErr(w, err)
		}
		defer resp.Body.Close()
		br := bufio.NewReaderSize(io.LimitReader(resp.Body, 50<<20), 512)
		head, _ := br.Peek(512)
		typ := core.MediaType(head)
		if resp.StatusCode == 206 && !strings.HasPrefix(resp.Header.Get("Content-Range"), "bytes 0-") {
			// (a later part of a video can't be sniffed: the host's type, if it's a video)
			if ct := resp.Header.Get("Content-Type"); strings.HasPrefix(ct, "video/") {
				typ = strings.TrimSpace(strings.Split(ct, ";")[0])
			}
		}
		if typ == "" {
			writeJSON(w, 415, map[string]string{"error": "not an image or a video"})
			return nil
		}
		hd := w.Header()
		hd.Set("Content-Type", typ)
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("Content-Security-Policy", "default-src 'none'; sandbox")
		hd.Set("Cache-Control", "private, max-age=300")
		for _, k := range []string{"Content-Length", "Content-Range", "Accept-Ranges"} {
			if v := resp.Header.Get(k); v != "" {
				hd.Set(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, br)
		return nil
	})
	h("POST /api/v1/projects/{id}/pulls/{repo}/{n}/merge", func(w http.ResponseWriter, r *http.Request) error {
		n, err := num(r)
		if err != nil {
			return err
		}
		var in struct {
			SHA    string `json:"sha"`
			Method string `json:"method"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil {
			return fmt.Errorf("bad body: %w", err)
		}
		pv, err := a.e.MergePull(r.Context(), r.PathValue("id"), r.PathValue("repo"), n, strings.TrimSpace(in.SHA), in.Method)
		var refusal *core.MergeRefusal
		if errors.As(err, &refusal) {
			writeJSON(w, 409, map[string]any{"error": refusal.Reason, "preview": refusal.Preview})
			return nil
		}
		if err != nil {
			return hostErr(w, err)
		}
		writeJSON(w, 200, pv)
		return nil
	})
}

// hostErr: a host's refusal answers 502 (the server is fine, the host said no), with its words.
func hostErr(w http.ResponseWriter, err error) error {
	if core.HostStatus(err) != 0 {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return nil
	}
	return err
}
