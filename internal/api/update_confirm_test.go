package api

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/release"
)

// An update takes one confirmation: its uploads are staging (an Owner's, no card), and the
// POST that installs them is the confirmed request, naming their SHA-256s. An approval on
// another Owner device used to cover only the first upload, so the app asked again for the
// next one.
func TestServerUpdateNeedsOneConfirmation(t *testing.T) {
	e, h, secret := newAuthTestAPI(t, "")
	owner := claimOwner(t, e, h, secret)
	owner2 := pairDevice(t, e, h, owner, "owner", secret)
	device := pairDevice(t, e, h, owner, "device", secret)

	bin, sig := "a new swbctl", `{"manifest":"","signature":""}`
	if code, out := doReq(t, h, "PUT", "/api/v1/server/update/swbctl", device, bin, nil); code != 403 {
		t.Fatalf("a Device-scope upload: %d %v", code, out)
	}
	for name, body := range map[string]string{"swbctl": bin, "swbctl.sig": sig} {
		if code, out := doReq(t, h, "PUT", "/api/v1/server/update/"+name, owner, body, nil); code != 200 {
			t.Fatalf("upload %s: %d %v", name, code, out)
		}
	}
	hash := func(s string) string { b := sha256.Sum256([]byte(s)); return hex.EncodeToString(b[:]) }
	body := fmt.Sprintf(`{"version":"0.2.0","binary_sha256":%q,"sig_sha256":%q}`, hash(bin), hash(sig))
	if code, out := doReq(t, h, "POST", "/api/v1/server/update", owner, body, nil); code != 409 || out["error"] != "confirm_required" {
		t.Fatalf("an unconfirmed install: %d %v", code, out)
	}
	_, out := doReq(t, h, "POST", "/api/v1/auth/confirmations", owner,
		fmt.Sprintf(`{"purpose":"Update the server","method":"POST","path":"/api/v1/server/update","body_sha256":%q}`, sha(body)), nil)
	id, _ := out["confirmation_id"].(string)
	if id == "" {
		t.Fatalf("raise: %v", out)
	}
	if code, out := doReq(t, h, "POST", "/api/v1/auth/confirmations/"+id+"/answer", owner2, `{"approve":true}`, nil); code != 200 {
		t.Fatalf("approve: %d %v", code, out)
	}
	// the one approval runs the install: it reaches the updater (which refuses this test's
	// bytes on its own terms), and nothing asks for another confirmation
	code, out := doReq(t, h, "POST", "/api/v1/server/update", owner, body, map[string]string{"X-Switchboard-Confirm": id})
	if code == 409 || code == 403 || out["code"] == nil {
		t.Fatalf("the approved install: %d %v", code, out)
	}
	if _, c := doReq(t, h, "GET", "/api/v1/auth/confirmations/"+id, owner, "", nil); c["status"] != "used" {
		t.Errorf("the card: %v", c)
	}
}

// A POST that names no SHA-256s (a client from before them) installs only what its own device
// staged: the uploads aren't confirmed, so another Owner device could have swapped them in.
func TestServerUpdateWithoutSumsTakesOnlyItsOwnUploads(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "bin", "swbctl")
	_ = os.MkdirAll(filepath.Dir(exe), 0o755)
	_ = os.WriteFile(exe, []byte("old"), 0o755)
	up := newUpdater(filepath.Join(dir, "update"), Updates{Restart: func() {}})
	up.exe, up.running = exe, exe
	install := func(binBy, sigBy string) error {
		t.Helper()
		if err := up.put("swbctl", binBy, strings.NewReader("a new swbctl")); err != nil {
			t.Fatal(err)
		}
		if sigBy != "" {
			if err := up.put(release.UpdateSigName, sigBy, strings.NewReader("{}")); err != nil {
				t.Fatal(err)
			}
		}
		return up.apply("0.2.0", false, stagedSums{By: "d1"})
	}
	code := func(err error) string {
		var ue *release.UpdateError
		errors.As(err, &ue)
		if ue == nil {
			return ""
		}
		return ue.Code
	}
	for name, err := range map[string]error{"another device's binary": install("d2", ""), "another device's signature": install("d1", "d2")} {
		if code(err) != codeStagedChanged {
			t.Errorf("%s: %v", name, err)
		}
	}
	// its own uploads reach the updater, which refuses this test's bytes on its own terms
	if c := code(install("d1", "d1")); c == codeStagedChanged || c == "" {
		t.Errorf("its own uploads: %q", c)
	}
	if b, _ := os.ReadFile(exe); string(b) != "old" {
		t.Errorf("swbctl was replaced")
	}
}
