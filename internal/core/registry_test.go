package core

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

type regClient struct {
	t    *testing.T
	base string
	pass string
}

func (c regClient) do(method, path string, body []byte, hdr ...string) *http.Response {
	c.t.Helper()
	req, _ := http.NewRequest(method, c.base+path, bytes.NewReader(body))
	if c.pass != "" {
		req.SetBasicAuth("sb", c.pass)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	return res
}

// push uploads a blob the way Docker does: start, one chunk, then finish with the digest.
func (c regClient) push(name string, blob []byte) string {
	c.t.Helper()
	res := c.do("POST", "/v2/"+name+"/blobs/uploads/", nil)
	res.Body.Close()
	if res.StatusCode != 202 {
		c.t.Fatalf("start upload: %d", res.StatusCode)
	}
	loc := res.Header.Get("Location")
	res = c.do("PATCH", loc, blob)
	res.Body.Close()
	if res.StatusCode != 202 {
		c.t.Fatalf("patch: %d", res.StatusCode)
	}
	d := sha(blob)
	res = c.do("PUT", res.Header.Get("Location")+"?digest="+d, nil)
	res.Body.Close()
	if res.StatusCode != 201 {
		c.t.Fatalf("finish upload: %d", res.StatusCode)
	}
	return d
}

func manifestFor(config string, layers ...string) []byte {
	m := map[string]any{"schemaVersion": 2, "mediaType": "application/vnd.oci.image.manifest.v1+json",
		"config": map[string]any{"mediaType": "application/vnd.oci.image.config.v1+json", "digest": config, "size": 1}}
	var ls []map[string]any
	for _, l := range layers {
		ls = append(ls, map[string]any{"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip", "digest": l, "size": 1})
	}
	m["layers"] = ls
	b, _ := json.Marshal(m)
	return b
}

const ociManifest = "application/vnd.oci.image.manifest.v1+json"

// The control plane pushes through the password-protected write side; a machine reads only
// through the read side, only the repositories it may, and only blobs that belong to them.
func TestRegistryPushPullAndIsolation(t *testing.T) {
	reg := NewRegistry(t.TempDir())
	w := httptest.NewServer(reg.Handler(true, nil, "secret"))
	defer w.Close()
	may := func(name string) bool { return name == "sb/base" || name == "sb/p-pj_mine" }
	r := httptest.NewServer(reg.Handler(false, may, ""))
	defer r.Close()
	push := regClient{t, w.URL, "secret"}

	if res := (regClient{t, w.URL, ""}).do("GET", "/v2/", nil); res.StatusCode != 401 || !strings.Contains(res.Header.Get("WWW-Authenticate"), "Basic") {
		t.Fatalf("the write side answered without its password: %d", res.StatusCode)
	}
	if res := (regClient{t, w.URL, "nope"}).do("POST", "/v2/sb/base/blobs/uploads/", nil); res.StatusCode != 401 {
		t.Fatalf("a wrong password could push: %d", res.StatusCode)
	}

	layer, config := []byte("base layer"), []byte(`{"rootfs":"base"}`)
	ld, cd := push.push("sb/base", layer), push.push("sb/base", config)
	man := manifestFor(cd, ld)
	res := push.do("PUT", "/v2/sb/base/manifests/abc123", man, "Content-Type", ociManifest)
	res.Body.Close()
	if res.StatusCode != 201 || res.Header.Get("Docker-Content-Digest") != sha(man) {
		t.Fatalf("manifest push: %d %s", res.StatusCode, res.Header.Get("Docker-Content-Digest"))
	}
	if !reg.HasManifest("sb/base", sha(man)) || reg.TagDigest("sb/base", "abc123") != sha(man) {
		t.Fatal("the manifest isn't recorded")
	}
	// a project image on top: the base layer is mounted from sb/base, not uploaded again
	res = push.do("POST", "/v2/sb/p-pj_mine/blobs/uploads/?mount="+ld+"&from=sb/base", nil)
	res.Body.Close()
	if res.StatusCode != 201 {
		t.Fatalf("cross-repository mount: %d", res.StatusCode)
	}
	pl, pc := push.push("sb/p-pj_mine", []byte("project layer")), push.push("sb/p-pj_mine", []byte(`{"rootfs":"p"}`))
	pman := manifestFor(pc, ld, pl)
	res = push.do("PUT", "/v2/sb/p-pj_mine/manifests/"+sha(pman), pman, "Content-Type", ociManifest)
	res.Body.Close()
	if res.StatusCode != 201 {
		t.Fatalf("manifest by digest: %d", res.StatusCode)
	}
	// a manifest naming a blob the repository doesn't have is refused
	res = push.do("PUT", "/v2/sb/p-pj_other/manifests/x", manifestFor(cd, ld), "Content-Type", ociManifest)
	res.Body.Close()
	if res.StatusCode != 400 {
		t.Fatalf("a manifest with blobs from elsewhere was taken: %d", res.StatusCode)
	}
	// a wrong digest is refused
	res = push.do("POST", "/v2/sb/base/blobs/uploads/?digest="+sha([]byte("other")), []byte("not it"))
	res.Body.Close()
	if res.StatusCode != 400 {
		t.Fatalf("an upload with a wrong digest was taken: %d", res.StatusCode)
	}

	read := regClient{t, r.URL, ""}
	res = read.do("GET", "/v2/sb/p-pj_mine/manifests/"+sha(pman), nil)
	got, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !bytes.Equal(got, pman) || res.Header.Get("Content-Type") != ociManifest {
		t.Fatalf("manifest pull: %d %q", res.StatusCode, res.Header.Get("Content-Type"))
	}
	for _, d := range []string{ld, pl, pc} {
		if res := read.do("GET", "/v2/sb/p-pj_mine/blobs/"+d, nil); res.StatusCode != 200 {
			t.Fatalf("blob %s: %d", d, res.StatusCode)
		}
	}
	if res := read.do("HEAD", "/v2/sb/base/manifests/abc123", nil); res.StatusCode != 200 || res.Header.Get("Docker-Content-Digest") != sha(man) {
		t.Fatalf("HEAD by tag: %d", res.StatusCode)
	}
	// a blob of another repository isn't served under this one
	if res := read.do("GET", "/v2/sb/base/blobs/"+pl, nil); res.StatusCode != 404 {
		t.Fatalf("a project's layer was served under sb/base: %d", res.StatusCode)
	}
	if res := read.do("GET", "/v2/sb/p-pj_other/manifests/"+sha(pman), nil); res.StatusCode != 403 {
		t.Fatalf("another project's repository was readable: %d", res.StatusCode)
	}
	if res := read.do("POST", "/v2/sb/base/blobs/uploads/", nil); res.StatusCode != 405 {
		t.Fatalf("the read side took a push: %d", res.StatusCode)
	}
	if res := read.do("GET", "/v2/sb/../etc/manifests/x", nil); res.StatusCode != 404 {
		t.Fatalf("a bad name: %d", res.StatusCode)
	}
}

// The GC keeps the images it's told to and what they name, and removes the rest once it's
// old enough (a push under way is never collected).
func TestRegistryGC(t *testing.T) {
	dir := t.TempDir()
	reg := NewRegistry(dir)
	w := httptest.NewServer(reg.Handler(true, nil, "pw"))
	defer w.Close()
	push := regClient{t, w.URL, "pw"}
	image := func(name, tag string, content ...string) string {
		var ds []string
		for _, c := range content {
			ds = append(ds, push.push(name, []byte(c)))
		}
		m := manifestFor(ds[0], ds[1:]...)
		res := push.do("PUT", "/v2/"+name+"/manifests/"+tag, m, "Content-Type", ociManifest)
		res.Body.Close()
		return sha(m)
	}
	oldImg := image("sb/p-pj_a", "one", "cfg1", "shared", "old only")
	newImg := image("sb/p-pj_a", "two", "cfg2", "shared", "new only")
	gone := image("sb/p-pj_deleted", "x", "cfg3", "deleted only")

	// everything is fresh: nothing goes, whatever is kept
	if freed, _ := reg.GC(map[string][]string{"sb/p-pj_a": {newImg}}); freed != 0 || !reg.HasManifest("sb/p-pj_a", oldImg) {
		t.Fatalf("a fresh push was collected (%d bytes)", freed)
	}
	// an hour later
	past := time.Now().Add(-2 * regGrace)
	_ = filepath.Walk(dir, func(p string, _ os.FileInfo, err error) error {
		if err == nil {
			_ = os.Chtimes(p, past, past)
		}
		return nil
	})
	freed, err := reg.GC(map[string][]string{"sb/p-pj_a": {newImg}})
	if err != nil {
		t.Fatal(err)
	}
	if !reg.HasManifest("sb/p-pj_a", newImg) || reg.TagDigest("sb/p-pj_a", "two") != newImg {
		t.Fatal("the kept image went")
	}
	if reg.HasManifest("sb/p-pj_a", oldImg) || reg.TagDigest("sb/p-pj_a", "one") != "" {
		t.Fatal("the older image stayed")
	}
	if _, err := os.Stat(filepath.Join(dir, "repos", "sb", "p-pj_deleted")); err == nil || reg.HasManifest("sb/p-pj_deleted", gone) {
		t.Fatal("a repository nothing keeps stayed")
	}
	for _, c := range []string{"cfg2", "shared", "new only"} {
		if _, err := os.Stat(reg.blobPath(sha([]byte(c)))); err != nil {
			t.Fatalf("a kept image's blob %q went", c)
		}
	}
	for _, c := range []string{"cfg1", "old only", "deleted only"} {
		if _, err := os.Stat(reg.blobPath(sha([]byte(c)))); err == nil {
			t.Fatalf("an unused blob %q stayed", c)
		}
	}
	if freed == 0 {
		t.Fatal("nothing reported freed")
	}
}
