package api

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Large files, uploaded in chunks (core/chunkupload.go): create, PATCH the bytes at the
// server's offset, complete. The answers are JSON; a refusal is {"error": …} with its status,
// and a 409 says the offset to go on from. An older server has none of these routes: the apps
// learn the feature from GET /uploads/limits (404 there). Device scope, as the single request
// is; the upload settings are the owner's (route_scope_golden_test.go).
func (a *API) uploadRoutes(h func(string, func(http.ResponseWriter, *http.Request) error)) {
	h("GET /api/v1/uploads/limits", func(w http.ResponseWriter, r *http.Request) error {
		writeJSON(w, 200, a.e.UploadLimits())
		return nil
	})
	h("POST /api/v1/threads/{id}/uploads", startUploadHandler(a.e.StartUpload))
	h("PATCH /api/v1/uploads/{id}", func(w http.ResponseWriter, r *http.Request) error {
		offset, err := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
		if err != nil || offset < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "offset must be the byte offset to write at"})
			return nil
		}
		if r.ContentLength > core.MaxChunkRequest {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": fmt.Sprintf("a chunk is at most %d MB", core.MaxChunkRequest>>20)})
			return nil
		}
		body, done := core.IdleBody(w, http.MaxBytesReader(w, r.Body, core.MaxChunkRequest))
		defer done()
		next, err := a.e.WriteUpload(r.PathValue("id"), offset, body, r.ContentLength)
		if err != nil {
			return uploadError(w, err)
		}
		writeJSON(w, 200, map[string]int64{"offset": next})
		return nil
	})
	h("GET /api/v1/uploads/{id}", func(w http.ResponseWriter, r *http.Request) error {
		u, err := a.e.UploadStatus(r.PathValue("id"))
		if err != nil {
			return uploadError(w, err)
		}
		writeJSON(w, 200, u)
		return nil
	})
	h("POST /api/v1/uploads/{id}/complete", func(w http.ResponseWriter, r *http.Request) error {
		att, err := a.e.CompleteUpload(r.PathValue("id"))
		if err != nil {
			return uploadError(w, err)
		}
		writeJSON(w, 201, att)
		return nil
	})
	h("DELETE /api/v1/uploads/{id}", func(w http.ResponseWriter, r *http.Request) error {
		if err := a.e.CancelUpload(r.PathValue("id")); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
	// The limits, in bytes (swbctl uploads): PUT changes the ones it's given.
	h("GET /api/v1/settings/uploads", func(w http.ResponseWriter, r *http.Request) error {
		writeJSON(w, 200, a.e.UploadLimits())
		return nil
	})
	h("PUT /api/v1/settings/uploads", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			MaxFile    int64 `json:"max_file"`
			MaxMessage int64 `json:"max_message"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		lim, err := a.e.SetUploadLimits(req.MaxFile, req.MaxMessage)
		if err != nil {
			return err
		}
		writeJSON(w, 200, lim)
		return nil
	})
}

// uploadError answers a refusal with its own status ({"error"}, and "offset" where the client
// goes on from the server's); anything else is the server's failure, a 500 (the apps ask for
// the offset and go on after a 5xx, and give up on a 4xx).
func uploadError(w http.ResponseWriter, err error) error {
	status, body, ok := core.UploadRefusal(err)
	if !ok {
		status, body = http.StatusInternalServerError, map[string]any{"error": err.Error()}
	}
	writeJSON(w, status, body)
	return nil
}

// uploadHandler takes a file in one request: the raw bytes, ?name= its name.
func uploadHandler(put func(id, name string, data []byte) (*store.Attachment, error)) func(http.ResponseWriter, *http.Request) error {
	return func(w http.ResponseWriter, r *http.Request) error {
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, core.MaxAttachmentSize))
		if tooBig := (*http.MaxBytesError)(nil); errors.As(err, &tooBig) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": fmt.Sprintf("file too large (max %d MB)", core.MaxAttachmentSize>>20)})
			return nil
		} else if err != nil {
			return err
		}
		att, err := put(r.PathValue("id"), r.URL.Query().Get("name"), data)
		if err != nil {
			return err
		}
		writeJSON(w, 201, att)
		return nil
	}
}

// startUploadHandler begins a chunked upload.
func startUploadHandler(start func(id, name string, size int64) (*store.PendingUpload, error)) func(http.ResponseWriter, *http.Request) error {
	return func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Name string `json:"name"`
			Size int64  `json:"size"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		u, err := start(r.PathValue("id"), req.Name, req.Size)
		if err != nil {
			return uploadError(w, err)
		}
		writeJSON(w, 201, map[string]any{"id": u.ID, "name": u.Name, "size": u.Size, "offset": u.Offset, "chunk": core.UploadChunk})
		return nil
	}
}
