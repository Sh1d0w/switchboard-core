package core

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// modelsEvents counts the models events of a provider waiting on sub.
func modelsEvents(c <-chan *store.Event, providerID string) int {
	n := 0
	for len(c) > 0 {
		if ev := <-c; ev.Type == "models" && strings.Contains(string(ev.Payload), providerID) {
			n++
		}
	}
	return n
}

// Every change of the list of models reaches the other apps, which hold a copy of it: a
// provider added (listed or not), refreshed and removed.
func TestModelListChangesAreHeard(t *testing.T) {
	e := newTestEngine(t)
	up := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !up {
			w.WriteHeader(503)
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-6"}]}`))
	}))
	defer srv.Close()
	sub := e.hub.Subscribe("")
	defer e.hub.Unsubscribe(sub)

	pv, err := e.AddProvider("vendor", KindOpenAI, srv.URL+"/v1", "k")
	if err != nil {
		t.Fatal(err)
	}
	if modelsEvents(sub.C, pv.ID) != 1 {
		t.Error("a provider added: not heard")
	}
	if _, err := e.RefreshModels(context.Background(), pv.ID); err == nil || modelsEvents(sub.C, pv.ID) != 0 {
		t.Errorf("a failed refresh (%v) changes nothing", err)
	}
	up = true
	if ms, err := e.RefreshModels(context.Background(), pv.ID); err != nil || len(ms) != 1 || modelsEvents(sub.C, pv.ID) != 1 {
		t.Errorf("a refresh: %v %v", ms, err)
	}
	if _, err := e.DeleteProvider(pv.ID); err != nil || modelsEvents(sub.C, pv.ID) != 1 {
		t.Errorf("a provider removed: %v, or not heard", err)
	}
	// a listing that ends after its provider went leaves no models behind
	if err := e.st.SyncModels(pv.ID, []string{"gpt-6"}, nil); err == nil || len(e.ProviderModels(pv.ID)) != 0 {
		t.Errorf("models of a removed provider: %v", err)
	}
}

// Opening a list of models has the vendors asked again in the background, once in a while: a
// model a vendor added shows without a Refresh, one it dropped stays (a project may be on it).
func TestFreshenModels(t *testing.T) {
	e := newTestEngine(t)
	var asks atomic.Int32
	var body atomic.Value
	body.Store(`{"data":[{"id":"gpt-5"},{"id":"gpt-6"}]}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asks.Add(1)
		if body.Load() == "" {
			w.WriteHeader(503)
			return
		}
		_, _ = w.Write([]byte(body.Load().(string)))
	}))
	defer srv.Close()
	pv, err := e.st.CreateProvider("vendor", KindOpenAI, srv.URL+"/v1", "k")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SyncModels(pv.ID, []string{"gpt-4", "gpt-5"}, nil); err != nil {
		t.Fatal(err)
	}
	names := func() (out []string) {
		for _, m := range e.ProviderModels(pv.ID) {
			out = append(out, m.Name)
		}
		slices.Sort(out)
		return out
	}
	// again: as if the last listing was long ago
	again := func() {
		e.lists.mu.Lock()
		delete(e.lists.asked, pv.ID)
		e.lists.mu.Unlock()
	}
	sub := e.hub.Subscribe("")
	defer e.hub.Unsubscribe(sub)

	e.FreshenModels()
	e.FreshenModels() // (opened again at once)
	waitFor(t, func() bool { return len(names()) == 3 })
	if got := names(); !slices.Equal(got, []string{"gpt-4", "gpt-5", "gpt-6"}) {
		t.Errorf("models %v", got)
	}
	waitFor(t, func() bool { return len(sub.C) > 0 })
	if n := modelsEvents(sub.C, pv.ID); n != 1 || asks.Load() != 1 {
		t.Errorf("%d events, %d listings", n, asks.Load())
	}

	// nothing new: listed, and no app is told
	if again(); !e.lists.due(pv.ID) {
		t.Fatal("not due")
	}
	if err := e.freshenProvider(*pv); err != nil || modelsEvents(sub.C, pv.ID) != 0 {
		t.Errorf("an unchanged list: %v, or an event", err)
	}

	// a listing that fails waits too, and leaves the models alone
	body.Store("")
	again()
	before := asks.Load()
	e.FreshenModels()
	waitFor(t, func() bool { return asks.Load() == before+1 })
	e.FreshenModels()
	if e.lists.due(pv.ID) || len(names()) != 3 {
		t.Errorf("after a failed listing: due again, or models %v", names())
	}

	// a provider removed while it was listed leaves no models
	body.Store(`{"data":[{"id":"gpt-7"}]}`)
	if _, err := e.DeleteProvider(pv.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.freshenProvider(*pv); !errors.Is(err, store.ErrNotFound) || len(names()) != 0 {
		t.Errorf("a removed provider: %v, models %v", err, names())
	}
}

// The kinds with nothing to ask are never asked: OpenRouter's models are the user's choice, a
// Claude subscription's come with the pinned Claude Code.
func TestFreshenModelsLeavesChosenLists(t *testing.T) {
	e := newTestEngine(t)
	for _, k := range []string{KindOpenRouter, KindClaudeSub} {
		pv, err := e.st.CreateProvider(k, k, kinds[k].baseURL, "k")
		if err != nil {
			t.Fatal(err)
		}
		e.FreshenModels()
		if !e.lists.due(pv.ID) {
			t.Errorf("%s was asked", k)
		}
	}
}
