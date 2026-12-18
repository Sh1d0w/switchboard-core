package api

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// streamEvents opens /stream for token and sends each event's JSON (after "ready") on the channel.
func streamEvents(t *testing.T, srv *httptest.Server, token string) <-chan map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/api/v1/stream?since=0", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { res.Body.Close() })
	if res.StatusCode != 200 {
		t.Fatalf("stream: %d", res.StatusCode)
	}
	sc := bufio.NewScanner(res.Body)
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), "event: ready") {
			break
		}
	}
	out := make(chan map[string]any, 64)
	go func() {
		defer close(out)
		for sc.Scan() {
			if b, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				var ev map[string]any
				if json.Unmarshal([]byte(b), &ev) == nil {
					out <- ev
				}
			}
		}
	}()
	return out
}

// nextConfirmation waits for the next auth_confirmation event (nil: none within wait).
func nextConfirmation(ch <-chan map[string]any, wait time.Duration) map[string]any {
	timeout := time.After(wait)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return nil
			}
			if ev["type"] == "auth_confirmation" {
				p, _ := ev["payload"].(map[string]any)
				return p
			}
		case <-timeout:
			return nil
		}
	}
}

// confirmationOf waits for the next auth_confirmation event about card id (others skipped).
func confirmationOf(ch <-chan map[string]any, id string, wait time.Duration) map[string]any {
	end := time.Now().Add(wait)
	for time.Now().Before(end) {
		p := nextConfirmation(ch, time.Until(end))
		if p == nil || p["id"] == id {
			return p
		}
	}
	return nil
}

func waitOwnersOnline(t *testing.T, srv func() int, want int) {
	t.Helper()
	for i := 0; i < 200 && srv() != want; i++ {
		time.Sleep(10 * time.Millisecond)
	}
}

// A card's changes reach the other Owner devices' streams as ids only, never a Device-scope
// phone's; the raise says how many other Owners are online.
func TestConfirmationEventReachesOwnersOnly(t *testing.T) {
	e, h, secret := newAuthTestAPI(t, "")
	owner := claimOwner(t, e, h, secret)
	owner2 := pairDevice(t, e, h, owner, "owner", secret)
	phone := pairDevice(t, e, h, owner, "device", secret)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close) // (after the streams' own cleanups: Close waits for open streams)

	raise := func() (int, map[string]any) {
		return doReq(t, h, "POST", "/api/v1/auth/confirmations", owner,
			fmt.Sprintf(`{"purpose":"restart","method":"POST","path":"/api/v1/server/restart","body_sha256":%q}`, sha("")), nil)
	}
	code, out := raise()
	if code != 201 || out["approvers_online"] != float64(0) {
		t.Fatalf("raise with no other Owner online: %d %v, want approvers_online 0", code, out)
	}
	if exp, _ := out["expires_at"].(float64); exp < float64(time.Now().Add(9*time.Minute).UnixMilli()) {
		t.Errorf("expires_at %v, want ~10 min ahead", out["expires_at"])
	}

	ownerEvents := streamEvents(t, srv, owner2)
	phoneEvents := streamEvents(t, srv, phone)
	selfDevice := deviceIDOf(t, h, owner)
	waitOwnersOnline(t, func() int { return e.Hub().OwnerDevicesOnline(selfDevice) }, 1)

	code, out = raise()
	if code != 201 || out["approvers_online"] != float64(1) {
		t.Fatalf("raise with owner2 online: %d %v, want approvers_online 1", code, out)
	}
	id := out["confirmation_id"].(string)
	p := nextConfirmation(ownerEvents, 5*time.Second)
	if p == nil || p["id"] != id || p["status"] != "pending" {
		t.Fatalf("owner2's event: %v, want {id %s, status pending}", p, id)
	}
	if _, leaked := p["path"]; leaked {
		t.Errorf("the event carries the card's path: %v", p)
	}
	if code, _ := doReq(t, h, "POST", "/api/v1/auth/confirmations/"+id+"/answer", owner2, `{"approve":false}`, nil); code != 200 {
		t.Fatalf("answer: %d", code)
	}
	if p := nextConfirmation(ownerEvents, 5*time.Second); p == nil || p["id"] != id || p["status"] != "denied" {
		t.Errorf("answered event: %v, want denied", p)
	}
	_, out = raise()
	id2 := out["confirmation_id"].(string)
	nextConfirmation(ownerEvents, 5*time.Second)
	if code, _ := doReq(t, h, "DELETE", "/api/v1/auth/confirmations/"+id2, owner, "", nil); code != 200 {
		t.Fatalf("cancel: %d", code)
	}
	if p := nextConfirmation(ownerEvents, 5*time.Second); p == nil || p["id"] != id2 || p["status"] != "cancelled" {
		t.Errorf("cancelled event: %v", p)
	}
	if p := nextConfirmation(phoneEvents, 300*time.Millisecond); p != nil {
		t.Errorf("a Device-scope phone got %v", p)
	}
}

// The approved card running its request is announced too: the modal on another device closes.
func TestConfirmationEventOnUse(t *testing.T) {
	e, h, secret := newAuthTestAPI(t, "")
	owner := claimOwner(t, e, h, secret)
	owner2 := pairDevice(t, e, h, owner, "owner", secret)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close) // (after the streams' own cleanups: Close waits for open streams)
	events := streamEvents(t, srv, owner2)
	_, out := doReq(t, h, "POST", "/api/v1/auth/confirmations", owner,
		fmt.Sprintf(`{"purpose":"t","method":"POST","path":"/api/v1/restore","body_sha256":%q}`, sha("{}")), nil)
	id := out["confirmation_id"].(string)
	nextConfirmation(events, 5*time.Second)
	doReq(t, h, "POST", "/api/v1/auth/confirmations/"+id+"/answer", owner2, `{"approve":true}`, nil)
	nextConfirmation(events, 5*time.Second)
	doReq(t, h, "POST", "/api/v1/restore", owner, "{}", map[string]string{"X-Switchboard-Confirm": id})
	if p := nextConfirmation(events, 5*time.Second); p == nil || p["id"] != id || p["status"] != "used" {
		t.Errorf("used event: %v", p)
	}
}

// The list reports a past-due pending card as expired (and filters by ?status=), and one
// device may have at most three cards waiting.
func TestConfirmationListAndCap(t *testing.T) {
	e, h, secret := newAuthTestAPI(t, "")
	owner := claimOwner(t, e, h, secret)
	dev := deviceIDOf(t, h, owner)
	if _, err := e.Store().CreateAuthConfirmation("cf_old", dev, "old", "POST", "/api/v1/server/restart", "", -time.Minute); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if code, out := doReq(t, h, "POST", "/api/v1/auth/confirmations", owner,
			`{"purpose":"p","method":"POST","path":"/api/v1/server/restart"}`, nil); code != 201 {
			t.Fatalf("raise %d: %d %v", i, code, out)
		}
	}
	if code, out := doReq(t, h, "POST", "/api/v1/auth/confirmations", owner,
		`{"purpose":"p","method":"POST","path":"/api/v1/server/restart"}`, nil); code != http.StatusTooManyRequests {
		t.Errorf("4th waiting card: %d %v, want 429", code, out)
	}
	list := func(q string) []map[string]any {
		req := httptest.NewRequest("GET", "/api/v1/auth/confirmations"+q, nil)
		req.Header.Set("Authorization", "Bearer "+owner)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var cs []map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &cs); err != nil {
			t.Fatalf("list%s: %d %s", q, rec.Code, rec.Body)
		}
		return cs
	}
	for _, c := range list("") {
		if c["id"] == "cf_old" && c["status"] != "expired" {
			t.Errorf("past-due card listed %v, want expired", c["status"])
		}
	}
	if got := list("?status=pending"); len(got) != 3 {
		t.Errorf("?status=pending: %d cards, want 3", len(got))
	}
	if got := list("?status=expired"); len(got) != 1 || got[0]["id"] != "cf_old" || got[0]["status"] != "expired" {
		t.Errorf("?status=expired: %v, want cf_old alone", got)
	}
}

// A device that loses its power takes its waiting cards with it, and the other Owners'
// streams hear each one end (their modals close); a device promoted while its stream is open
// gets the Owner events from then on and counts as an approver.
func TestConfirmationEventsFollowDevicePower(t *testing.T) {
	e, h, secret := newAuthTestAPI(t, "")
	owner := claimOwner(t, e, h, secret)
	owner2 := pairDevice(t, e, h, owner, "owner", secret)
	phone := pairDevice(t, e, h, owner, "device", secret)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close) // (after the streams' own cleanups: Close waits for open streams)
	ownerEvents := streamEvents(t, srv, owner)
	phoneEvents := streamEvents(t, srv, phone)
	o2, phoneID := deviceIDOf(t, h, owner2), deviceIDOf(t, h, phone)
	waitOwnersOnline(t, func() int { return e.Hub().OwnerDevicesOnline(o2) }, 1)

	raise := func(tok string) string {
		code, out := doReq(t, h, "POST", "/api/v1/auth/confirmations", tok,
			`{"purpose":"p","method":"POST","path":"/api/v1/server/restart"}`, nil)
		if code != 201 {
			t.Fatalf("raise: %d %v", code, out)
		}
		return out["confirmation_id"].(string)
	}
	id := raise(owner2)
	nextConfirmation(ownerEvents, 5*time.Second)
	path := "/api/v1/auth/devices/" + o2 + "/revoke"
	tok := secretToken(t, h, secret, "POST", path, "")
	if code, out := doReq(t, h, "POST", path, owner, "", map[string]string{"X-Switchboard-Confirm": tok}); code != 200 {
		t.Fatalf("revoke: %d %v", code, out)
	}
	if p := confirmationOf(ownerEvents, id, 5*time.Second); p == nil || p["status"] != "denied" {
		t.Fatalf("revoked device's card: %v, want denied", p)
	}

	owner3 := pairDevice(t, e, h, owner, "owner", secret)
	id = raise(owner3)
	confirmationOf(ownerEvents, id, 5*time.Second) // (past the pairing's own "used")
	body := `{"scope":"device"}`
	dpath := "/api/v1/auth/devices/" + deviceIDOf(t, h, owner3)
	tok = secretToken(t, h, secret, "PATCH", dpath, body)
	if code, out := doReq(t, h, "PATCH", dpath, owner, body, map[string]string{"X-Switchboard-Confirm": tok}); code != 200 {
		t.Fatalf("demote: %d %v", code, out)
	}
	if p := confirmationOf(ownerEvents, id, 5*time.Second); p == nil || p["status"] != "denied" {
		t.Fatalf("demoted device's card: %v, want denied", p)
	}

	if n := e.Hub().OwnerDevicesOnline(""); n != 1 {
		t.Fatalf("owners online before the promotion: %d, want 1", n)
	}
	body = `{"scope":"owner"}`
	ppath := "/api/v1/auth/devices/" + phoneID
	tok = secretToken(t, h, secret, "PATCH", ppath, body)
	if code, out := doReq(t, h, "PATCH", ppath, owner, body, map[string]string{"X-Switchboard-Confirm": tok}); code != 200 {
		t.Fatalf("promote: %d %v", code, out)
	}
	if n := e.Hub().OwnerDevicesOnline(deviceIDOf(t, h, owner)); n != 1 {
		t.Errorf("approvers online after the promotion: %d, want 1 (the promoted phone's open stream)", n)
	}
	id = raise(owner)
	if p := confirmationOf(phoneEvents, id, 5*time.Second); p == nil {
		t.Errorf("the promoted phone's open stream: %v, want the card's event", p)
	}
}

// Ten parallel raises leave exactly three cards waiting (the cap is one locked step), and the
// pending list isn't cut by the history's 100 rows.
func TestConfirmationCapIsAtomicAndPendingListIsWhole(t *testing.T) {
	e, h, secret := newAuthTestAPI(t, "")
	owner := claimOwner(t, e, h, secret)
	dev := deviceIDOf(t, h, owner)
	codes := make(chan int, 10)
	for i := 0; i < 10; i++ {
		go func() {
			req := httptest.NewRequest("POST", "/api/v1/auth/confirmations", strings.NewReader(`{"purpose":"p","method":"POST","path":"/api/v1/server/restart"}`))
			req.Header.Set("Authorization", "Bearer "+owner)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			codes <- rec.Code
		}()
	}
	made := 0
	for i := 0; i < 10; i++ {
		if <-codes == 201 {
			made++
		}
	}
	if made != 3 {
		t.Errorf("parallel raises made %d cards, want 3", made)
	}
	time.Sleep(2 * time.Millisecond)
	for i := 0; i < 101; i++ {
		if _, err := e.Store().CreateAuthConfirmation(fmt.Sprintf("cf_h%03d", i), dev, "old", "POST", "/x", "", -time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest("GET", "/api/v1/auth/confirmations?status=pending", nil)
	req.Header.Set("Authorization", "Bearer "+owner)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var cs []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &cs); err != nil || len(cs) != 3 {
		t.Errorf("?status=pending under 101 newer expired rows: %d cards (%v), want 3", len(cs), err)
	}
	req = httptest.NewRequest("GET", "/api/v1/auth/confirmations?status=expired", nil)
	req.Header.Set("Authorization", "Bearer "+owner)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if err := json.Unmarshal(rec.Body.Bytes(), &cs); err != nil || len(cs) != 100 {
		t.Errorf("?status=expired under 3 newer pending rows: %d cards (%v), want the latest 100", len(cs), err)
	}
}
