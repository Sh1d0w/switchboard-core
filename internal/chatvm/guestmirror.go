package chatvm

import (
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"
)

// ContainerMirrorAddr is where the registry cache is for the VM's containers and what runs
// in them (k3s and k3d, kind, BuildKit): on the proxy's dummy address, which every container
// reaches and the containers' NO_PROXY lists (clientConfig). The guest agent serves it
// (containerMirror), as the compose tier's engine does.
const ContainerMirrorAddr = "198.18.0.1:31998"

// ContainerMirrorURL is ContainerMirrorAddr as the chats' SB_REGISTRY_MIRROR says it.
const ContainerMirrorURL = "http://" + ContainerMirrorAddr

// containerMirror is the cache's listener for containers. Unlike dockerd's (MirrorAddr, where
// a request without a registry's name is Docker Hub's: daemon.json's registry-mirrors), it
// needs the registry's name: ?ns=<registry> (containerd adds it for a mirror, k3s and kind
// included) or the path form /ns/<registry>/v2/… (BuildKit's mirrors, one per registry).
// Without it a tag of gcr.io/x would be resolved as Docker Hub's x. It passes each request on
// to the host's cache with ?ns=, over dial.
func containerMirror(dial func(ctx context.Context) (net.Conn, error)) http.Handler {
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host, pr.Out.Host = "http", "sb-cache", "sb-cache"
		},
		Transport: &http.Transport{
			DialContext:     func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) },
			MaxConnsPerHost: maxMirror / 2, // (the host takes maxMirror per VM: dockerd's own pulls keep the rest)
			IdleConnTimeout: 30 * time.Second,
		},
		ErrorLog: log.New(io.Discard, "", 0),
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			http.Error(w, "registry cache: "+err.Error(), http.StatusNotFound) // (the client goes to the registry itself)
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if methodOther(r) { // (the cache is read only: nothing else is passed on)
			http.NotFound(w, r)
			return
		}
		path, ns := r.URL.Path, r.URL.Query().Get("ns")
		if rest, ok := strings.CutPrefix(path, "/ns/"); ok {
			reg, p, _ := strings.Cut(rest, "/")
			if ns != "" && !sameNS(ns, reg) {
				http.NotFound(w, r)
				return
			}
			ns, path = reg, "/"+p
		}
		if path == "/v2/" || path == "/v2" {
			w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
			_, _ = io.WriteString(w, "{}")
			return
		}
		if !strings.HasPrefix(path, "/v2/") {
			http.NotFound(w, r)
			return
		}
		n, ok := normNS(ns)
		if ns == "" || !ok {
			http.Error(w, "the registry cache needs the registry's name here: ?ns=<registry>, or /ns/<registry>/v2/…", http.StatusNotFound)
			return
		}
		out := r.Clone(r.Context())
		out.URL.Path, out.URL.RawPath = path, ""
		out.URL.RawQuery = url.Values{"ns": {n}}.Encode()
		rp.ServeHTTP(w, out)
	})
}

func sameNS(a, b string) bool {
	x, ok1 := normNS(a)
	y, ok2 := normNS(b)
	return ok1 && ok2 && x == y
}
