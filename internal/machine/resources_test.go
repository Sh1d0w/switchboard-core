package machine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/chatvm"
	"github.com/Sh1d0w/switchboard-core/internal/chatvm/chatvmtest"
)

// A report that couldn't be sent leaves its notes, gone ids and failures for the next one,
// which must stay within what the control plane takes: the newest are kept.
func TestReportQueuesBounded(t *testing.T) {
	l := make([]int, 0, 250)
	for i := range 250 {
		l = append(l, i)
	}
	if got := lastN(l, maxRepNotes); len(got) != maxRepNotes || got[0] != 150 || got[len(got)-1] != 249 {
		t.Fatalf("%d kept, from %d to %d", len(got), got[0], got[len(got)-1])
	}
	if got := lastN(l[:3], maxRepFailed); len(got) != 3 {
		t.Fatalf("%v", got)
	}
}

// A machine's report carries everything its capability says: the offer of Docker without a
// VM included (the control plane shows it, and the switch, from the report).
func TestReportCarriesOffer(t *testing.T) {
	defer chatvm.SetProbeForTests(chatvm.Capability{Tier: chatvm.TierNone, Reason: "no KVM", Offer: chatvm.TierCompose,
		Docs: chatvm.DocsURL + "#docker-without-a-vm"})()
	m, err := chatvm.New(chatvm.Config{Dir: t.TempDir(), Program: "/bin/true", Units: chatvmtest.New()})
	if err != nil {
		t.Fatal(err)
	}
	a := &Agent{vms: m}
	if d := a.resourceReport().Capability.Docker; d.Tier != chatvm.TierNone || d.Offer != chatvm.TierCompose || d.Docs == "" {
		t.Fatalf("%+v", d)
	}
}

// A report's first act probes both managers, so the reports start only once Run has set both
// (startVMs, startDevices, then startReports). Waiting for a report keeps the agent up until
// that probe has run and the device manager is published: started with the VMs, the first
// report read a.devs while startDevices was still writing it, which -race caught in 4 of 20
// runs of the tests above it on clean master.
func TestTheFirstReportFollowsBothManagers(t *testing.T) {
	hello, reported := make(chan struct{}, 1), make(chan struct{}, 1)
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/machine/v1/hello":
			_ = json.NewEncoder(w).Encode(map[string]string{"machine_id": "mc_0123456789", "name": "box"})
			select {
			case hello <- struct{}{}:
			default:
			}
		case "/machine/v1/resources":
			select {
			case reported <- struct{}{}:
			default:
			}
			w.WriteHeader(http.StatusNoContent)
		default: // (the session's next steps need Docker, which this test has none of)
			http.Error(w, "no", http.StatusNotFound)
		}
	}))
	defer cp.Close()
	t.Setenv("DOCKER_HOST", "unix:///nonexistent")
	a := &Agent{Server: cp.URL, Token: "sbm_x", DataDir: t.TempDir(), RunDir: t.TempDir()}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	select {
	case <-hello:
	case <-time.After(30 * time.Second):
		t.Fatal("no hello")
	}
	a.kickReport() // (a report waits for a change or the minute's tick)
	select {
	case <-reported:
	case <-time.After(30 * time.Second):
		t.Fatal("no resource report")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
