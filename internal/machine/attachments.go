package machine

import (
	"io"
	"net/http"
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
	req.Header.Set("Authorization", "Bearer "+a.Token)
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
