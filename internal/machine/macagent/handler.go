package macagent

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/machine"
	"github.com/Sh1d0w/switchboard-core/internal/machine/link"
)

// rotatePath is the one machine route a helper can't call: its answer is the new token.
const rotatePath = "/machine/v1/token/rotate"

// handler answers the helper: its calls to the control plane go on with the machine's token, and
// what is this computer's to do (the token, the install) is done here. No answer holds the token.
func (a *Agent) handler() (http.Handler, error) {
	server, err := url.Parse(a.Up.URL())
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	// (Up sets the Authorization, whatever the helper sent)
	proxy := &httputil.ReverseProxy{
		Rewrite:       func(r *httputil.ProxyRequest) { r.SetURL(server) },
		Transport:     a.Up,
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			http.Error(w, err.Error(), http.StatusBadGateway)
		},
	}
	mux.HandleFunc("/machine/v1/", func(w http.ResponseWriter, r *http.Request) {
		if path.Clean(r.URL.Path) == rotatePath {
			http.Error(w, "this computer rotates the machine's token itself", http.StatusForbidden)
			return
		}
		proxy.ServeHTTP(w, r)
	})
	mux.HandleFunc("GET "+link.PathHello, func(w http.ResponseWriter, _ *http.Request) {
		answer(w, link.Hello{Build: core.Build, Server: a.Up.URL(), Host: a.host})
	})
	mux.HandleFunc("POST "+link.PathReload, func(w http.ResponseWriter, r *http.Request) {
		answer(w, link.Reloaded{Another: a.Up.Reload(r.Context())})
	})
	mux.HandleFunc("POST "+link.PathAccepted, func(w http.ResponseWriter, r *http.Request) {
		a.Up.Accepted(r.Context())
		failed(w, os.WriteFile(onlinePath(a.DataDir), nil, 0o600))
	})
	mux.HandleFunc("POST "+link.PathRotate, func(w http.ResponseWriter, r *http.Request) {
		var in link.Rotate
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&in); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		failed(w, a.Up.Rotate(r.Context(), in.Boot))
	})
	// (not under the request's context: each goes on when the helper they replace or remove ends)
	mux.HandleFunc("POST "+link.PathUpdate, func(w http.ResponseWriter, _ *http.Request) { failed(w, a.update(a.ctx)) })
	mux.HandleFunc("POST "+link.PathRemoved, func(w http.ResponseWriter, r *http.Request) {
		// (the helper's word alone doesn't uninstall anything here)
		if resp, err := probe(r.Context(), a.Up); err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		} else if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get(core.MachineRemovedHeader) != "1" {
			http.Error(w, "the control plane didn't remove this machine", http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		a.cancel(machine.ErrRemoved)
	})
	return mux, nil
}

func answer(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("link: %v", err)
	}
}

// failed answers with err, if there is one (http.StatusOK otherwise).
func failed(w http.ResponseWriter, err error) {
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}
