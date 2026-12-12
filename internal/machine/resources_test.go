package machine

import "testing"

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
