package release

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// testRelease is a throwaway release: its files, signed with a throwaway key (only in memory and
// the test's temp dir, deleted with it).
type testRelease struct {
	version  string
	files    map[string][]byte // swbctl-linux-amd64, swbctl-linux-arm64, manifest.json, manifest.json.sig
	priv     ed25519.PrivateKey
	manifest *Manifest
}

func newKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return priv
}

// trust makes the test process trust priv's public key (and nothing else) for the test.
func trust(t *testing.T, privs ...ed25519.PrivateKey) {
	t.Helper()
	var pubs []ed25519.PublicKey
	for _, p := range privs {
		pubs = append(pubs, p.Public().(ed25519.PublicKey))
	}
	useKeys(t, pubs...)
}

// manifestJSON is what release.yml's jq writes (same keys, same nesting).
func manifestJSON(version string, assets map[string][]byte) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "{\n  \"version\": %q,\n  \"commit\": \"0123456789abcdef0123456789abcdef01234567\",\n  \"api\": 2,\n  \"api_min\": 1,\n  \"protocol\": 3,\n  \"setup_schema\": 1,\n  \"assets\": {\n", version)
	i := 0
	for _, name := range []string{"contract-fixtures.tar.gz", "swbctl-linux-amd64", "swbctl-linux-arm64"} {
		data, ok := assets[name]
		if !ok {
			continue
		}
		if i > 0 {
			b.WriteString(",\n")
		}
		i++
		sum := sha256.Sum256(data)
		fmt.Fprintf(&b, "    %q: {\n      \"sha256\": %q,\n      \"size\": %d\n    }", name, hex.EncodeToString(sum[:]), len(data))
	}
	b.WriteString("\n  }\n}\n")
	return []byte(b.String())
}

func makeRelease(t *testing.T, priv ed25519.PrivateKey, version string) *testRelease {
	t.Helper()
	files := map[string][]byte{
		"swbctl-linux-amd64":       []byte("#!/bin/sh\necho " + version + " # amd64\n"),
		"swbctl-linux-arm64":       []byte("#!/bin/sh\necho " + version + " # arm64\n"),
		"contract-fixtures.tar.gz": []byte("fixtures " + version),
	}
	mb := manifestJSON(version, files)
	files[ManifestName] = mb
	files[SignatureName] = []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(priv, mb)) + "\n")
	m, err := ParseManifest(mb)
	if err != nil {
		t.Fatal(err)
	}
	return &testRelease{version: version, files: files, priv: priv, manifest: m}
}

func writeRelease(t *testing.T, r *testRelease) string {
	t.Helper()
	dir := t.TempDir()
	for n, b := range r.files {
		if err := os.WriteFile(filepath.Join(dir, n), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestIsRelease(t *testing.T) {
	for v, want := range map[string]bool{
		"0.2.0": true, "0.2.0-rc.1": true, "1.0.0": true, "10.20.30-rc.12": true,
		"0.2.1-dev.5+g1a2b3c4": false, "0.2.0-rc.1.dev.3+g1a2b3c4": false, "0.2.1-dev.5+g1a2b3c4.dirty": false,
		"0.2.0+build": false, "dev": false, "": false, "0.1.0.r976.g1e276b0": false, "0.1.0.r976.g1e276b0.dirty": false,
		"v0.2.0": false, " 0.2.0": false, "0.2": false, "0.2.0/../x": false, "0.2.0-rc.1/x": false, "01.2.0": false,
		"0.2.0-dev": false,
	} {
		if got := IsRelease(v); got != want {
			t.Errorf("IsRelease(%q) = %v, want %v", v, got, want)
		}
	}
}

// The built-in key list holds only the placeholder: nothing is trusted, and everything that
// needs a key fails closed with ErrNoKeys.
func TestPlaceholderFailsClosed(t *testing.T) {
	if keyErr != nil {
		t.Fatalf("a built-in key doesn't parse: %v", keyErr)
	}
	for _, k := range releaseKeys {
		if k.status != "placeholder" && k.status != "current" && k.status != "next" && k.status != "retired" {
			t.Errorf("unknown key status %q", k.status)
		}
	}
	if testKey != "" {
		t.Fatal("this test binary was built with a test key")
	}
	if len(Keys()) > 0 {
		t.Skip("real release keys are built in: the placeholder is gone")
	}
	priv := newKey(t)
	r := makeRelease(t, priv, "0.2.0")
	if _, _, err := Verify(r.files[ManifestName], r.files[SignatureName]); !errors.Is(err, ErrNoKeys) {
		t.Errorf("verified with no key: %v", err)
	}
	if _, _, err := Sign(priv, r.files[ManifestName]); !errors.Is(err, ErrNoKeys) {
		t.Errorf("signed with no key: %v", err)
	}
	sum, size := sumOf(r.files["swbctl-linux-amd64"])
	if err := CheckUpdate("0.2.0", UpdatePolicy{}, sum, size, "0.2.0", "amd64", MarshalUpdateSig(r.files[ManifestName], r.files[SignatureName])); !errors.Is(err, ErrNoKeys) {
		t.Errorf("a release server installed with no key: %v", err)
	}
}

func TestKeyID(t *testing.T) {
	priv := newKey(t)
	pub := priv.Public().(ed25519.PublicKey)
	sum := sha256.Sum256(pub)
	if got := KeyID(pub); got != hex.EncodeToString(sum[:])[:16] || len(got) != 16 {
		t.Errorf("KeyID = %s", got)
	}
	trust(t, priv)
	if ks := Keys(); len(ks) != 1 || ks[0].ID != KeyID(pub) || ks[0].Status != "test" {
		t.Errorf("Keys() = %+v", ks)
	}
}

func TestSignAndVerify(t *testing.T) {
	cur, next, other := newKey(t), newKey(t), newKey(t)
	trust(t, cur, next)
	r := makeRelease(t, cur, "0.2.0")
	mb := r.files[ManifestName]

	line, k, err := Sign(cur, mb)
	if err != nil || k.ID != KeyID(cur.Public().(ed25519.PublicKey)) {
		t.Fatalf("Sign: %v %+v", err, k)
	}
	if sig, _ := base64.StdEncoding.DecodeString(line); len(sig) != 64 || strings.Contains(line, "\n") {
		t.Fatalf("the signature line is %q", line)
	}
	m, k2, err := Verify(mb, []byte(line+"\n"))
	if err != nil || m.Version != "0.2.0" || k2.ID != k.ID {
		t.Fatalf("Verify: %v %+v", err, m)
	}
	_ = next // (key statuses: TestKeyStatuses)
	// a key not trusted can't sign, and its signature doesn't verify
	if _, _, err := Sign(other, mb); err == nil || !strings.Contains(err.Error(), "isn't one this swbctl trusts") {
		t.Errorf("signed with an untrusted key: %v", err)
	}
	otherSig := base64.StdEncoding.EncodeToString(ed25519.Sign(other, mb))
	if _, _, err := Verify(mb, []byte(otherSig)); err == nil {
		t.Error("verified another key's signature")
	}
	// one byte changed anywhere in the manifest: refused
	changed := []byte(strings.Replace(string(mb), `"api": 2`, `"api": 3`, 1))
	if _, _, err := Verify(changed, []byte(line)); err == nil {
		t.Error("verified a changed manifest")
	}
	for _, bad := range []string{"", "not base64!", base64.StdEncoding.EncodeToString([]byte("short"))} {
		if _, _, err := Verify(mb, []byte(bad)); err == nil {
			t.Errorf("verified the signature %q", bad)
		}
	}
	// Sign refuses something that isn't a manifest
	if _, _, err := Sign(cur, []byte(`{"version":"dev"}`)); err == nil {
		t.Error("signed a non-manifest")
	}
}

func TestParseManifest(t *testing.T) {
	good := manifestJSON("0.2.0-rc.1", map[string][]byte{"swbctl-linux-amd64": []byte("x")})
	m, err := ParseManifest(good)
	if err != nil || m.API != 2 || m.APIMin != 1 || m.Protocol != 3 || m.SetupSchema != 1 {
		t.Fatalf("%v %+v", err, m)
	}
	if a, err := m.Binary("amd64"); err != nil || a.Size != 1 {
		t.Errorf("Binary: %v %+v", err, a)
	}
	if _, err := m.Binary("arm64"); err == nil {
		t.Error("found an arm64 binary")
	}
	for name, s := range map[string]string{
		"dev version":  `{"version":"0.2.1-dev.1+gabc","assets":{"a":{"sha256":"` + strings.Repeat("a", 64) + `","size":1}}}`,
		"no assets":    `{"version":"0.2.0","assets":{}}`,
		"bad hash":     `{"version":"0.2.0","assets":{"a":{"sha256":"xyz","size":1}}}`,
		"zero size":    `{"version":"0.2.0","assets":{"a":{"sha256":"` + strings.Repeat("a", 64) + `","size":0}}}`,
		"path in name": `{"version":"0.2.0","assets":{"../a":{"sha256":"` + strings.Repeat("a", 64) + `","size":1}}}`,
		"not json":     `version: 0.2.0`,
	} {
		if _, err := ParseManifest([]byte(s)); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
	// unknown fields are additive: ignored
	if _, err := ParseManifest([]byte(`{"version":"0.2.0","new":true,"assets":{"a":{"sha256":"` + strings.Repeat("a", 64) + `","size":1,"x":2}}}`)); err != nil {
		t.Errorf("an unknown field: %v", err)
	}
}

func TestParsePrivateKey(t *testing.T) {
	priv := newKey(t)
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	pemKey := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	for name, in := range map[string][]byte{
		"pem":       pemKey,
		"pem, crlf": []byte(strings.ReplaceAll(string(pemKey), "\n", "\r\n")),
		"seed":      []byte(base64.StdEncoding.EncodeToString(priv.Seed()) + "\n"),
		"64 bytes":  []byte(base64.StdEncoding.EncodeToString(priv)),
	} {
		got, err := ParsePrivateKey(in)
		if err != nil || !got.Equal(priv) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// a wrong key never shows in the error
	wrongPub := append(append([]byte{}, priv.Seed()...), newKey(t).Public().(ed25519.PublicKey)...)
	_, rsaLike, _ := ed25519.GenerateKey(rand.Reader)
	for name, in := range map[string][]byte{
		"public half not the seed's": []byte(base64.StdEncoding.EncodeToString(wrongPub)),
		"16 bytes":                   []byte(base64.StdEncoding.EncodeToString(priv.Seed()[:16])),
		"garbage pem":                []byte("-----BEGIN PRIVATE KEY-----\n" + base64.StdEncoding.EncodeToString(priv.Seed()) + "\n-----END PRIVATE KEY-----\n"),
		"other pem type":             pem.EncodeToMemory(&pem.Block{Type: "OPENSSH PRIVATE KEY", Bytes: rsaLike}),
		"text":                       []byte("hunter2 " + base64.StdEncoding.EncodeToString(priv.Seed())),
	} {
		_, err := ParsePrivateKey(in)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		for _, secret := range []string{base64.StdEncoding.EncodeToString(priv.Seed()), base64.StdEncoding.EncodeToString(priv.Seed()[:16]), "hunter2", string(in)} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("%s: the error quotes the key: %v", name, err)
			}
		}
	}
}

func sumOf(b []byte) (string, int64) {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:]), int64(len(b))
}

func TestCheckUpdate(t *testing.T) {
	priv := newKey(t)
	trust(t, priv)
	r := makeRelease(t, priv, "0.2.0")
	sum, size := sumOf(r.files["swbctl-linux-amd64"])
	sig := MarshalUpdateSig(r.files[ManifestName], r.files[SignatureName])

	// only an explicit development build whose owner opted in takes any upload, with or without
	// a signature (review S1)
	optIn := UpdatePolicy{AllowUnsigned: true}
	for _, dev := range []string{"dev", "0.2.1-dev.3+gabcdef0", "0.2.0-rc.1.dev.1+gabcdef0", "0.2.1-dev.3+gabcdef0.dirty"} {
		if err := CheckUpdate(dev, optIn, sum, size, "9.9.9", "amd64", nil); err != nil {
			t.Errorf("%s: %v", dev, err)
		}
		// without the opt-in, a development build is as strict as a release
		if err := CheckUpdate(dev, UpdatePolicy{}, sum, size, "9.9.9", "amd64", nil); err == nil || !strings.Contains(err.Error(), "-allow-unsigned-updates") {
			t.Errorf("%s without the opt-in: %v", dev, err)
		}
	}
	// (review M4) every other stamp needs a signature, opt-in or not: no fail-open on an unknown
	// shape, and a release build ignores the flag
	for _, other := range []string{"0.2.0", "0.2.0-rc.1", "0.2.0+local", "0.2.0-rc.r5", "0.1.0.r976.g1e276b0", "garbage", "", "0.2.0-DEV"} {
		for _, p := range []UpdatePolicy{{}, optIn} {
			if err := CheckUpdate(other, p, sum, size, "0.2.0", "amd64", nil); err == nil {
				t.Errorf("%q took an unsigned upload (%+v)", other, p)
			}
		}
	}
	// a development build without the opt-in takes a signed release newer than itself
	if err := CheckUpdate("0.1.9-dev.3+gabcdef0", UpdatePolicy{}, sum, size, "0.2.0", "amd64", sig); err != nil {
		t.Errorf("a signed release to a development server: %v", err)
	}
	ok := func(name string, build, version, arch string, sum string, sig []byte, want string) {
		t.Helper()
		err := CheckUpdate(build, UpdatePolicy{}, sum, size, version, arch, sig)
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v (want %q)", name, err, want)
		}
	}
	ok("signed", "0.1.9", "0.2.0", "amd64", sum, sig, "")
	ok("the same version again", "0.2.0", "0.2.0", "amd64", sum, sig, "")
	ok("from an rc server", "0.2.0-rc.1", "0.2.0", "amd64", sum, sig, "")
	ok("from a stamp of another shape", "0.1.9+local", "0.2.0", "amd64", sum, sig, "")
	// (review S4) a pre-release goes to a release server only when asked for explicitly
	rc := makeRelease(t, priv, "0.2.0-rc.1")
	rcSig := MarshalUpdateSig(rc.files[ManifestName], rc.files[SignatureName])
	rcSum, rcSize := sumOf(rc.files["swbctl-linux-amd64"])
	pre := func(name, build string, p UpdatePolicy, want string) {
		t.Helper()
		err := CheckUpdate(build, p, rcSum, rcSize, "0.2.0-rc.1", "amd64", rcSig)
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v (want %q)", name, err, want)
		}
		if want != "" {
			var ue *UpdateError
			if !errors.As(err, &ue) || ue.Code != CodePrerelease {
				t.Errorf("%s: code %v", name, err)
			}
		}
	}
	pre("an rc to a release server", "0.1.9", UpdatePolicy{}, "is a pre-release")
	pre("an rc to a release server, asked for", "0.1.9", UpdatePolicy{Prerelease: true}, "")
	pre("an rc to an rc server", "0.2.0-rc.0", UpdatePolicy{}, "")
	pre("an rc to a development server without the opt-in", "0.1.9-dev.2+gabcdef0", UpdatePolicy{}, "")
	pre("an rc to a server from before the split", "0.1.0.r976.g1e276b0", UpdatePolicy{}, "is a pre-release")
	// (review M1) never older than the server: a rollback could bring back a revoked key
	ok("to an older version", "0.3.0", "0.2.0", "amd64", sum, sig, "older than this server")
	ok("below a later pre-release", "0.2.1-rc.1", "0.2.0", "amd64", sum, sig, "older than this server")
	ok("a server that can't be ordered", "garbage", "0.2.0", "amd64", sum, sig, "can't be ordered")
	ok("unsigned", "0.1.9", "0.2.0", "amd64", sum, nil, "installs only a signed release")
	ok("another version asked", "0.1.9", "0.2.1", "amd64", sum, sig, "is release 0.2.0, not 0.2.1")
	ok("another CPU's entry", "0.1.9", "0.2.0", "arm64", sum, sig, "isn't release 0.2.0's for linux/arm64")
	ok("garbage", "0.1.9", "0.2.0", "amd64", sum, []byte("{}"), "isn't a release's manifest")
	other := makeRelease(t, newKey(t), "0.2.0")
	ok("another key", "0.1.9", "0.2.0", "amd64", sum, MarshalUpdateSig(other.files[ManifestName], other.files[SignatureName]), "doesn't verify")
	evil, _ := sumOf([]byte("#!/bin/sh\necho 0.2.0 # evil\n"))
	ok("another binary", "0.1.9", "0.2.0", "amd64", evil, sig, "isn't release 0.2.0's")
}

// Review M3: a machine follows its control plane, but only to a signed release unless it is a
// development build itself; review S6: never to one older than itself.
func TestCheckFollow(t *testing.T) {
	priv := newKey(t)
	trust(t, priv)
	r := makeRelease(t, priv, "0.2.0")
	sum, size := sumOf(r.files["swbctl-linux-amd64"])
	sig := MarshalUpdateSig(r.files[ManifestName], r.files[SignatureName])
	if v, err := CheckFollow("0.1.9", sum, size, "amd64", sig); err != nil || v != "0.2.0" {
		t.Errorf("a release machine following its control plane to 0.2.0: %q %v", v, err)
	}
	if v, err := CheckFollow("0.1.0.r976.g1e276b0", sum, size, "amd64", sig); err != nil || v != "0.2.0" {
		t.Errorf("a machine from before the split following its control plane to 0.2.0: %q %v", v, err)
	}
	// (review S6) never back below itself: an older release may trust a key revoked since
	for _, newer := range []string{"0.3.0", "0.2.1-rc.1", "0.2.0-rc.1+x"} {
		if v, err := CheckFollow(newer, sum, size, "amd64", sig); newer != "0.2.0-rc.1+x" && (err == nil || !errors.Is(err, ErrFollowDowngrade)) {
			t.Errorf("a %s machine followed its control plane back to 0.2.0: %q %v", newer, v, err)
		} else if newer == "0.2.0-rc.1+x" && err != nil {
			t.Errorf("an rc machine following to its release: %v", err)
		}
	}
	if _, err := CheckFollow("nightly", sum, size, "amd64", sig); err == nil || !strings.Contains(err.Error(), "can't be ordered") {
		t.Errorf("a machine whose version can't be ordered: %v", err)
	}
	if _, err := CheckFollow("0.3.0", sum, size, "amd64", nil); err == nil || !strings.Contains(err.Error(), "serves no signature") {
		t.Errorf("unsigned: %v", err)
	}
	evil, _ := sumOf([]byte("evil"))
	if _, err := CheckFollow("0.3.0", evil, size, "amd64", sig); err == nil {
		t.Error("another binary")
	}
	if _, err := CheckFollow("0.3.0+local", sum, size, "amd64", nil); err == nil {
		t.Error("a stamp of another shape took an unsigned binary")
	}
	if v, err := CheckFollow("0.3.1-dev.2+gabcdef0", evil, 1, "amd64", nil); err != nil || v != "" {
		t.Errorf("a development machine: %v", err)
	}
}

func TestUpdateSigRoundTrip(t *testing.T) {
	m, s := []byte("{\"version\": \"0.2.0\"}\n  "), []byte("c2ln\n")
	gm, gs, err := UnmarshalUpdateSig(MarshalUpdateSig(m, s))
	if err != nil || string(gm) != string(m) || string(gs) != "c2ln" {
		t.Errorf("%q %q %v", gm, gs, err)
	}
}

func TestInstall(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "new"), filepath.Join(dir, "bin", "swbctl")
	os.MkdirAll(filepath.Dir(dst), 0o755)
	put := func(b string) (string, int64) {
		os.WriteFile(src, []byte(b), 0o600)
		s := sha256.Sum256([]byte(b))
		return hex.EncodeToString(s[:]), int64(len(b))
	}
	sum, size := put("new")
	if err := Install(src, dst, sum, size, []byte("sig-new"), nil); err != nil { // nothing there yet: no .old
		t.Fatal(err)
	}
	if _, err := os.Stat(dst + ".old"); !os.IsNotExist(err) {
		t.Errorf(".old without a previous file: %v", err)
	}
	sum, size = put("newer")
	var probed string
	if err := Install(src, dst, sum, size, nil, func(p string) error { b, _ := os.ReadFile(p); probed = string(b); return nil }); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "newer" || probed != "newer" {
		t.Errorf("installed %q, probed %q", b, probed)
	}
	if b, _ := os.ReadFile(dst + ".old"); string(b) != "new" {
		t.Errorf(".old is %q", b)
	}
	if b, _ := os.ReadFile(dst + ".old.sig"); string(b) != "sig-new" {
		t.Errorf(".old.sig is %q", b)
	}
	if _, err := os.Stat(dst + ".sig"); !os.IsNotExist(err) {
		t.Error("a stale swbctl.sig beside an unsigned build")
	}
	if fi, _ := os.Stat(dst); fi.Mode().Perm() != 0o755 {
		t.Errorf("mode %v", fi.Mode())
	}
	// the bytes installed are the checked ones: a file that changed since is refused
	sum, size = put("checked")
	os.WriteFile(src, []byte("swapped"), 0o600)
	if err := Install(src, dst, sum, size, nil, nil); err == nil {
		t.Error("installed a file that changed after its check")
	}
	// a probe that fails: nothing replaced
	sum, size = put("broken")
	if err := Install(src, dst, sum, size, nil, func(string) error { return errors.New("doesn't run") }); err == nil {
		t.Error("installed what failed its probe")
	}
	if b, _ := os.ReadFile(dst); string(b) != "newer" {
		t.Errorf("replaced by a refused file: %q", b)
	}
	ents, _ := os.ReadDir(filepath.Dir(dst))
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".new") {
			t.Errorf("left %s behind", e.Name())
		}
	}
	// the very build there already (a setup run again): only its signature is placed, and the
	// build before stays in .old
	sum, size = put("newer")
	if err := Install(src, dst, sum, size, []byte("sig-newer"), nil); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dst + ".old"); string(b) != "new" {
		t.Errorf("the same build installed again pushed the build before out of .old: %q", b)
	}
	if b, _ := os.ReadFile(dst + ".sig"); string(b) != "sig-newer" {
		t.Errorf("swbctl.sig %q", b)
	}
	if err := Install(src, dst, sum, size, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dst + ".sig"); !os.IsNotExist(err) {
		t.Error("a stale swbctl.sig left beside the same build")
	}
	// under the update's lock too
	unlock, err := lockUpdate(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err := Install(src, dst, sum, size, nil, nil); !errors.Is(err, ErrUpdateRunning) {
		t.Errorf("beside another update: %v", err)
	}
}

// fakeGitHub mimics GitHub's release layout: public download URLs (404 when private), the API
// (with a token), and the asset redirect to a storage host on another port.
type fakeGitHub struct {
	web, storage *httptest.Server
	private      atomic.Bool
	token        string
	releases     map[string]*testRelease // by version
	latest       string
	mu           sync.Mutex
	hits         map[string]int
	storageAuth  []string // Authorization headers the storage host saw
	apiAuth      []string // Authorization headers the web/API host saw
}

func newFakeGitHub(t *testing.T, token string, rels ...*testRelease) *fakeGitHub {
	f := &fakeGitHub{token: token, releases: map[string]*testRelease{}, hits: map[string]int{}}
	for _, r := range rels {
		f.releases[r.version] = r
		f.latest = r.version
	}
	f.storage = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.storageAuth = append(f.storageAuth, r.Header.Get("Authorization"))
		f.mu.Unlock()
		v, name, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/blob/"), "/")
		if rel := f.releases[v]; rel != nil && rel.files[name] != nil {
			w.Write(rel.files[name])
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(f.storage.Close)
	f.web = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.web.Close)
	return f
}

func (f *fakeGitHub) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.hits[r.URL.Path]++
	f.apiAuth = append(f.apiAuth, r.Header.Get("Authorization"))
	f.mu.Unlock()
	p := r.URL.Path
	const pub, api = "/" + Repo + "/releases/", "/api/repos/" + Repo + "/releases/"
	switch {
	case strings.HasPrefix(p, pub):
		if f.private.Load() || r.Header.Get("Authorization") != "" {
			http.NotFound(w, r) // (GitHub: a private repo's release is 404 without a session)
			return
		}
		rest := strings.TrimPrefix(p, pub)
		if name, ok := strings.CutPrefix(rest, "latest/download/"); ok {
			http.Redirect(w, r, pub+"download/v"+f.latest+"/"+name, http.StatusFound)
			return
		}
		tag, name, _ := strings.Cut(strings.TrimPrefix(rest, "download/"), "/")
		if rel := f.releases[strings.TrimPrefix(tag, "v")]; rel != nil && rel.files[name] != nil {
			w.Write(rel.files[name])
			return
		}
		http.NotFound(w, r)
	case strings.HasPrefix(p, api):
		if r.Header.Get("Authorization") != "Bearer "+f.token {
			http.NotFound(w, r) // (GitHub: a private repo is 404 without the right token)
			return
		}
		rest := strings.TrimPrefix(p, api)
		if a, ok := strings.CutPrefix(rest, "assets/"); ok {
			if r.Header.Get("Accept") != "application/octet-stream" {
				http.Error(w, "want octet-stream", 415)
				return
			}
			http.Redirect(w, r, f.storage.URL+"/blob/"+a, http.StatusFound)
			return
		}
		v := f.latest
		if t, ok := strings.CutPrefix(rest, "tags/v"); ok {
			v = t
		} else if rest != "latest" {
			http.NotFound(w, r)
			return
		}
		rel := f.releases[v]
		if rel == nil {
			http.NotFound(w, r)
			return
		}
		var as []string
		for name := range rel.files {
			as = append(as, fmt.Sprintf(`{"name":%q,"url":%q,"size":%d}`, name, f.web.URL+api+"assets/"+v+"/"+name, len(rel.files[name])))
		}
		fmt.Fprintf(w, `{"tag_name":"v%s","assets":[%s]}`, v, strings.Join(as, ","))
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeGitHub) source(t *testing.T, env map[string]string) *Source {
	t.Helper()
	env[TestURLEnv] = f.web.URL
	s, err := NewSource(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestFetchPublic(t *testing.T) {
	priv := newKey(t)
	trust(t, priv)
	old, cur := makeRelease(t, priv, "0.2.0"), makeRelease(t, priv, "0.3.0")
	gh := newFakeGitHub(t, "tok", old, cur)
	cache := t.TempDir()
	var progress []int64
	f := &Fetcher{Source: gh.source(t, map[string]string{}), Cache: cache, Progress: func(d, total int64) { progress = append(progress, d) }}

	r, err := f.Get(context.Background(), "latest", "arm64")
	if err != nil {
		t.Fatal(err)
	}
	if r.Version != "0.3.0" || r.From != "download" || r.Binary != filepath.Join(cache, "0.3.0", "linux-arm64", "swbctl") || r.Levels.API != 2 {
		t.Errorf("%+v", r)
	}
	if b, _ := os.ReadFile(r.Binary); string(b) != string(cur.files["swbctl-linux-arm64"]) {
		t.Errorf("the binary is %q", b)
	}
	if fi, _ := os.Stat(r.Binary); fi.Mode().Perm() != 0o755 {
		t.Errorf("mode %v", fi.Mode())
	}
	if len(progress) == 0 || progress[len(progress)-1] != r.Size {
		t.Errorf("progress %v", progress)
	}
	if p, ok := CachedBinary(cache, "0.3.0", "arm64"); !ok || p != r.Binary {
		t.Errorf("CachedBinary: %s %v", p, ok)
	}
	if _, ok := CachedBinary(cache, "0.3.0", "amd64"); ok {
		t.Error("CachedBinary found the other CPU's")
	}
	// the cache's swbctl.sig is the update upload
	us, _ := os.ReadFile(r.UpdateSig)
	if m, s, err := UnmarshalUpdateSig(us); err != nil || string(m) != string(cur.files[ManifestName]) || string(s)+"\n" != string(cur.files[SignatureName]) {
		t.Errorf("swbctl.sig: %v", err)
	}

	// a second fetch of that version: no network at all
	gh.web.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Errorf("asked %s", r.URL.Path); http.NotFound(w, r) })
	r2, err := f.Get(context.Background(), "0.3.0", "arm64")
	if err != nil || r2.From != "cache" {
		t.Fatalf("%v %+v", err, r2)
	}
	gh.web.Config.Handler = http.HandlerFunc(gh.serve)

	// a changed cached binary isn't used: it is downloaded again
	os.WriteFile(r.Binary, []byte("evil"), 0o755)
	if _, ok := CachedBinary(cache, "0.3.0", "arm64"); ok {
		t.Error("CachedBinary trusted a changed file")
	}
	r3, err := f.Get(context.Background(), "0.3.0", "arm64")
	if err != nil || r3.From != "download" {
		t.Fatalf("%v %+v", err, r3)
	}
	// a changed cached manifest: fetched again too
	os.WriteFile(r.Manifest, []byte(strings.Replace(string(cur.files[ManifestName]), "0.3.0", "0.3.0", 1)+" "), 0o644)
	if _, ok := CachedBinary(cache, "0.3.0", "arm64"); ok {
		t.Error("CachedBinary trusted a changed manifest")
	}
	if _, err := f.Get(context.Background(), "0.3.0", "arm64"); err != nil {
		t.Fatal(err)
	}
	if _, ok := CachedBinary(cache, "0.3.0", "arm64"); !ok {
		t.Error("the cache wasn't repaired")
	}
	// an older version by name
	if r, err := f.Get(context.Background(), "0.2.0", "amd64"); err != nil || r.Version != "0.2.0" {
		t.Errorf("%v %+v", err, r)
	}
	// bad inputs never reach a URL or a path
	for _, c := range [][2]string{{"0.3.0", "../x"}, {"0.3.0", "386"}, {"../0.3.0", "amd64"}, {"0.3.1-dev.1+gabc", "amd64"}} {
		if _, err := f.Get(context.Background(), c[0], c[1]); err == nil {
			t.Errorf("fetched %v", c)
		}
	}
	if _, err := f.Get(context.Background(), "9.9.9", "amd64"); err == nil {
		t.Error("fetched a release that doesn't exist")
	}
}

// While the repository is private: a 404 on the public URL, then the API with the token, whose
// asset redirect is followed without the token.
func TestFetchPrivate(t *testing.T) {
	priv := newKey(t)
	trust(t, priv)
	rel := makeRelease(t, priv, "0.2.0")
	gh := newFakeGitHub(t, "s3cret-token", rel)
	gh.private.Store(true)

	// (review L11) the test source reads no token at all, never the user's real ones
	f := &Fetcher{Source: gh.source(t, map[string]string{"GH_TOKEN": "s3cret-token", "SB_GITHUB_TOKEN": "s3cret-token"}), Cache: t.TempDir()}
	_, err := f.Get(context.Background(), "0.2.0", "amd64")
	if err == nil || !strings.Contains(err.Error(), "gets no token") {
		t.Fatalf("without a token: %v", err)
	}
	gh.mu.Lock()
	for _, a := range gh.apiAuth {
		if a != "" {
			t.Errorf("a token went to the test source: %q", a)
		}
	}
	gh.mu.Unlock()
	// the API path, with a token given in code (as the real source's would be)
	withToken := func(tok string) *Source {
		s := gh.source(t, map[string]string{})
		s.Token = func() string { return tok }
		return s
	}
	// a wrong token: refused, and the token isn't in the error
	f = &Fetcher{Source: withToken("wrong-token"), Cache: t.TempDir()}
	if _, err := f.Get(context.Background(), "0.2.0", "amd64"); err == nil || strings.Contains(err.Error(), "wrong-token") {
		t.Fatalf("a wrong token: %v", err)
	}
	f = &Fetcher{Source: withToken("s3cret-token"), Cache: t.TempDir()}
	gh.mu.Lock()
	clear(gh.hits)
	gh.mu.Unlock()
	for _, v := range []string{"0.2.0", "latest"} {
		r, err := f.Get(context.Background(), v, "amd64")
		if err != nil {
			t.Fatalf("%s: %v", v, err)
		}
		if r.Version != "0.2.0" {
			t.Errorf("%+v", r)
		}
		os.Remove(r.Binary) // (the second round downloads again)
	}
	gh.mu.Lock()
	defer gh.mu.Unlock()
	if len(gh.storageAuth) == 0 {
		t.Fatal("the storage host was never asked")
	}
	for _, a := range gh.storageAuth {
		if a != "" {
			t.Errorf("the token went to the storage host: %q", a)
		}
	}
	if gh.hits["/api/repos/"+Repo+"/releases/tags/v0.2.0"] != 1 {
		t.Errorf("the release was asked %d times", gh.hits["/api/repos/"+Repo+"/releases/tags/v0.2.0"])
	}
}

// A source that serves a changed binary, or another key's manifest, gets nothing into the cache.
func TestFetchRefusesTampering(t *testing.T) {
	priv := newKey(t)
	trust(t, priv)
	rel := makeRelease(t, priv, "0.2.0")
	rel.files["swbctl-linux-amd64"] = []byte("#!/bin/sh\necho evil\n")
	gh := newFakeGitHub(t, "", rel)
	cache := t.TempDir()
	f := &Fetcher{Source: gh.source(t, map[string]string{}), Cache: cache}
	if _, err := f.Get(context.Background(), "0.2.0", "amd64"); err == nil || !strings.Contains(err.Error(), "signed manifest") {
		t.Fatalf("%v", err)
	}
	if ents, _ := os.ReadDir(filepath.Join(cache, "0.2.0", "linux-amd64")); len(ents) != 0 {
		t.Errorf("left %v in the cache", ents)
	}
	forged := makeRelease(t, newKey(t), "0.2.0")
	gh2 := newFakeGitHub(t, "", forged)
	f = &Fetcher{Source: gh2.source(t, map[string]string{}), Cache: t.TempDir()}
	if _, err := f.Get(context.Background(), "0.2.0", "amd64"); err == nil || !strings.Contains(err.Error(), "doesn't verify") {
		t.Fatalf("another key: %v", err)
	}
	// a manifest of another version under this version's tag
	other := makeRelease(t, priv, "0.1.9")
	gh3 := newFakeGitHub(t, "", other)
	gh3.releases["0.2.0"] = other
	f = &Fetcher{Source: gh3.source(t, map[string]string{}), Cache: t.TempDir()}
	if _, err := f.Get(context.Background(), "0.2.0", "amd64"); err == nil || !strings.Contains(err.Error(), "says 0.1.9") {
		t.Fatalf("another version: %v", err)
	}
}

func TestFetchFromDirAndSelf(t *testing.T) {
	priv := newKey(t)
	trust(t, priv)
	rel := makeRelease(t, priv, "0.2.0")
	dir := writeRelease(t, rel)
	f := &Fetcher{Dir: dir, Cache: t.TempDir()}
	r, err := f.Get(context.Background(), "", "arm64")
	if err != nil || r.From != "dir" || r.Version != "0.2.0" {
		t.Fatalf("%v %+v", err, r)
	}
	// this very build: copied, not downloaded (the source would fail the test)
	self := filepath.Join(dir, "swbctl-linux-amd64")
	gh := newFakeGitHub(t, "", rel)
	gh.releases["0.2.0"] = &testRelease{version: "0.2.0", files: map[string][]byte{ManifestName: rel.files[ManifestName], SignatureName: rel.files[SignatureName]}}
	f = &Fetcher{Source: gh.source(t, map[string]string{}), Cache: t.TempDir(), Self: self, SelfVersion: "0.2.0", SelfArch: "amd64"}
	r, err = f.Get(context.Background(), "0.2.0", "amd64")
	if err != nil || r.From != "self" {
		t.Fatalf("%v %+v", err, r)
	}
	// a local build of the same version isn't the release: it is downloaded (here: not found)
	os.WriteFile(self, []byte("local build"), 0o755)
	f.Cache = t.TempDir()
	if _, err := f.Get(context.Background(), "0.2.0", "amd64"); err == nil {
		t.Error("used a local build as the release")
	}
}

// Review M2 and D1: what each status may do. current signs and verifies anything; next verifies
// anything and never signs (a build listing it as current signs with it); retired verifies up to
// its max only and never signs.
func TestKeyStatuses(t *testing.T) {
	cur, next, old := newKey(t), newKey(t), newKey(t)
	pub := func(k ed25519.PrivateKey) ed25519.PublicKey { return k.Public().(ed25519.PublicKey) }
	useKeyring(t,
		Key{Status: StatusCurrent, Public: pub(cur)},
		Key{Status: StatusNext, Public: pub(next)},
		Key{Status: StatusRetired, MaxVersion: "0.3.0", Public: pub(old)},
	)
	raw := func(k ed25519.PrivateKey, mb []byte) []byte {
		return []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(k, mb)))
	}
	for _, c := range []struct {
		name    string
		key     ed25519.PrivateKey
		version string
		ok      bool
	}{
		{"current, any version", cur, "9.0.0", true},
		{"next verifies any version", next, "9.0.0", true},
		{"retired up to its max", old, "0.3.0", true},
		{"retired below its max", old, "0.2.5-rc.1", true},
		{"retired above its max", old, "0.3.1", false},
		{"retired, a pre-release of a later version", old, "0.3.1-rc.1", false},
	} {
		mb := manifestJSON(c.version, map[string][]byte{"swbctl-linux-amd64": []byte("x")})
		_, k, err := Verify(mb, raw(c.key, mb))
		if (err == nil) != c.ok {
			t.Errorf("%s: %v (%+v)", c.name, err, k)
		}
	}
	mb := manifestJSON("0.2.0", map[string][]byte{"swbctl-linux-amd64": []byte("x")})
	if _, k, err := Sign(cur, mb); err != nil || k.Status != StatusCurrent {
		t.Errorf("current can't sign: %v", err)
	}
	for _, k := range []ed25519.PrivateKey{next, old} {
		if _, _, err := Sign(k, mb); err == nil || !strings.Contains(err.Error(), "only the current one signs") {
			t.Errorf("a non-current key signed: %v", err)
		}
	}
	ks := Keys()
	if len(ks) != 3 || ks[2].MaxVersion != "0.3.0" {
		t.Errorf("Keys() = %+v", ks)
	}
}

// Review L13: a manifest reads one way only: no key twice, no keys differing in case, the
// manifest's own fields spelt as they are.
func TestManifestStrict(t *testing.T) {
	good := string(manifestJSON("0.2.0", map[string][]byte{"swbctl-linux-amd64": []byte("x")}))
	if _, err := ParseManifest([]byte(good)); err != nil {
		t.Fatal(err)
	}
	for name, bad := range map[string]string{
		"version twice":            strings.Replace(good, `"version": "0.2.0",`, `"version": "0.2.0", "version": "9.9.9",`, 1),
		"Version beside version":   strings.Replace(good, `"version": "0.2.0",`, `"version": "0.2.0", "Version": "9.9.9",`, 1),
		"Version alone":            strings.Replace(good, `"version"`, `"Version"`, 1),
		"an asset twice":           strings.Replace(good, `"assets": {`, `"assets": {"swbctl-linux-amd64": {"sha256": "`+strings.Repeat("0", 64)+`", "size": 1},`, 1),
		"an asset in another case": strings.Replace(good, `"assets": {`, `"assets": {"SWBCTL-linux-amd64": {"sha256": "`+strings.Repeat("0", 64)+`", "size": 1},`, 1),
		"SHA256":                   strings.Replace(good, `"sha256"`, `"SHA256"`, 1),
		"trailing data":            good + `{}`,
		// (N1) Unicode case folds encoding/json would match: ſ (U+017F) folds to s, K (U+212A) to k
		"verſion":                strings.Replace(good, `"version"`, "\"ver\u017fion\"", 1),
		"verſion beside version": strings.Replace(good, `"version": "0.2.0",`, "\"version\": \"0.2.0\", \"ver\u017fion\": \"9.9.9\",", 1),
		"a Kelvin sign":          strings.Replace(good, `"commit"`, "\"\u212acommit\"", 1),
		"ſha256":                 strings.Replace(good, `"sha256"`, "\"\u017fha256\"", 1),
		"verſion, JSON-escaped":  strings.Replace(good, `"version"`, `"ver\u017fion"`, 1),
	} {
		if _, err := ParseManifest([]byte(bad)); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
	// (the threat: encoding/json alone reads "verſion" as version)
	var probe struct{ Version string }
	if json.Unmarshal([]byte("{\"ver\u017fion\": \"9.9.9\"}"), &probe); probe.Version != "9.9.9" {
		t.Log("encoding/json no longer folds ſ to s")
	}
	// unknown fields are fine (a later manifest may add some)
	if _, err := ParseManifest([]byte(strings.Replace(good, `"commit"`, `"notes": "x", "commit"`, 1))); err != nil {
		t.Errorf("an unknown field: %v", err)
	}
}

// Review L11: the test source is for this computer only.
func TestTestSourceLoopbackOnly(t *testing.T) {
	for _, u := range []string{"http://127.0.0.1:9", "http://[::1]:9", "http://localhost:9", "https://127.0.0.2"} {
		if _, err := NewSource(func(k string) string { return map[string]string{TestURLEnv: u}[k] }); err != nil {
			t.Errorf("%s: %v", u, err)
		}
	}
	for _, u := range []string{"http://example.com", "http://10.0.0.1:8080", "http://127.0.0.1.example.com", "ftp://127.0.0.1", "http://"} {
		if _, err := NewSource(func(k string) string { return map[string]string{TestURLEnv: u}[k] }); err == nil || !strings.Contains(err.Error(), "tests only") {
			t.Errorf("%s: %v", u, err)
		}
	}
}

// Review L12: outside a test source, a redirect must stay on https (the public URL's, and the
// API asset's to storage).
func TestRedirectsHTTPSOnly(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "x") }))
	t.Cleanup(plain.Close)
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/repos/") && strings.Contains(r.URL.Path, "/assets/") {
			http.Redirect(w, r, plain.URL+"/blob", http.StatusFound)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			http.NotFound(w, r)
			return
		}
		http.Redirect(w, r, plain.URL+r.URL.Path, http.StatusFound)
	}))
	t.Cleanup(tlsSrv.Close)
	s, err := NewSource(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	s.Web, s.API = tlsSrv.URL, tlsSrv.URL+"/api"
	s.HTTP.Transport = tlsSrv.Client().Transport
	s.Token = func() string { return "tok" }
	if _, _, err := s.Open(context.Background(), "0.2.0", "manifest.json"); err == nil || !strings.Contains(err.Error(), "not https") {
		t.Errorf("a public URL redirected to http: %v", err)
	}
	if _, _, err := s.asset(context.Background(), s.API+"/repos/x/releases/assets/1", "tok"); err == nil || !strings.Contains(err.Error(), "not https") {
		t.Errorf("an asset redirected to http: %v", err)
	}
}

// Review L17: a download that stops sending is given up, not waited on for ever.
func TestDownloadStall(t *testing.T) {
	old := DownloadStall
	DownloadStall = 200 * time.Millisecond
	t.Cleanup(func() { DownloadStall = old })
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000")
		w.Write([]byte("partial"))
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	s, _ := NewSource(func(k string) string { return map[string]string{TestURLEnv: srv.URL}[k] })
	body, _, err := s.get(context.Background(), srv.URL+"/x", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	start := time.Now()
	_, err = io.ReadAll(body)
	if err == nil || !strings.Contains(err.Error(), "stalled") || time.Since(start) > 5*time.Second {
		t.Errorf("%v after %s", err, time.Since(start))
	}
}

// Review L10: a download is private and not executable until it checks out, and what an
// interrupted one left behind is swept once it is old.
func TestPartsPrivateAndSwept(t *testing.T) {
	dir := t.TempDir()
	bin := []byte("#!/bin/sh\necho 0.2.0\n")
	sum := sha256.Sum256(bin)
	var modes []os.FileMode
	progress := func(done, total int64) {
		if done == total {
			m, _ := filepath.Glob(filepath.Join(dir, ".swbctl.*.part"))
			for _, p := range m {
				fi, _ := os.Stat(p)
				modes = append(modes, fi.Mode().Perm())
			}
		}
	}
	dst := filepath.Join(dir, "swbctl")
	if err := saveChecked(dst, bytes.NewReader(bin), Asset{SHA256: hex.EncodeToString(sum[:]), Size: int64(len(bin))}, -1, progress); err != nil {
		t.Fatal(err)
	}
	if len(modes) == 0 {
		t.Error("no part seen while downloading")
	}
	for _, m := range modes {
		if m != 0o600 {
			t.Errorf("the part was %v while downloading", m)
		}
	}
	if fi, _ := os.Stat(dst); fi.Mode().Perm() != 0o755 {
		t.Errorf("the checked binary is %v", fi.Mode().Perm())
	}
	stale, fresh, other := filepath.Join(dir, ".swbctl.123.part"), filepath.Join(dir, ".swbctl.456.part"), filepath.Join(dir, ".swbctl.mine.part")
	for _, p := range []string{stale, fresh, other} {
		os.WriteFile(p, []byte("x"), 0o600)
	}
	old := time.Now().Add(-2 * time.Hour)
	os.Chtimes(stale, old, old)
	os.Chtimes(other, old, old)
	sweepParts(dir, partPattern)
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Error("an old part was kept")
	}
	for _, p := range []string{fresh, other, dst} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s was swept", filepath.Base(p))
		}
	}
}

// UpdateSig: a release's swbctl.sig without its binaries, downloaded once and then from the
// cache (no network), the same bytes the cache keeps; never for what isn't a release version.
func TestFetcherUpdateSig(t *testing.T) {
	priv := newKey(t)
	trust(t, priv)
	cur := makeRelease(t, priv, "0.3.0")
	gh := newFakeGitHub(t, "tok", cur)
	cache := t.TempDir()
	f := &Fetcher{Source: gh.source(t, map[string]string{}), Cache: cache}
	b, err := f.UpdateSig(context.Background(), "0.3.0")
	if err != nil {
		t.Fatal(err)
	}
	if m, s, err := UnmarshalUpdateSig(b); err != nil || string(m) != string(cur.files[ManifestName]) || string(s)+"\n" != string(cur.files[SignatureName]) {
		t.Fatalf("swbctl.sig: %v", err)
	}
	if kept, _ := os.ReadFile(filepath.Join(cache, "0.3.0", UpdateSigName)); string(kept) != string(b) {
		t.Fatalf("the cache keeps %q", kept)
	}
	if _, err := os.Stat(filepath.Join(cache, "0.3.0", "linux-amd64")); err == nil {
		t.Fatal("a binary was downloaded")
	}
	sum := sha256.Sum256(cur.files["swbctl-linux-amd64"])
	if _, err := CheckSigned(hex.EncodeToString(sum[:]), int64(len(cur.files["swbctl-linux-amd64"])), "amd64", b); err != nil {
		t.Fatalf("it doesn't vouch for the release's binary: %v", err)
	}
	gh.web.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Errorf("asked %s", r.URL.Path); http.NotFound(w, r) })
	if b2, err := f.UpdateSig(context.Background(), "0.3.0"); err != nil || string(b2) != string(b) {
		t.Fatalf("from the cache: %v", err)
	}
	for _, v := range []string{"latest", "", "0.3.1-dev.1+gabc", "../0.3.0"} {
		if _, err := f.UpdateSig(context.Background(), v); err == nil {
			t.Errorf("UpdateSig(%q) worked", v)
		}
	}
}

// A release candidate is fetched by its version: by its tag, never through "latest" (which on
// GitHub skips pre-releases). README: `swbctl self-update --to 0.2.0-rc.2`.
func TestFetchReleaseCandidate(t *testing.T) {
	priv := newKey(t)
	trust(t, priv)
	rc := makeRelease(t, priv, "0.2.0-rc.2")
	gh := newFakeGitHub(t, "", rc)
	f := &Fetcher{Source: gh.source(t, map[string]string{}), Cache: t.TempDir()}
	r, err := f.Get(context.Background(), "0.2.0-rc.2", "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if r.Version != "0.2.0-rc.2" {
		t.Errorf("%+v", r)
	}
	gh.mu.Lock()
	defer gh.mu.Unlock()
	if gh.hits["/"+Repo+"/releases/download/v0.2.0-rc.2/"+ManifestName] != 1 {
		t.Errorf("not fetched by its tag: %v", gh.hits)
	}
	for p := range gh.hits {
		if strings.Contains(p, "latest") {
			t.Errorf("asked for latest: %s", p)
		}
	}
}
