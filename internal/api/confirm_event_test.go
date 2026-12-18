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
	defer srv.Close()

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
	defer srv.Close()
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
}
