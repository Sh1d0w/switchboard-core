package machine

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A refused batch takes only itself; one the control plane fails on is sent again with its id,
// before those after it, and holds up no other chat's.
func TestNetLogBatches(t *testing.T) {
	answer := []int{204, 400, 503, 204}
	var ids []string
	lines, other := 0, 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b core.NetBatch
		_ = json.NewDecoder(r.Body).Decode(&b)
		if strings.Contains(r.URL.Path, "/t2/") {
			other += len(b.Lines)
			w.WriteHeader(204)
			return
		}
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
	line := func(i int) store.NetLine {
		return store.NetLine{TS: 1, Last: 2, Via: core.ViaContainer, Host: fmt.Sprintf("h%d.example", i), Port: 443, Outcome: "ok", N: 1}
	}
	for i := range 437 {
		a.netLogger("t1")(line(i))
	}
	a.netLogger("t2")(line(0))
	a.sendNetLog(context.Background())
	if len(ids) != 3 || lines != 125 || other != 1 {
		t.Fatalf("%d posts, %d lines, %d of the other chat", len(ids), lines, other)
	}
	a.sendNetLog(context.Background())
	if len(ids) != 5 || ids[2] != ids[3] || ids[3] == ids[4] || lines != 312 || len(a.netUnsent) != 0 {
		t.Errorf("%v: %d lines, %d waiting", ids, lines, len(a.netUnsent))
	}
}
