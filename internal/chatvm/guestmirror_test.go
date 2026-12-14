package chatvm

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// The containers' listener needs the registry's name (?ns= or /ns/<registry>/v2/…) and
// passes it on normalised; without it nothing reaches the host's cache.
func TestContainerMirrorNS(t *testing.T) {
	var mu sync.Mutex
	var got []string
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.URL.RequestURI())
		mu.Unlock()
		_, _ = io.WriteString(w, "from the host")
	}))
	t.Cleanup(host.Close)
	h := containerMirror(func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", host.Listener.Addr().String())
	})
	ask := func(path string) (int, string) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		return rec.Code, rec.Body.String()
	}
	d := digestOf("x")
	for path, want := range map[string]string{
		"/v2/lib/x/manifests/latest?ns=GCR.io:443":          "/v2/lib/x/manifests/latest?ns=gcr.io",
		"/v2/lib/x/blobs/" + d + "?ns=index.docker.io":      "/v2/lib/x/blobs/" + d + "?ns=docker.io",
		"/ns/ghcr.io/v2/lib/x/blobs/" + d:                   "/v2/lib/x/blobs/" + d + "?ns=ghcr.io",
		"/ns/quay.io/v2/lib/x/manifests/1.0?ns=quay.io:443": "/v2/lib/x/manifests/1.0?ns=quay.io",
	} {
		mu.Lock()
		got = nil
		mu.Unlock()
		if code, body := ask(path); code != 200 || body != "from the host" {
			t.Errorf("%s: %d %q", path, code, body)
		}
		mu.Lock()
		if len(got) != 1 || got[0] != want {
			t.Errorf("%s: the host was asked %q", path, got)
		}
		mu.Unlock()
	}
	mu.Lock()
	got = nil
	mu.Unlock()
	for _, path := range []string{"/v2/lib/x/manifests/latest", "/v2/lib/x/blobs/" + d, "/ns/ghcr.io/v2/lib/x/manifests/latest?ns=quay.io",
		"/v2/lib/x/manifests/latest?ns=../x", "/ns/a%2Fb/v2/lib/x/manifests/latest", "/ns//v2/lib/x/manifests/latest"} {
		if code, _ := ask(path); code != 404 {
			t.Errorf("%s: %d", path, code)
		}
	}
	post := httptest.NewRecorder()
	h.ServeHTTP(post, httptest.NewRequest("POST", "/v2/lib/x/blobs/uploads/?ns=gcr.io", strings.NewReader("x")))
	if post.Code != 404 {
		t.Errorf("a POST: %d", post.Code)
	}
	if code, body := ask("/ns/docker.io/v2/"); code != 200 || body != "{}" {
		t.Errorf("ping: %d %q", code, body)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 0 {
		t.Fatalf("the host was asked %q", got)
	}
}

// The docker shim sets the chat's Docker configuration again when it lacks any part of
// clientConfig it looks for: one set by an older Switchboard (without the cache's address
// in NO_PROXY) is set again.
func TestDockerShimMarks(t *testing.T) {
	const older = `{"proxies": {"default": {"httpProxy": "http://198.18.0.1:3128", "httpsProxy": "http://198.18.0.1:3128", "noProxy": "localhost,127.0.0.1,127.0.0.0/8,::1"}}, "cliPluginsExtraDirs": ["/sb/docker/cli/plugins"]}`
	stale := false
	for _, mark := range configMarks {
		if !strings.Contains(clientConfig, mark) {
			t.Errorf("%q isn't in clientConfig", mark)
		}
		if !strings.Contains(dockerShim, "grep -qsF '"+mark+"'") {
			t.Errorf("the shim doesn't look for %q", mark)
		}
		stale = stale || !strings.Contains(older, mark)
	}
	if !stale {
		t.Fatal("an older configuration isn't set again")
	}
	if strings.Contains("http://198.18.0.1:3128", configMarks[len(configMarks)-1]) {
		t.Fatal("the cache's mark matches the proxy's address")
	}
}

// /sb/docker/registry's files point every runtime at the containers' listener.
func TestRegistryConfigs(t *testing.T) {
	m, err := New(Config{Dir: t.TempDir(), Program: "/bin/true", Units: nopUnits{}})
	if err != nil {
		t.Fatal(err)
	}
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(m.PubDir(), "registry", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if y := read("registries.yaml"); !strings.Contains(y, "mirrors:\n  \"*\":\n    endpoint:\n      - \"http://198.18.0.1:31998\"\n") {
		t.Errorf("registries.yaml:\n%s", y)
	}
	if h := read("hosts.toml"); !strings.Contains(h, "[host.\"http://198.18.0.1:31998\"]\n  capabilities = [\"pull\", \"resolve\"]\n") {
		t.Errorf("hosts.toml:\n%s", h)
	}
	bk := read("buildkitd.toml")
	for _, r := range buildkitRegistries {
		if !strings.Contains(bk, "[registry.\""+r+"\"]\n  mirrors = [\"198.18.0.1:31998\"]\n") {
			t.Errorf("buildkitd.toml lacks %s:\n%s", r, bk)
		}
	}
	// A mirror with a path never: BuildKit puts it after /v2 (/v2/ns/docker.io/<name>), which
	// the cache takes for a repository of that name (the e2e's first buildx build: not found).
	if strings.Contains(bk, "31998/") {
		t.Errorf("buildkitd.toml: a mirror with a path:\n%s", bk)
	}
	if !strings.Contains(bk, "[registry.\"198.18.0.1:31998\"]\n  http = true\n") {
		t.Errorf("buildkitd.toml: the cache isn't plain HTTP:\n%s", bk)
	}
	if r := read("README.md"); !strings.Contains(r, "--registry-config /sb/docker/registry/registries.yaml") || !strings.Contains(r, "SB_REGISTRY_MIRROR") {
		t.Errorf("README.md:\n%s", r)
	}
	// What the e2e measured: k3d's kubeconfig says 0.0.0.0 (refused by the chat's proxy) without
	// --api-port; k3d's nodes and buildx's builder get no proxy, kind gets the shell's
	// 127.0.0.1:3128 (nothing inside the VM): each command gives the VM's proxy.
	r := read("README.md")
	for _, want := range []string{"--api-port 127.0.0.1:", "-e HTTPS_PROXY=http://198.18.0.1:3128@server:0",
		"HTTPS_PROXY=http://198.18.0.1:3128 NO_PROXY=198.18.0.1", "--driver-opt env.https_proxy=http://198.18.0.1:3128",
		"mirrors = [\"198.18.0.1:31998\"]"} {
		if !strings.Contains(r, want) {
			t.Errorf("README.md lacks %q:\n%s", want, r)
		}
	}
	if strings.Contains(r, "31998/ns/registry.example.com") {
		t.Errorf("README.md: a BuildKit mirror with a path:\n%s", r)
	}
	if ContainerMirrorURL != "http://198.18.0.1:31998" {
		t.Fatal(ContainerMirrorURL)
	}
}
