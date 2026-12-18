package core

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Machine token rotation (protocol 6): a token's 90 days, hello says rotate_required before
// they're up, a route answers the rotation header in the 30-day grace while hello and the
// rotation itself still work, and past the grace only the Owner's rotate or re-enrol does.
// A rotation carries the id it started with (rotation_id): a retry — same id, even on the
// token the rotation replaced — gets the same token; any other id is refused while one is
// in flight; and a token that isn't due doesn't rotate on its own.
func TestMachineTokenRotation(t *testing.T) {
	dir := t.TempDir()
	e, _ := plane(t, dir)
	m, tok, err := e.CreateMachine("box", nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	age := func(d time.Duration) {
		t.Helper()
		db, err := sql.Open("sqlite", dir+"/switchboard.db")
		if err != nil {
			t.Fatal(err)
		}
		_, err = db.Exec(`UPDATE machines SET token_issued=? WHERE id=?`, time.Now().Add(-d).UnixMilli(), m.ID)
		db.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	// the rotation window is real time; age its clock so a later rotation isn't refused as
	// "a rotation is in flight" (the machine would have waited 10 minutes for real)
	windowPassed := func() {
		t.Helper()
		db, err := sql.Open("sqlite", dir+"/switchboard.db")
		if err != nil {
			t.Fatal(err)
		}
		_, err = db.Exec(`UPDATE machines SET token_pending_at=? WHERE id=?`, time.Now().Add(-11*time.Minute).UnixMilli(), m.ID)
		db.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	call := func(method, path, token, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		e.MachineAPI().ServeHTTP(rec, req)
		return rec
	}
	helloBody := func() string {
		b, _ := json.Marshal(map[string]any{"info": map[string]any{"version": Version, "build": Build, "arch": runtime.GOARCH}, "boot": "b1"})
		return string(b)
	}
	hello := func(token string) *httptest.ResponseRecorder {
		return call("POST", "/machine/v1/hello", token, helloBody())
	}
	rotate := func(token, rotationID string) (string, int) {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"rotation_id": rotationID, "boot": "b1"})
		rec := call("POST", "/machine/v1/token/rotate", token, string(body))
		var out struct {
			Token string `json:"token"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out.Token, rec.Code
	}

	// a fresh machine: hello works and says nothing about rotating (its 90 days start here)
	rec := hello(tok)
	if rec.Code != 200 {
		t.Fatalf("hello: %d %s", rec.Code, rec.Body)
	}
	var out struct {
		RotateRequired bool `json:"rotate_required"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out.RotateRequired {
		t.Fatal("a fresh machine's hello says rotate_required")
	}

	// a token that isn't due doesn't rotate on its own (a theft signal: refused)
	if _, c := rotate(tok, "rot-early"); c != http.StatusForbidden {
		t.Fatalf("rotating a token that isn't due: %d, want 403", c)
	}
	// the rotation carries no id: refused
	rec = call("POST", "/machine/v1/token/rotate", tok, "{}")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("rotating without a rotation id: %d, want 400", rec.Code)
	}

	// nearing expiry (within the week before): hello says rotate, and the rotation gives a
	// new token — a retry within the window gets the same one, and the old one serves hello
	// and the rotation meanwhile (nothing else)
	age(84 * 24 * time.Hour)
	rec = hello(tok)
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != 200 || !out.RotateRequired {
		t.Fatalf("hello near expiry: %d %s", rec.Code, rec.Body)
	}
	t1, c := rotate(tok, "rot-a")
	if c != 200 || !strings.HasPrefix(t1, "sbm_") || t1 == tok {
		t.Fatalf("rotate: %d %q", c, t1)
	}
	// the retry of the answer that was lost: the machine still carries the replaced token
	// (it never saw the new one) and asks again with the id it started with
	if t2, c := rotate(tok, "rot-a"); c != 200 || t2 != t1 {
		t.Fatalf("a retry within the window got a different token: %d %q", c, t2)
	}
	// the replaced token inside its window: hello says rotate (the machine missed the new one)
	rec = hello(tok)
	if rec.Code != 200 {
		t.Fatalf("the replaced token stopped working inside its window: %d", rec.Code)
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if !out.RotateRequired {
		t.Fatal("hello on a replaced token doesn't say rotate_required")
	}
	// a thief holding the replaced one can't follow the machine's rotations: a different id
	// while one is in flight is refused
	if _, c := rotate(tok, "rot-thief"); c != http.StatusConflict {
		t.Fatalf("rotating with another id while one is in flight: %d, want 409", c)
	}
	// the replaced token serves nothing but hello and the rotation
	if rec := call("POST", "/machine/v1/resources", tok, "{}"); rec.Code != 403 || rec.Header().Get(MachineRotateHeader) != "1" {
		t.Fatalf("another route on the replaced token: %d (header %q)", rec.Code, rec.Header().Get(MachineRotateHeader))
	}
	if rec := hello(t1); rec.Code != 200 {
		t.Fatalf("the new token: %d", rec.Code)
	}
	// its first use blanked the sealed copy: the replaced token's retry gets nothing now, and
	// a thief's rotation on it is refused as on a replaced token
	if _, c := rotate(tok, "rot-a"); c != http.StatusConflict {
		t.Fatalf("a retry on the replaced token after the new one was used: %d, want 409", c)
	}

	// in the grace (90–120 days): hello and the rotation still work, every other route
	// answers the rotation header
	windowPassed() // the machine would have waited the window out for real
	age(91 * 24 * time.Hour)
	rec = hello(t1)
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != 200 || !out.RotateRequired {
		t.Fatalf("hello in the grace: %d %s", rec.Code, rec.Body)
	}
	rec = call("POST", "/machine/v1/resources", t1, "{}")
	if rec.Code != 403 || rec.Header().Get(MachineRotateHeader) != "1" {
		t.Fatalf("a route in the grace: %d (header %q)", rec.Code, rec.Header().Get(MachineRotateHeader))
	}
	graceTok, c := rotate(t1, "rot-b")
	if c != 200 || graceTok == "" {
		t.Fatalf("the rotation in the grace: %d", c)
	}
	if rec := hello(graceTok); rec.Code != 200 {
		t.Fatalf("the token rotated out of the grace: %d", rec.Code)
	}

	// past the grace (120 days): nothing works, not even the rotation — the Owner's rotate
	// (or re-enrol) is the way back. An Owner's rotation ends the old token at once: the
	// machine has to pick the new one up.
	age(121 * 24 * time.Hour)
	owned, rerr := e.RotateMachineToken(m.ID)
	if rerr != nil || !strings.HasPrefix(owned, "sbm_") {
		t.Fatalf("the Owner's rotate: %v", rerr)
	}
	rec = hello(graceTok)
	if rec.Code != 401 {
		t.Fatalf("a token past the grace, after the Owner's rotate: %d %s", rec.Code, rec.Body)
	}
	if _, c := rotate(graceTok, "rot-c"); c != 401 {
		t.Fatalf("the rotation past the grace: %d", c)
	}
	if rec := hello(owned); rec.Code != 200 {
		t.Fatalf("the Owner's token: %d", rec.Code)
	}

	// "this machine" enrols without a token: it gets none
	if _, err := e.RotateMachineToken(store.LocalMachine); err == nil {
		t.Fatal("this machine was given a token")
	}
}

// The token format every side checks strictly: sbm_ + 64 hex, and a rotation id's shape.
func TestMachineTokenShape(t *testing.T) {
	if !ValidMachineToken("sbm_" + strings.Repeat("a", 64)) {
		t.Fatal("a well-formed token was refused")
	}
	for _, bad := range []string{
		"", "sbm_", "sbm_short", "sbm_" + strings.Repeat("a", 63), "sbm_" + strings.Repeat("a", 65),
		"sbm_" + strings.Repeat("g", 64), "sbm_" + strings.Repeat("A", 64),
		"sbd_" + strings.Repeat("a", 64), "sbm_" + strings.Repeat("a", 63) + "\n",
	} {
		if ValidMachineToken(bad) {
			t.Errorf("%q passed the shape check", bad)
		}
	}
	if !ValidRotationID("abc-123_XYZ") || ValidRotationID("") || ValidRotationID(strings.Repeat("x", 65)) || ValidRotationID("has space") || ValidRotationID("a\nb") {
		t.Error("the rotation id's shape check is wrong")
	}
}

// tokenRig is a control plane with one machine, and the calls the token tests make.
type tokenRig struct {
	t   *testing.T
	e   *Engine
	dir string
	m   *store.Machine
	tok string
}

func newTokenRig(t *testing.T) *tokenRig {
	t.Helper()
	dir := t.TempDir()
	e, _ := plane(t, dir)
	m, tok, err := e.CreateMachine("box", nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	return &tokenRig{t: t, e: e, dir: dir, m: m, tok: tok}
}

// exec runs SQL on the control plane's database (to age a clock the way time would).
func (g *tokenRig) exec(q string, args ...any) {
	g.t.Helper()
	db, err := sql.Open("sqlite", g.dir+"/switchboard.db")
	if err != nil {
		g.t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(q, args...); err != nil {
		g.t.Fatal(err)
	}
}

func (g *tokenRig) pending() string {
	g.t.Helper()
	db, err := sql.Open("sqlite", g.dir+"/switchboard.db")
	if err != nil {
		g.t.Fatal(err)
	}
	defer db.Close()
	var v string
	if err := db.QueryRow(`SELECT token_pending FROM machines WHERE id=?`, g.m.ID).Scan(&v); err != nil {
		g.t.Fatal(err)
	}
	return v
}

func (g *tokenRig) age(d time.Duration) {
	g.t.Helper()
	g.exec(`UPDATE machines SET token_issued=? WHERE id=?`, time.Now().Add(-d).UnixMilli(), g.m.ID)
}

func (g *tokenRig) call(method, path, token, body string) *httptest.ResponseRecorder {
	g.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	g.e.MachineAPI().ServeHTTP(rec, req)
	return rec
}

func (g *tokenRig) hello(token, version string) *httptest.ResponseRecorder {
	b, _ := json.Marshal(map[string]any{"info": map[string]any{"version": version, "build": Build, "arch": runtime.GOARCH}, "boot": "b1"})
	return g.call("POST", "/machine/v1/hello", token, string(b))
}

func (g *tokenRig) rotate(token, rotationID string) (string, int) {
	g.t.Helper()
	body, _ := json.Marshal(map[string]string{"rotation_id": rotationID, "boot": "b1"})
	rec := g.call("POST", "/machine/v1/token/rotate", token, string(body))
	var out struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return out.Token, rec.Code
}

// tokenNotices are the open inbox notices that someone else may hold this machine's token.
func (g *tokenRig) tokenNotices() int {
	g.t.Helper()
	items, err := g.e.Store().Inbox(true)
	if err != nil {
		g.t.Fatal(err)
	}
	n := 0
	for _, it := range items {
		var b map[string]string
		_ = json.Unmarshal([]byte(it.Body), &b)
		if it.Kind == "resource" && b["action"] == "resource_notice" && b["machine_id"] == g.m.ID && b["kind"] == machineNoticeKind && b["cause"] == machineNoticeCause {
			n++
		}
	}
	return n
}

// Review finding 18: a rotation's sealed token is blanked at the new token's first use (any
// route), and the periodic housekeeping blanks one whose window passed unused; an Owner's
// rotation never stores one.
func TestMachineTokenPendingBlankedOnUse(t *testing.T) {
	g := newTokenRig(t)
	g.age(85 * 24 * time.Hour)
	t1, c := g.rotate(g.tok, "rot-a")
	if c != 200 {
		t.Fatalf("rotate: %d", c)
	}
	if g.pending() == "" {
		t.Fatal("the rotation kept no copy for a retry")
	}
	// the replaced token's hello doesn't blank it (its retry still needs it)
	if rec := g.hello(g.tok, Version); rec.Code != 200 {
		t.Fatalf("hello on the replaced token: %d", rec.Code)
	}
	if g.pending() == "" {
		t.Fatal("the replaced token's request blanked the copy its retry needs")
	}
	// the new token's first request, whichever route: blanked
	if rec := g.call("POST", "/machine/v1/bye", t1, `{"boot":"b0"}`); rec.Code >= 300 {
		t.Fatalf("the new token's first request: %d %s", rec.Code, rec.Body)
	}
	if g.pending() != "" {
		t.Fatal("the new token's first use left its sealed copy in the database")
	}
	// a window that passes unused: the housekeeping sweep blanks it (not just a start)
	g.age(85 * 24 * time.Hour)
	if _, c := g.rotate(t1, "rot-b"); c != 200 {
		t.Fatalf("the second rotation: %d", c)
	}
	g.exec(`UPDATE machines SET token_pending_at=? WHERE id=?`, time.Now().Add(-11*time.Minute).UnixMilli(), g.m.ID)
	g.e.authHousekeeping()
	if g.pending() != "" {
		t.Fatal("the housekeeping left a sealed token past its window")
	}
	// an Owner's rotation stores none (no machine asked for it: nothing could fetch it)
	if _, err := g.e.RotateMachineToken(g.m.ID); err != nil {
		t.Fatal(err)
	}
	if g.pending() != "" {
		t.Fatal("an Owner's rotation kept its token in the database")
	}
}

// Review finding 19: a refused rotation on a replaced token — a thief that rotated first, or
// the machine after one — reaches the Owner as an inbox notice (once, while it lasts), and the
// Owner's rotation settles it.
func TestMachineRotationRefusalTellsOwner(t *testing.T) {
	g := newTokenRig(t)
	g.age(85 * 24 * time.Hour)
	// the thief, holding the token, rotates first
	stolen, c := g.rotate(g.tok, "rot-thief")
	if c != 200 || stolen == "" {
		t.Fatalf("the first rotation: %d", c)
	}
	if g.tokenNotices() != 0 {
		t.Fatal("a notice for a rotation that went through")
	}
	// the real machine's own rotation, on the replaced token, with its own id: refused, and
	// the Owner is told
	if _, c := g.rotate(g.tok, "rot-machine"); c != http.StatusConflict {
		t.Fatalf("the machine's rotation after the thief's: %d, want 409", c)
	}
	if n := g.tokenNotices(); n != 1 {
		t.Fatalf("the Owner's notices: %d, want 1", n)
	}
	// once the thief uses its token, the replaced one is refused too — and the notice isn't
	// repeated while the first is open
	if rec := g.hello(stolen, Version); rec.Code != 200 {
		t.Fatalf("the thief's hello: %d", rec.Code)
	}
	if _, c := g.rotate(g.tok, "rot-machine"); c != http.StatusConflict {
		t.Fatalf("a rotation on a replaced token after the new one was used: %d, want 409", c)
	}
	if n := g.tokenNotices(); n != 1 {
		t.Fatalf("the Owner's notices after a second refusal: %d, want 1", n)
	}
	// the Owner rotates: the notice is settled, and the thief's token is dead
	if _, err := g.e.RotateMachineToken(g.m.ID); err != nil {
		t.Fatal(err)
	}
	if n := g.tokenNotices(); n != 0 {
		t.Fatalf("the notice outlived the Owner's rotation: %d", n)
	}
	if rec := g.hello(stolen, Version); rec.Code != 401 {
		t.Fatalf("the thief's token after the Owner's rotation: %d", rec.Code)
	}
}

// Review finding 19: two rotations racing with different ids can't both issue (the checks and
// the issue are one locked step): one gets a token, the other 409, and the token that won is
// the machine's.
func TestMachineRotationsDontBothIssue(t *testing.T) {
	g := newTokenRig(t)
	g.age(85 * 24 * time.Hour)
	const n = 8
	type res struct {
		tok  string
		code int
	}
	out := make(chan res, n)
	for i := 0; i < n; i++ {
		go func(i int) {
			tok, c := g.rotate(g.tok, fmt.Sprintf("rot-%d", i))
			out <- res{tok, c}
		}(i)
	}
	var won []string
	for i := 0; i < n; i++ {
		r := <-out
		switch r.code {
		case 200:
			won = append(won, r.tok)
		case http.StatusConflict:
		default:
			t.Errorf("a racing rotation: %d", r.code)
		}
	}
	if len(won) != 1 {
		t.Fatalf("%d racing rotations issued a token, want 1", len(won))
	}
	if rec := g.hello(won[0], Version); rec.Code != 200 {
		t.Fatalf("the winning token: %d", rec.Code)
	}
}

// Review finding 24: an Owner's rotation that lands after a request's token lookup and before
// its registration doesn't miss it: the request is checked again and refused, on the machine
// API and on the gate the binary routes use (rotation true) alike.
func TestMachineGateRechecksAfterOwnerRotation(t *testing.T) {
	g := newTokenRig(t)
	if rec := g.hello(g.tok, Version); rec.Code != 200 {
		t.Fatalf("hello: %d", rec.Code)
	}
	rotateOnce := func() {
		var once sync.Once
		machineGateHook = func() {
			once.Do(func() {
				if _, err := g.e.RotateMachineToken(g.m.ID); err != nil {
					t.Error(err)
				}
			})
		}
	}
	t.Cleanup(func() { machineGateHook = nil })
	rotateOnce()
	// (a version mismatch: the hello would otherwise answer 409 and change nothing)
	if rec := g.hello(g.tok, "not-"+Version); rec.Code != 401 {
		t.Fatalf("a request whose token was rotated away mid-check: %d %s, want 401", rec.Code, rec.Body)
	}
	// the gate the binary routes use
	tok, err := g.e.RotateMachineToken(g.m.ID)
	if err != nil {
		t.Fatal(err)
	}
	rotateOnce()
	req := httptest.NewRequest("GET", "/machine/v1/binary.sig", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	if _, _, _, ok := MachineTokenGate(g.e, rec, req, true); ok || rec.Code != 401 {
		t.Fatalf("the binary routes' gate on a token rotated away mid-check: %v %d", ok, rec.Code)
	}
	// with no rotation in the gap, the request is registered, and an Owner's rotation then
	// cancels it
	machineGateHook = nil
	tok, err = g.e.RotateMachineToken(g.m.ID)
	if err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest("GET", "/machine/v1/binary.sig", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	_, r, done, ok := MachineTokenGate(g.e, httptest.NewRecorder(), req, true)
	if !ok {
		t.Fatal("the gate refused a good token")
	}
	defer done()
	if _, err := g.e.RotateMachineToken(g.m.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-r.Context().Done():
	case <-time.After(5 * time.Second):
		t.Fatal("an Owner's rotation didn't end a request open on the old token")
	}
}

// Review finding 26: an outdated machine whose token is due (or in its grace) is told so on
// its hello's 409 — a newer agent rotates first — and its rotation works there.
func TestMachineOutdatedHelloSaysRotate(t *testing.T) {
	g := newTokenRig(t)
	g.age(91 * 24 * time.Hour)
	rec := g.hello(g.tok, "not-"+Version)
	if rec.Code != http.StatusConflict || rec.Header().Get(MachineRotateHeader) != "1" {
		t.Fatalf("an outdated hello in the grace: %d (header %q)", rec.Code, rec.Header().Get(MachineRotateHeader))
	}
	t1, c := g.rotate(g.tok, "rot-a")
	if c != 200 {
		t.Fatalf("the outdated machine's rotation: %d", c)
	}
	// rotated: still outdated, no longer due
	rec = g.hello(t1, "not-"+Version)
	if rec.Code != http.StatusConflict || rec.Header().Get(MachineRotateHeader) != "" {
		t.Fatalf("an outdated hello after the rotation: %d (header %q)", rec.Code, rec.Header().Get(MachineRotateHeader))
	}
	// a fresh token's outdated hello doesn't say rotate
	_, tok2, err := g.e.CreateMachine("box2", nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	if rec := g.hello(tok2, "not-"+Version); rec.Code != http.StatusConflict || rec.Header().Get(MachineRotateHeader) != "" {
		t.Fatalf("a fresh outdated hello: %d (header %q)", rec.Code, rec.Header().Get(MachineRotateHeader))
	}
}

// A refused rotation is recorded once a minute per reason, not once per request: whoever
// holds a machine's token can't flood the audit (its view is bounded) with refusals, or raise
// the notice again each time the Owner closes it. The Owner's rotation starts it over.
func TestMachineRotationRefusalsAreRecordedOnce(t *testing.T) {
	g := newTokenRig(t)
	refusals := func() int {
		t.Helper()
		entries, err := g.e.st.AuthAudit(500)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, a := range entries {
			if a.DeviceID == g.m.ID && a.Outcome == "refused" {
				n++
			}
		}
		return n
	}
	// a token that isn't due, asked for again and again
	for i := 0; i < 5; i++ {
		if _, c := g.rotate(g.tok, "rot-early"); c != http.StatusForbidden {
			t.Fatalf("a rotation that isn't due: %d, want 403", c)
		}
	}
	if n := refusals(); n != 1 {
		t.Fatalf("audit rows for five refusals of one kind: %d, want 1", n)
	}
	if n := g.tokenNotices(); n != 1 {
		t.Fatalf("the Owner's notices: %d, want 1", n)
	}
	// the Owner rotates: the notice is settled, and the next refusal is told at once
	tok, err := g.e.RotateMachineToken(g.m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if n := g.tokenNotices(); n != 0 {
		t.Fatalf("the notice outlived the Owner's rotation: %d", n)
	}
	if _, c := g.rotate(tok, "rot-early-2"); c != http.StatusForbidden {
		t.Fatalf("a rotation of the Owner's new token: %d, want 403", c)
	}
	if n := refusals(); n != 2 {
		t.Fatalf("audit rows after the Owner's rotation and a new refusal: %d, want 2", n)
	}
	if n := g.tokenNotices(); n != 1 {
		t.Fatalf("the notice for a refusal after the Owner's rotation: %d, want 1", n)
	}
}
