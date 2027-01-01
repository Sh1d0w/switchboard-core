package chatvm

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
)

// An engine in a container can't give a container more than it has itself, so `--privileged` fails
// somewhere in its start with an error that explains nothing. The guard, an authorization plugin of
// its Docker, says so instead. It is no wall: what keeps the engine in is its own container.

const (
	guardName = "sb-guard"
	guardDir  = "/run/docker/plugins" // (where Docker looks for plugins)
	guardSays = "--privileged containers don't run on a Mac (this includes k3d and kind): a chat's Docker there is a container itself. Run the container without it, or the chat on a Linux machine"
)

// serveGuard serves the plugin (before dockerd starts: it asks for it then).
func serveGuard() error {
	if err := os.MkdirAll(guardDir, 0o755); err != nil {
		return err
	}
	ln, err := net.Listen("unix", filepath.Join(guardDir, guardName+".sock"))
	if err != nil {
		return err
	}
	go func() { _ = http.Serve(ln, guard()) }()
	return nil
}

func guard() http.Handler {
	answer := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/vnd.docker.plugins.v1+json")
		_ = json.NewEncoder(w).Encode(v)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /Plugin.Activate", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, map[string][]string{"Implements": {"authz"}})
	})
	mux.HandleFunc("POST /AuthZPlugin.AuthZRes", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, map[string]bool{"Allow": true})
	})
	mux.HandleFunc("POST /AuthZPlugin.AuthZReq", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			RequestMethod, RequestURI string
			RequestBody               []byte
		}
		err := json.NewDecoder(r.Body).Decode(&q)
		switch {
		case err != nil:
			answer(w, map[string]any{"Allow": false, "Err": err.Error()})
		case asksPrivileged(q.RequestMethod, q.RequestURI, q.RequestBody):
			answer(w, map[string]any{"Allow": false, "Msg": guardSays})
		default:
			answer(w, map[string]bool{"Allow": true})
		}
	})
	return mux
}

var createPath = regexp.MustCompile(`^(/v[0-9.]+)?/containers/create$`)

func asksPrivileged(method, uri string, body []byte) bool {
	u, err := url.ParseRequestURI(uri)
	if err != nil || method != http.MethodPost || !createPath.MatchString(u.Path) {
		return false
	}
	var c struct{ HostConfig struct{ Privileged bool } }
	err = json.Unmarshal(body, &c)
	var typeErr *json.UnmarshalTypeError // (Docker itself refuses what isn't right)
	return (err == nil || errors.As(err, &typeErr)) && c.HostConfig.Privileged
}
