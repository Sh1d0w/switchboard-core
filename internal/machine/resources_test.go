package machine

import (
	"testing"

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
