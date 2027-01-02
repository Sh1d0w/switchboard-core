package machine

import (
	"context"
	"log"
	"net/http"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// This machine's chats' net log (core/netlog.go): folded here, sent in batches. While the
// control plane doesn't answer, a chat's batches wait with their ids and the rest keep folding.

func (a *Agent) netLogger(thread string) func(store.NetLine) {
	return func(l store.NetLine) { a.netlog.Add(thread, l) }
}

// runNetLog sends the lines every few seconds until ctx ends.
func (a *Agent) runNetLog(ctx context.Context) {
	t := time.NewTicker(core.NetLogEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.sendNetLog(ctx)
		}
	}
}

func (a *Agent) sendNetLog(ctx context.Context) {
	a.netMu.Lock()
	defer a.netMu.Unlock()
	for _, id := range a.netlog.Chats() {
		if a.netUnsent[id] == nil {
			if a.netUnsent == nil {
				a.netUnsent = map[string][]*core.NetBatch{}
			}
			a.netUnsent[id] = core.NetBatches(a.netlog.Take(id), randomID)
		}
	}
	for id, bs := range a.netUnsent {
		for len(bs) > 0 {
			if !a.sendNetBatch(ctx, id, bs[0]) {
				return // (the control plane doesn't answer: all of them next time)
			}
			bs = bs[1:]
			a.netUnsent[id] = bs
		}
		delete(a.netUnsent, id)
	}
}

// sendNetBatch tells whether the control plane answered, whatever it said.
func (a *Agent) sendNetBatch(ctx context.Context, id string, b *core.NetBatch) bool {
	pctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	b.SentAt = time.Now().UnixMilli()
	status, _, err := a.post(pctx, "/machine/v1/t/"+id+"/netlog", b, nil)
	switch {
	case err == nil:
	case status == http.StatusNotFound || status == http.StatusGone || status == http.StatusBadRequest:
		// (an older control plane, or a chat that's gone or moved)
		log.Printf("chat %s: its net log wasn't taken: %v", id, err)
	default:
		return false
	}
	return true
}
