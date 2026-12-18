package machine

import (
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// attachment streams a file the user sent the chat from the control plane to its runner
// (outside the call relay, which buffers whole answers and base64-encodes them).
func (a *Agent) attachment(w http.ResponseWriter, r *http.Request, threadID, sha string) {
	if !store.ValidBlobSHA(sha) {
		http.Error(w, "no such attachment", http.StatusNotFound)
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), "GET", a.Server+"/machine/v1/t/"+threadID+"/attachments/"+sha, nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	req.Header.Set("Authorization", "Bearer "+a.token())
	resp, err := a.client.Do(req)
	if err != nil {
		http.Error(w, "control plane unreachable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	if resp.ContentLength >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// consultBlobRe: a consult agent's blob route in its host chat's container (its runner's paths
// are under /consult/<id>: core/consult.go).
var consultBlobRe = regexp.MustCompile(`^/consult/([A-Za-z0-9_-]{1,64})(/blob(?:/.*)?)$`)

// blobURL is the control plane's route for a chat's (or its consult agent's) files.
func (a *Agent) blobURL(threadID, consult, rest string, q url.Values) string {
	if consult != "" {
		q.Set("consult", consult)
	}
	u := a.Server + "/machine/v1/t/" + threadID + "/blobs" + rest
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u
}

// putBlob streams a file the runner sends out of the container (ctl PUT /blob?name=) to the
// control plane, which stores and holds it for the chat (core/blobstream.go), and passes its
// answer back.
func (a *Agent) putBlob(w http.ResponseWriter, r *http.Request, threadID, consult string) {
	if r.ContentLength < 0 {
		http.Error(w, "Content-Length is required", http.StatusLengthRequired)
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), "PUT", a.blobURL(threadID, consult, "", url.Values{"name": {r.URL.Query().Get("name")}}), r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	req.ContentLength = r.ContentLength
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Authorization", "Bearer "+a.token())
	a.relayStream(w, req)
}

// videoBlob streams one of the project's delivered videos' files to the runner (ctl GET
// /blob/{sha}), Range and all.
func (a *Agent) videoBlob(w http.ResponseWriter, r *http.Request, threadID, consult, sha string) {
	if !store.ValidBlobSHA(sha) {
		http.Error(w, "no such video file", http.StatusNotFound)
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), "GET", a.blobURL(threadID, consult, "/"+sha, url.Values{}), nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	for _, h := range []string{"Range", "If-Range"} {
		if v := r.Header.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}
	req.Header.Set("Authorization", "Bearer "+a.token())
	a.relayStream(w, req)
}

// relayStream sends req to the control plane and copies its answer back as it comes.
func (a *Agent) relayStream(w http.ResponseWriter, req *http.Request) {
	resp, err := a.client.Do(req)
	if err != nil {
		http.Error(w, "control plane unreachable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for _, h := range []string{"Content-Type", "Content-Range", "Accept-Ranges"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	if resp.ContentLength >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}
