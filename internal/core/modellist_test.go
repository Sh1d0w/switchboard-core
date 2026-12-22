package core

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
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
	if err := e.DeleteProvider(pv.ID); err != nil || modelsEvents(sub.C, pv.ID) != 1 {
		t.Errorf("a provider removed: %v, or not heard", err)
	}
	// a listing that ends after its provider went leaves no models behind
	if err := e.st.SyncModels(pv.ID, []string{"gpt-6"}, nil); err == nil || len(e.ProviderModels(pv.ID)) != 0 {
		t.Errorf("models of a removed provider: %v", err)
	}
}
