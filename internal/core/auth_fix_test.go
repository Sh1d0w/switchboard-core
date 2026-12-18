package core

import (
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// newAuthEngine is a test engine with device auth initialised (a new install: locked).
func newAuthEngine(t *testing.T) (*Engine, *AuthManager) {
	t.Helper()
	e := newTestEngine(t)
	a, err := e.InitAuth("", "", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	return e, a
}

// A device is marked seen on a lookup the cache didn't answer too: a device whose requests come
// further apart than the cache's window (a phone holding only its stream, a CLI) was never
// marked seen, because only a cache hit touched it.
func TestVerifyDeviceTouchesOnCacheMiss(t *testing.T) {
	e, a := newAuthEngine(t)
	tok := NewDeviceToken()
	d, err := e.Store().CreateAuthDevice(store.NewID("dev"), "phone", "android", "device", nil, store.AuthTokenHash(tok))
	if err != nil {
		t.Fatal(err)
	}
	if d.LastSeen != 0 {
		t.Fatalf("a new device is seen already: %d", d.LastSeen)
	}
	if _, err := a.VerifyDevice(tok); err != nil { // the first lookup: a miss
		t.Fatal(err)
	}
	got, err := e.Store().AuthDevice(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.LastSeen == 0 {
		t.Error("a lookup that missed the cache didn't mark the device seen")
	}
}

// SetGrace drops the cached mode instead of extending it: a mode changed on the server's shell
// shows at the next read, not a cache window later.
func TestSetGraceDropsTheModeCache(t *testing.T) {
	e, a := newAuthEngine(t)
	if err := a.SetMode(AuthModeGrace); err != nil {
		t.Fatal(err)
	}
	if a.Mode() != AuthModeGrace {
		t.Fatal("mode not grace")
	}
	// the server's shell enforces (another process: the store only)
	if err := e.Store().SetSetting(store.AuthModeKey, AuthModeEnforced); err != nil {
		t.Fatal(err)
	}
	if err := a.SetGrace("2099-01-01"); err != nil {
		t.Fatal(err)
	}
	if got := a.Mode(); got != AuthModeEnforced {
		t.Errorf("mode after SetGrace: %s, want enforced (the store's, read again)", got)
	}
}

// Changed wakes the streams' re-check on every device change and every mode change made here.
func TestAuthChangedBroadcasts(t *testing.T) {
	_, a := newAuthEngine(t)
	wait := func(ch <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
			t.Errorf("%s didn't wake Changed", what)
		}
	}
	ch := a.Changed()
	a.InvalidateDeviceCache()
	wait(ch, "a device change")
	ch = a.Changed()
	if err := a.SetMode(AuthModeEnforced); err != nil {
		t.Fatal(err)
	}
	wait(ch, "a mode change")
	ch = a.Changed()
	select {
	case <-ch:
		t.Error("Changed fired with nothing changed")
	default:
	}
}

func TestValidDeviceToken(t *testing.T) {
	if !ValidDeviceToken(NewDeviceToken()) {
		t.Error("a minted token isn't valid")
	}
	for _, s := range []string{"", "sbd_", "sbd_deadbeef", "sbd_" + strings.Repeat("A", 64), "sbm_" + strings.Repeat("a", 64), "sbd_" + strings.Repeat("a", 65)} {
		if ValidDeviceToken(s) {
			t.Errorf("ValidDeviceToken(%q) = true", s)
		}
	}
}

// The last Owner is never revoked or demoted, and the count is taken in the change's own
// transaction: two Owners demoting each other at once leave one Owner, not none.
func TestLastOwnerIsKept(t *testing.T) {
	e, a := newAuthEngine(t)
	st := e.Store()
	o1, err := st.CreateAuthDevice(store.NewID("dev"), "o1", "test", "owner", []string{"approve"}, store.AuthTokenHash(NewDeviceToken()))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.RevokeDevice(o1.ID, "", true); !errors.Is(err, store.ErrLastOwner) {
		t.Fatalf("revoking the only Owner: %v, want ErrLastOwner", err)
	}
	dev := "device"
	if _, _, err := st.UpdateAuthDevice(o1.ID, nil, nil, &dev, nil, true); !errors.Is(err, store.ErrLastOwner) {
		t.Fatalf("demoting the only Owner: %v, want ErrLastOwner", err)
	}
	if d, _ := st.AuthDevice(o1.ID); d == nil || !d.IsOwner() || d.RevokedAt != 0 {
		t.Fatalf("the refused change changed the Owner: %+v", d)
	}
	o2, err := st.CreateAuthDevice(store.NewID("dev"), "o2", "test", "owner", nil, store.AuthTokenHash(NewDeviceToken()))
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, id := range []string{o1.ID, o2.ID} {
		wg.Add(1)
		go func(i int, id string) {
			defer wg.Done()
			_, _, errs[i] = st.UpdateAuthDevice(id, nil, nil, &dev, nil, true)
		}(i, id)
	}
	wg.Wait()
	n, err := st.CountAuthOwners()
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("two Owners demoting each other at once left %d Owners (%v), want 1", n, errs)
	}
}

// Recover revokes every device in one transaction, through the same leftovers rule a single
// revoke uses: the cards and issued tokens alive on the devices die with them.
func TestRevokeAllDevicesEndsLeftovers(t *testing.T) {
	e, _ := newAuthEngine(t)
	st := e.Store()
	o, err := st.CreateAuthDevice(store.NewID("dev"), "o", "test", "owner", nil, store.AuthTokenHash(NewDeviceToken()))
	if err != nil {
		t.Fatal(err)
	}
	pending, err := st.CreateAuthConfirmation(store.NewID("cf"), o.ID, "p", "POST", "/api/v1/restore", "x", 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	issued := store.NewID("cf")
	if err := st.IssueConfirmation(issued, o.ID, "p", "POST", "/api/v1/restore", "x", store.AuthTokenHash(NewDeviceToken())); err != nil {
		t.Fatal(err)
	}
	n, err := st.RevokeAllDevices()
	if err != nil || n != 1 {
		t.Fatalf("RevokeAllDevices: %d %v", n, err)
	}
	for _, id := range []string{pending.ID, issued} {
		c, err := st.AuthConfirmation(id)
		if err != nil {
			t.Fatal(err)
		}
		if c.Status != "denied" {
			t.Errorf("card %s after recover: %s, want denied", id, c.Status)
		}
	}
}

// A device change is decided on the device as it was read (does taking this away need a
// confirmation?): one that changed in between — promoted while a demotion decided on a
// Device-scope device was on its way — is a conflict, and nothing is changed.
func TestUpdateAuthDeviceRefusesAStaleRead(t *testing.T) {
	e, _ := newAuthEngine(t)
	st := e.Store()
	if _, err := st.CreateAuthDevice(store.NewID("dev"), "o1", "test", "owner", nil, store.AuthTokenHash(NewDeviceToken())); err != nil {
		t.Fatal(err)
	}
	d, err := st.CreateAuthDevice(store.NewID("dev"), "phone", "test", "device", nil, store.AuthTokenHash(NewDeviceToken()))
	if err != nil {
		t.Fatal(err)
	}
	seen, err := st.AuthDevice(d.ID) // read while it is a Device-scope device: no confirmation needed
	if err != nil {
		t.Fatal(err)
	}
	owner, dev := "owner", "device"
	if _, _, err := st.UpdateAuthDevice(d.ID, seen, nil, &owner, nil, false); err != nil {
		t.Fatalf("promoting on a fresh read: %v", err)
	}
	if _, _, err := st.UpdateAuthDevice(d.ID, seen, nil, &dev, nil, false); !errors.Is(err, store.ErrDeviceChanged) || !errors.Is(err, store.ErrConflict) {
		t.Fatalf("demoting on a read from before the promotion: %v, want ErrDeviceChanged (a conflict)", err)
	}
	if got, _ := st.AuthDevice(d.ID); got == nil || !got.IsOwner() {
		t.Fatalf("the refused change changed the device: %+v", got)
	}
	// capabilities count too: approve given in between
	seen, _ = st.AuthDevice(d.ID)
	caps := []string{"approve"}
	if _, _, err := st.UpdateAuthDevice(d.ID, seen, nil, nil, &caps, false); err != nil {
		t.Fatalf("giving approve on a fresh read: %v", err)
	}
	none := []string{}
	if _, _, err := st.UpdateAuthDevice(d.ID, seen, nil, nil, &none, false); !errors.Is(err, store.ErrDeviceChanged) {
		t.Fatalf("dropping caps on a read from before approve was given: %v, want ErrDeviceChanged", err)
	}
	if got, _ := st.AuthDevice(d.ID); got == nil || !got.CanApprove() {
		t.Fatalf("the refused change dropped approve: %+v", got)
	}
}
