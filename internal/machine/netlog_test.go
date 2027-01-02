package machine

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A refused batch takes only itself; one without an answer is sent again with its id, before
// those after it.
func TestNetLogBatches(t *testing.T) {
	answer := []int{204, 400, 503, 204}
	var ids []string
	lines := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b core.NetBatch
		_ = json.NewDecoder(r.Body).Decode(&b)
		code := 204
		if len(answer) > 0 {
			code, answer = answer[0], answer[1:]
		}
		ids = append(ids, b.ID)
		if code == 204 {
			lines += len(b.Lines)
		}
		w.WriteHeader(code)
	}))
	defer s.Close()
	a := &Agent{server: s.URL, client: s.Client()}
	for i := range 3500 {
		a.netLogger("t1")(store.NetLine{TS: 1, Last: 2, Via: core.ViaContainer, Host: fmt.Sprintf("h%d.example", i), Port: 443, Outcome: "ok", N: 1})
	}
	a.sendNetLog(context.Background())
	if len(ids) != 3 || lines != 1000 {
		t.Fatalf("%d posts, %d lines", len(ids), lines)
	}
	a.sendNetLog(context.Background())
	if len(ids) != 5 || ids[2] != ids[3] || ids[3] == ids[4] || lines != 2500 || len(a.netUnsent) != 0 {
		t.Errorf("%v: %d lines, %d waiting", ids, lines, len(a.netUnsent))
	}
}
