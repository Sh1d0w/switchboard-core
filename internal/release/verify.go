package release

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/release/internal/keyring"
)

// A release is trusted through one signature: manifest.json.sig, one line holding the base64 of
// the 64-byte Ed25519 signature of manifest.json's exact bytes (pure Ed25519, what
// `openssl pkeyutl -sign -rawin` makes). The manifest holds every other file's SHA-256 and size.
// Only the Go standard library is used.

// errBadSignature is a signature no trusted key made.
var errBadSignature = errors.New("the release's signature doesn't verify with any release key this swbctl trusts: " +
	"the files were changed, or signed with another key")

// verifySignature checks sigFile (manifest.json.sig's content) over manifest with the known
// keys, and says which key made it. Not exported: whether that key may vouch for the release
// depends on the manifest's version (allows), which every caller checks (Verify, CheckSigned).
func verifySignature(manifest, sigFile []byte) (Key, error) {
	keys := keyring.Load()
	if len(keys) == 0 {
		return Key{}, ErrNoKeys
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(sigFile)))
	if err != nil || len(sig) != ed25519.SignatureSize {
		return Key{}, fmt.Errorf("manifest.json.sig isn't an Ed25519 signature (one line of base64, 64 bytes)")
	}
	for _, k := range keys {
		if ed25519.Verify(k.Public, manifest, sig) {
			return k, nil
		}
	}
	return Key{}, errBadSignature
}

// Verify checks a release's signature, reads its manifest, and checks the key that signed it
// may vouch for that version (current and next: any; a retired one: up to its max).
func Verify(manifest, sigFile []byte) (*Manifest, Key, error) {
	k, err := verifySignature(manifest, sigFile)
	if err != nil {
		return nil, Key{}, err
	}
	m, err := ParseManifest(manifest)
	if err != nil {
		return nil, Key{}, err
	}
	if err := allows(k, m.Version); err != nil {
		return nil, Key{}, err
	}
	return m, k, nil
}

// FileSHA256 is a file's SHA-256 (hex) and size.
func FileSHA256(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// CheckFile says whether the file at path is the manifest's asset name, byte for byte.
func (m *Manifest) CheckFile(name, path string) error {
	a, ok := m.Assets[name]
	if !ok {
		return fmt.Errorf("release %s has no file %s", m.Version, name)
	}
	sum, size, err := FileSHA256(path)
	if err != nil {
		return err
	}
	if size != a.Size || sum != a.SHA256 {
		return fmt.Errorf("%s isn't release %s's %s (its SHA-256 or size differs from the signed manifest)", path, m.Version, name)
	}
	return nil
}

// ---- the update signature: what PUT /server/update/swbctl.sig carries ----

// UpdateSigName is the upload's name, and the file `swbctl release fetch` writes it as.
const UpdateSigName = "swbctl.sig"

// updateSig is the body of PUT /server/update/swbctl.sig: the release's manifest.json, its
// bytes verbatim in base64 (the signature is over them), and manifest.json.sig's line.
type updateSig struct {
	Manifest  string `json:"manifest"`
	Signature string `json:"signature"`
}

// MaxUpdateSig bounds an uploaded swbctl.sig.
const MaxUpdateSig = 1 << 20

// MarshalUpdateSig makes the swbctl.sig upload from a release's manifest.json and
// manifest.json.sig.
func MarshalUpdateSig(manifest, sigFile []byte) []byte {
	b, _ := json.Marshal(updateSig{base64.StdEncoding.EncodeToString(manifest), strings.TrimSpace(string(sigFile))})
	return append(b, '\n')
}

// UnmarshalUpdateSig reads a swbctl.sig upload back into manifest.json and manifest.json.sig.
func UnmarshalUpdateSig(b []byte) (manifest, sigFile []byte, err error) {
	var u updateSig
	d := json.NewDecoder(bytes.NewReader(b))
	if err := d.Decode(&u); err != nil || u.Manifest == "" || u.Signature == "" {
		return nil, nil, fmt.Errorf("swbctl.sig isn't a release's manifest and signature ({\"manifest\": <base64>, \"signature\": <manifest.json.sig>})")
	}
	manifest, err = base64.StdEncoding.DecodeString(u.Manifest)
	if err != nil {
		return nil, nil, fmt.Errorf("swbctl.sig's manifest isn't base64")
	}
	return manifest, []byte(u.Signature), nil
}

// CheckSigned checks that a binary of sha256 sum and size is release's swbctl for linux/arch,
// by the swbctl.sig upload sigUpload (the release's manifest and its signature): the signature
// is by a key that may vouch for that release (Verify), and the binary's hash and size are the
// manifest's. It returns the manifest.
// Its errors are UpdateErrors (bad_sig, untrusted_key, bad_manifest, manifest_mismatch).
func CheckSigned(sum string, size int64, arch string, sigUpload []byte) (*Manifest, error) {
	manifest, sig, err := UnmarshalUpdateSig(sigUpload)
	if err != nil {
		return nil, Refuse(CodeBadSig, err)
	}
	k, err := verifySignature(manifest, sig)
	if errors.Is(err, errBadSignature) || errors.Is(err, ErrNoKeys) {
		return nil, Refuse(CodeUntrustedKey, err)
	} else if err != nil {
		return nil, Refuse(CodeBadSig, err)
	}
	m, err := ParseManifest(manifest)
	if err != nil {
		return nil, Refuse(CodeBadManifest, err)
	}
	if err := allows(k, m.Version); err != nil {
		return nil, Refuse(CodeUntrustedKey, err)
	}
	a, err := m.Binary(arch)
	if err != nil {
		return nil, Refuse(CodeManifestMismatch, err)
	}
	if a.SHA256 != sum || a.Size != size {
		return nil, Refuse(CodeManifestMismatch, fmt.Errorf("the swbctl isn't release %s's for linux/%s (its SHA-256 or size differs from the signed manifest)", m.Version, arch))
	}
	return m, nil
}

// UpdateError is an update's refusal with a stable, machine-readable Code beside its text:
// clients map the code to their own words (the text may change; a code never changes meaning).
// POST and PUT /api/v1/server/update answer it as {"error": <text>, "code": <code>}
// (docs/site/reference/rest-api.md, "Refusal codes").
type UpdateError struct {
	Code string
	Err  error
}

func (e *UpdateError) Error() string { return e.Err.Error() }
func (e *UpdateError) Unwrap() error { return e.Err }

// Refuse gives err a refusal code (err nil: nil).
func Refuse(code string, err error) error {
	if err == nil {
		return nil
	}
	return &UpdateError{Code: code, Err: err}
}

// The refusal codes (stable: add new ones, never change one's meaning).
const (
	CodeUnsigned         = "unsigned"          // no swbctl.sig, and the server takes no unsigned update
	CodeBadSig           = "bad_sig"           // swbctl.sig isn't a manifest and signature
	CodeUntrustedKey     = "untrusted_key"     // not signed by a key this server trusts for that version
	CodeBadManifest      = "bad_manifest"      // the signed manifest doesn't read
	CodeManifestMismatch = "manifest_mismatch" // the upload isn't the manifest's binary for this CPU
	CodeVersionMismatch  = "version_mismatch"  // the release isn't the version asked for
	CodeUnorderedVersion = "unordered_version" // the server's own version can't be ordered
	CodeOlderThanServer  = "older_than_server" // a downgrade
	CodePrerelease       = "prerelease"        // a pre-release for a server that isn't one, not asked for explicitly
	CodeTrialOpen        = "trial_open"        // the last update hasn't answered its /health yet
)

// UpdatePolicy is what the server's own settings and the request add to CheckUpdate.
type UpdatePolicy struct {
	// AllowUnsigned: the server was started with -allow-unsigned-updates. Only a development
	// build honours it (TakesUnsigned); a release build ignores it.
	AllowUnsigned bool
	// Prerelease: the request asks for a pre-release on purpose ({"prerelease": true}). A server
	// that isn't a pre-release itself installs one only then.
	Prerelease bool
}

// CheckUpdate is the server's check of an uploaded update (internal/api/update.go), before the
// upload is run; sum and size are the staged binary's, sigUpload the swbctl.sig upload (nil:
// none came).
//
// Only a development build (IsDevBuild: "dev", or a version.sh dev version) whose owner opted in
// (p.AllowUnsigned: serve -allow-unsigned-updates) takes any upload. Every other server installs
// only a binary listed for its arch in a release manifest signed by a key that may vouch for it,
// of the version asked for, and never older than itself: going back would bring back a release
// that still trusts a key revoked since (RELEASING.md "The key leaked"). Going back is done by
// hand on the server's computer (swbctl.old). A server whose own version can't be ordered takes
// no update through the API at all.
func CheckUpdate(serverBuild string, p UpdatePolicy, sum string, size int64, version, arch string, sigUpload []byte) error {
	if TakesUnsigned(serverBuild, p.AllowUnsigned) {
		return nil
	}
	if sigUpload == nil {
		why := fmt.Sprintf("this server (%s) isn't a development build", serverBuild)
		if IsDevBuild(serverBuild) {
			why = fmt.Sprintf("this development server (%s) wasn't started with -allow-unsigned-updates (`make start` passes it)", serverBuild)
		}
		return Refuse(CodeUnsigned, fmt.Errorf("%s, so it installs only a signed release: upload the release's "+
			"manifest and signature too (PUT /server/update/swbctl.sig, which `swbctl release fetch` writes); "+
			"`swbctl server update` does it all", why))
	}
	m, err := CheckSigned(sum, size, arch, sigUpload)
	if err != nil {
		return err
	}
	if m.Version != version {
		return Refuse(CodeVersionMismatch, fmt.Errorf("the signed manifest is release %s, not %s", m.Version, version))
	}
	c, ok := Compare(version, serverBuild)
	switch {
	case !ok:
		return Refuse(CodeUnorderedVersion, fmt.Errorf("this server's version (%s) can't be ordered against %s, so it takes no update through the API: "+
			"install the release on its computer", serverBuild, version))
	case c < 0:
		return Refuse(CodeOlderThanServer, fmt.Errorf("release %s is older than this server (%s): %s", version, serverBuild, ErrDowngrade))
	case IsPrerelease(version) && !IsPrerelease(serverBuild) && !p.Prerelease:
		return Refuse(CodePrerelease, fmt.Errorf("release %s is a pre-release and this server (%s) isn't: it moves to one only when asked "+
			"explicitly ({\"prerelease\": true}; `swbctl server update --to %s` asks)", version, serverBuild, version))
	}
	return nil
}

// ErrDowngrade explains the floor: what CheckUpdate and `swbctl server update --to <older>` say.
var ErrDowngrade = errors.New("a server never goes back to an older release through the API (an older release may trust a " +
	"release key revoked since); to go back, do it on the server's computer: stop it, copy ~/.local/bin/swbctl.old (and " +
	"swbctl.old.sig) over swbctl (and swbctl.sig), and start it again")

// CheckFollow is a machine's check of its control plane's binary before it runs it
// (internal/machine/update.go): a development machine takes any; every other machine takes only
// a signed release's binary for its arch (sigUpload: what GET /machine/v1/binary.sig served, nil
// when nothing), never older than itself (review S6): an older release may trust a key revoked
// since, and whoever answers for the control plane's address could otherwise serve it one. Its
// own build is the highest it has run (it never goes back on its own), so it is the floor. When
// the control plane went back by hand, its machines go back by hand too (ErrFollowDowngrade). It
// returns the release's version ("" for a development machine).
func CheckFollow(machineBuild, sum string, size int64, arch string, sigUpload []byte) (string, error) {
	if IsDevBuild(machineBuild) {
		return "", nil
	}
	if sigUpload == nil {
		return "", fmt.Errorf("this machine (%s) isn't a development build, so it runs only a signed release, and the control plane "+
			"serves no signature for its binary (GET /machine/v1/binary.sig): the control plane isn't a signed release, or "+
			"its swbctl.sig is missing beside its binary", machineBuild)
	}
	m, err := CheckSigned(sum, size, arch, sigUpload)
	if err != nil {
		return "", err
	}
	switch c, ok := Compare(m.Version, machineBuild); {
	case !ok:
		return "", fmt.Errorf("this machine's version (%s) can't be ordered against the control plane's release %s, so it doesn't "+
			"take it on its own: set the machine up again", machineBuild, m.Version)
	case c < 0:
		return "", fmt.Errorf("the control plane's release %s is older than this machine (%s): %w", m.Version, machineBuild, ErrFollowDowngrade)
	}
	return m.Version, nil
}

// ErrFollowDowngrade explains a machine's floor (CheckFollow).
var ErrFollowDowngrade = errors.New("a machine never goes back to an older release on its own (an older release may trust a " +
	"release key revoked since); if its control plane went back on purpose, go back on the machine's computer too: copy " +
	"~/.local/bin/swbctl.old (and swbctl.old.sig) over swbctl (and swbctl.sig) and restart switchboard-machine, or set the " +
	"machine up again")

// ---- signing (the release job only) ----

// errBadKey never quotes the key: nothing of it reaches a log.
var errBadKey = errors.New("SB_RELEASE_KEY isn't an Ed25519 private key (a PKCS#8 PEM, \"-----BEGIN PRIVATE KEY-----\", " +
	"or the base64 of its 32-byte seed or 64-byte private key)")

// ParsePrivateKey reads the release key as the secret SB_RELEASE_KEY holds it: the PEM (PKCS#8)
// that `openssl genpkey -algorithm ed25519` writes, or raw in base64 (the 32-byte seed, or
// Go's 64-byte seed+public form). Errors never quote it.
func ParsePrivateKey(b []byte) (ed25519.PrivateKey, error) {
	b = bytes.TrimSpace(b)
	if bytes.HasPrefix(b, []byte("-----BEGIN")) {
		block, rest := pem.Decode(b)
		if block == nil || block.Type != "PRIVATE KEY" || len(bytes.TrimSpace(rest)) != 0 {
			return nil, errBadKey
		}
		k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, errBadKey
		}
		priv, ok := k.(ed25519.PrivateKey)
		if !ok {
			return nil, errBadKey
		}
		return priv, nil
	}
	raw, err := base64.StdEncoding.DecodeString(string(b))
	if err != nil {
		return nil, errBadKey
	}
	defer clear(raw)
	switch len(raw) {
	case ed25519.SeedSize:
		return ed25519.NewKeyFromSeed(raw), nil
	case ed25519.PrivateKeySize:
		priv := ed25519.NewKeyFromSeed(raw[:ed25519.SeedSize])
		if !bytes.Equal(priv[ed25519.SeedSize:], raw[ed25519.SeedSize:]) {
			return nil, errBadKey // the public half doesn't belong to the seed
		}
		return priv, nil
	}
	return nil, errBadKey
}

// Sign signs a manifest.json with the release key and returns manifest.json.sig's line (without
// the newline). It refuses a manifest that doesn't read as one, a key this build doesn't know,
// and any key but the current one (a next or retired key's signature wouldn't be accepted; a
// dry-run build's test key may sign, and release.yml refuses a build that has one).
func Sign(priv ed25519.PrivateKey, manifest []byte) (sigLine string, k Key, err error) {
	if _, err := ParseManifest(manifest); err != nil {
		return "", Key{}, err
	}
	pub := priv.Public().(ed25519.PublicKey)
	keys := keyring.Load()
	if len(keys) == 0 {
		return "", Key{}, ErrNoKeys
	}
	for _, t := range keys {
		if t.Public.Equal(pub) {
			k = t
		}
	}
	if k.ID == "" {
		ids := make([]string, len(keys))
		for i, t := range keys {
			ids[i] = t.ID + " (" + t.Status + ")"
		}
		return "", Key{}, fmt.Errorf("the key in SB_RELEASE_KEY (id %s) isn't one this swbctl trusts (%s): a release signed with it "+
			"couldn't be verified; the secret and internal/release/keys.go must hold the same key", KeyID(pub), strings.Join(ids, ", "))
	}
	if k.Status != StatusCurrent && k.Status != StatusTest {
		// a next key signs once a build lists it as current (that build's release job); a retired
		// key never again
		return "", Key{}, fmt.Errorf("the key in SB_RELEASE_KEY (id %s) is this swbctl's %s release key: only the current one signs "+
			"(RELEASING.md, \"Rotating the key\")", k.ID, k.Status)
	}
	return base64.StdEncoding.EncodeToString(ed25519.Sign(priv, manifest)), k, nil
}
