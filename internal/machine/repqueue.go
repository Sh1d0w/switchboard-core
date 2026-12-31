package machine

import (
	"sync"

	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// repLines are what a report tells once, oldest first: resources that went, transcript notes
// and failed preparations (Docker's, Android's, the browser root's).
type repLines struct {
	gone                                 []string
	notes                                []core.ResourceNote
	failed, failedAndroid, failedBrowser []string
}

// then is l followed by next, the newest of each kept within what a report may carry: one
// past that is refused whole, and none after it would ever arrive.
func (l repLines) then(next repLines) repLines {
	return repLines{
		gone:          newest(core.MaxReportGone, l.gone, next.gone),
		notes:         newest(core.MaxReportNotes, l.notes, next.notes),
		failed:        newest(core.MaxReportFailed, l.failed, next.failed),
		failedAndroid: newest(core.MaxReportFailed, l.failedAndroid, next.failedAndroid),
		failedBrowser: newest(core.MaxReportFailed, l.failedBrowser, next.failedBrowser),
	}
}

func newest[T any](n int, a, b []T) []T {
	l := append(a[:len(a):len(a)], b...)
	return l[max(0, len(l)-n):]
}

// repQueue holds the lines until a report brings them.
type repQueue struct {
	mu sync.Mutex
	l  repLines
}

// add queues lines behind those waiting.
func (q *repQueue) add(l repLines) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.l = q.l.then(l)
}

// drain takes what waits, for a report about to go out.
func (q *repQueue) drain() repLines {
	q.mu.Lock()
	defer q.mu.Unlock()
	l := q.l
	q.l = repLines{}
	return l
}

// requeue puts back what a report that failed carried, ahead of what came meanwhile.
func (q *repQueue) requeue(l repLines) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.l = l.then(q.l)
}
