package api

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func addDevice(t *testing.T, e *core.Engine, scope string) string {
	t.Helper()
	tok := core.NewDeviceToken()
	if _, err := e.Store().CreateAuthDevice(store.NewID("dev"), "test "+scope, "test", scope, nil, store.AuthTokenHash(tok)); err != nil {
		t.Fatal(err)
	}
	return tok
}

// The mode a server starts in: optional and grace, stored by an older version or asked for by
// its service file, become enforced once there is an Owner and locked while there is none;
// paired devices carry on, and nobody else is served.
func TestStartingMode(t *testing.T) {
	const locked, enforced = core.AuthModeLocked, core.AuthModeEnforced
	for _, c := range []struct {
		name, stored, flag string
		owner, content     bool
		want               string
		warns              bool
	}{
		{name: "new server", want: locked},
		{name: "content, never had auth", content: true, want: locked},
		{name: "no mode stored, claimed", owner: true, content: true, want: enforced},
		{name: "optional, unclaimed", stored: "optional", content: true, want: locked, warns: true},
		{name: "optional, claimed", stored: "optional", owner: true, content: true, want: enforced, warns: true},
		{name: "grace, claimed", stored: "grace", owner: true, content: true, want: enforced, warns: true},
		{name: "grace, every device revoked", stored: "grace", content: true, want: locked, warns: true},
		{name: "unknown mode", stored: "open", owner: true, want: enforced, warns: true},
		{name: "enforced stays", stored: enforced, owner: true, want: enforced},
		{name: "enforced, every device revoked", stored: enforced, want: enforced},
		{name: "locked stays", stored: locked, owner: true, want: locked},
		{name: "-auth grace, claimed", stored: "grace", flag: "grace", owner: true, want: enforced, warns: true},
		{name: "-auth grace, new", flag: "grace", want: locked, warns: true},
		{name: "-auth optional, claimed", stored: "optional", flag: "optional", owner: true, want: enforced, warns: true},
		{name: "-auth optional doesn't loosen", stored: enforced, flag: "optional", owner: true, want: enforced, warns: true},
		{name: "-auth locked", stored: enforced, flag: locked, owner: true, want: locked},
		{name: "-auth enforced", stored: locked, flag: enforced, owner: true, want: enforced},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, h := newTestAPIEngine(t)
			st := e.Store()
			if c.content {
				if err := st.CreateProject(&store.Project{ID: store.NewID("pj"), Name: "old"}); err != nil {
					t.Fatal(err)
				}
			}
			if c.stored != "" {
				if err := st.SetSetting(store.AuthModeKey, c.stored); err != nil {
					t.Fatal(err)
				}
				if err := st.SetSetting(store.AuthGraceUntilKey, "4102444800000"); err != nil {
					t.Fatal(err)
				}
			}
			var owner, phone string
			if c.owner {
				owner, phone = addDevice(t, e, "owner"), addDevice(t, e, "device")
			}
			var stderr strings.Builder
			if _, err := e.InitAuth(c.flag, &stderr); err != nil {
				t.Fatal(err)
			}
			if got := e.Auth().Mode(); got != c.want {
				t.Fatalf("mode %s, want %s", got, c.want)
			}
			if got := st.Setting(store.AuthModeKey); got != c.want {
				t.Errorf("stored mode %s, want %s", got, c.want)
			}
			if got := strings.Contains(stderr.String(), "removed"); got != c.warns {
				t.Errorf("warned: %v, want %v: %s", got, c.warns, stderr.String())
			}
			if code, out := doReq(t, h, "GET", "/api/v1/projects", "", "", nil); code != http.StatusUnauthorized || out["error"] != "pair_required" {
				t.Errorf("unpaired: %d %v, want 401 pair_required", code, out)
			}
			if c.owner && c.want == enforced {
				for _, tok := range []string{owner, phone} {
					if code, out := doReq(t, h, "GET", "/api/v1/projects", tok, "", nil); code != 200 {
						t.Errorf("a paired device after the change: %d %v", code, out)
					}
				}
			}
			_, out := doReq(t, h, "GET", "/api/v1/whoami", "", "", nil)
			sec := out["security"].(map[string]any)
			if sec["mode"] != c.want || sec["claimed"] != c.owner || sec["claim_available"] != !c.owner ||
				sec["grace_until"] != float64(0) || sec["grace_expired"] != false {
				t.Errorf("whoami security: %v", sec)
			}
		})
	}
	e, _ := newTestAPIEngine(t)
	if _, err := e.InitAuth("open", io.Discard); err == nil {
		t.Error("-auth open was taken")
	}
}

// An older swbctl on the server's shell can still write a removed mode under a running server:
// nobody is let in by it.
func TestRemovedModeWrittenWhileRunning(t *testing.T) {
	for _, mode := range []string{"grace", "optional"} {
		e, h := newTestAPIEngine(t)
		if err := e.Store().SetSetting(store.AuthModeKey, core.AuthModeEnforced); err != nil {
			t.Fatal(err)
		}
		owner := addDevice(t, e, "owner")
		if _, err := e.InitAuth("", io.Discard); err != nil {
			t.Fatal(err)
		}
		if err := e.Store().SetSetting(store.AuthModeKey, mode); err != nil { // (before the first Mode: nothing cached)
			t.Fatal(err)
		}
		if got := e.Auth().Mode(); got != core.AuthModeEnforced {
			t.Errorf("%s written: mode %s, want enforced", mode, got)
		}
		if code, _ := doReq(t, h, "GET", "/api/v1/projects", "", "", nil); code != http.StatusUnauthorized {
			t.Errorf("%s written, unpaired: %d, want 401", mode, code)
		}
		if code, _ := doReq(t, h, "GET", "/api/v1/projects", owner, "", nil); code != 200 {
			t.Errorf("%s written, Owner: %d, want 200", mode, code)
		}
	}
}

// With every device revoked (swbctl auth recover) nobody is served, and the bootstrap secret
// claims the server again.
func TestClaimAfterEveryDeviceIsRevoked(t *testing.T) {
	e, h, secret := newAuthTestAPI(t, "")
	owner := claimOwner(t, e, h, secret)
	if _, err := e.Store().RevokeAllDevices(); err != nil {
		t.Fatal(err)
	}
	if _, err := e.InitAuth("", io.Discard); err != nil { // (a restart: nothing cached)
		t.Fatal(err)
	}
	for _, tok := range []string{"", owner} {
		if code, _ := doReq(t, h, "GET", "/api/v1/projects", tok, "", nil); code != http.StatusUnauthorized {
			t.Errorf("after revoking all: %d, want 401", code)
		}
	}
	again := claimOwner(t, e, h, secret)
	if e.Auth().Mode() != core.AuthModeEnforced {
		t.Errorf("mode after the second claim: %s", e.Auth().Mode())
	}
	if code, _ := doReq(t, h, "GET", "/api/v1/projects", again, "", nil); code != 200 {
		t.Errorf("the new Owner: %d, want 200", code)
	}
}

// Which changes ask an Owner for a second device's approval, and which run at once.
func TestWhatNeedsConfirming(t *testing.T) {
	e, h, secret := newAuthTestAPI(t, "")
	owner := claimOwner(t, e, h, secret)
	phone := pairDevice(t, e, h, owner, "device", secret)
	pj := &store.Project{ID: store.NewID("pj"), Name: "app"}
	if err := e.Store().CreateProject(pj); err != nil {
		t.Fatal(err)
	}
	project, provider, conn := "/api/v1/projects/"+pj.ID, "/api/v1/providers/pv_none", "/api/v1/connections/cn_none"
	for _, c := range []struct {
		method, path, body string
		confirm            bool
	}{
		{"POST", "/api/v1/server/restart", `{}`, false},
		{"POST", project + "/build", ``, false},
		{"POST", project + "/build?force=1", ``, false},
		{"POST", "/api/v1/openrouter/auth", `{"name":"or","callback":"nope"}`, false},
		{"POST", "/api/v1/openrouter/connect", `{}`, true},
		{"POST", "/api/v1/restore/list", `{}`, false},
		{"POST", "/api/v1/restore", `{}`, true},
		{"POST", "/api/v1/server/update", `{}`, true},

		{"PATCH", project, `{"default_model":""}`, false},
		{"PATCH", project, `{"fallback_model":"","default_effort":"","default_agent_model":"","default_agent_effort":""}`, false},
		{"PATCH", project, `{"stages":{"advisor":null}}`, false},
		{"PATCH", project, `{"advisor":"off"}`, false},
		{"PATCH", project, `{"name":"x"}`, true},
		{"PATCH", project, `{"default_model":"","network":"open"}`, true},
		{"PATCH", project, `{"stages":{},"start_hook":""}`, true},
		{"PATCH", project, `{"permission":"free"}`, true},
		{"PATCH", project, `{"allow":[]}`, true},
		{"PATCH", project, `{"env":{}}`, true},
		{"PATCH", project, `{"repos":[]}`, true},
		{"PATCH", project, `{"bootstrap":"true"}`, true},
		{"PATCH", project, `{"docker":"on"}`, true},

		{"PATCH", provider, `{"name":"x"}`, false},
		{"PATCH", provider, `{"service_tier":"flex"}`, false},
		{"PATCH", provider, `{"api_key":"k"}`, true},
		{"PATCH", provider, `{"name":"x","api_key":""}`, true},
		{"PATCH", provider, `{"API_KEY":"k"}`, true}, // (JSON names match in any case)

		{"PATCH", conn, `{"name":"x"}`, false},
		{"PATCH", conn, `{"name":"x","token":"t"}`, true},
		{"PATCH", conn, `{"token":""}`, true},

		{"POST", "/api/v1/machines", `{"name":"box"}`, true},
		{"DELETE", "/api/v1/machines/mc_none", ``, true},
	} {
		code, out := doReq(t, h, c.method, c.path, owner, c.body, nil)
		if got := out["error"] == "confirm_required"; got != c.confirm {
			t.Errorf("%s %s %s: %d %v, want a confirmation: %v", c.method, c.path, c.body, code, out, c.confirm)
		}
		if code, out := doReq(t, h, c.method, c.path, phone, c.body, nil); code != http.StatusForbidden {
			t.Errorf("%s %s from a Device-scope device: %d %v, want 403", c.method, c.path, code, out)
		}
		if code, _ := doReq(t, h, c.method, c.path, "", c.body, nil); code != http.StatusUnauthorized {
			t.Errorf("%s %s unpaired: %d, want 401", c.method, c.path, code)
		}
	}
}

// Adding a machine makes nothing until it is confirmed, and the confirmation runs only the
// body it was given for.
func TestAddMachineConfirmed(t *testing.T) {
	e, h, secret := newAuthTestAPI(t, "")
	owner := claimOwner(t, e, h, secret)
	pairDevice(t, e, h, owner, "device", secret)
	const body = `{"name":"box"}`
	machines := func() int {
		t.Helper()
		ms, err := e.Store().Machines()
		if err != nil {
			t.Fatal(err)
		}
		return len(ms)
	}
	before := machines()
	doReq(t, h, "POST", "/api/v1/machines", owner, body, nil)
	if n := machines(); n != before {
		t.Fatalf("an unconfirmed add made a machine (%d, was %d)", n, before)
	}
	sum := sha256.Sum256([]byte(body))
	code, out := doReq(t, h, "POST", "/api/v1/auth/confirm", "", fmt.Sprintf(
		`{"purpose":"test","method":"POST","path":"/api/v1/machines","body_sha256":%q,"secret":%q}`, hex.EncodeToString(sum[:]), secret), nil)
	if code != 201 {
		t.Fatalf("confirm: %d %v", code, out)
	}
	confirmed := map[string]string{"X-Switchboard-Confirm": out["token"].(string)}
	if code, _ := doReq(t, h, "POST", "/api/v1/machines", owner, `{"name":"other"}`, confirmed); code != http.StatusConflict {
		t.Errorf("another machine on the same confirmation: %d, want 409", code)
	}
	code, out = doReq(t, h, "POST", "/api/v1/machines", owner, body, confirmed)
	if code >= 300 || !core.ValidMachineToken(fmt.Sprint(out["token"])) {
		t.Fatalf("confirmed add: %d %v", code, out)
	}
	if n := machines(); n != before+1 {
		t.Errorf("%d machines, want %d", n, before+1)
	}
}
