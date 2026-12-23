package core

import (
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func TestPlanReading(t *testing.T) {
	now := time.Unix(1_798_000_000, 0)
	in := func(d time.Duration) string { return strconv.FormatInt(now.Add(d).Unix(), 10) }
	ms := func(d time.Duration) int64 { return now.Add(d).UnixMilli() }
	const h5, d7 = 5 * time.Hour, 7 * 24 * time.Hour
	five := func(pct float64, limited bool) store.PlanWindow {
		return store.PlanWindow{Key: "5h", UsedPercent: pct, ResetsAt: ms(2 * time.Hour), Length: h5.Milliseconds(), Limited: limited}
	}
	week := store.PlanWindow{Key: "7d", UsedPercent: 63, ResetsAt: ms(40 * time.Hour), Length: d7.Milliseconds()}
	both := map[string]string{"5h-utilization": "0.42", "5h-reset": in(2 * time.Hour), "7d-utilization": "0.63", "7d-reset": in(40 * time.Hour)}
	with := func(over map[string]string) map[string]string {
		m := map[string]string{}
		for k, v := range both {
			m[k] = v
		}
		for k, v := range over {
			m[k] = v
		}
		return m
	}
	for _, c := range []struct {
		name    string
		status  int
		h       map[string]string
		want    []store.PlanWindow
		partial bool
	}{
		{"both", 200, both, []store.PlanWindow{five(42, false), week}, false},
		{"no 5-hour window", 200, map[string]string{"7d-utilization": "0.63", "7d-reset": in(40 * time.Hour)}, []store.PlanWindow{week}, false},
		{"none", 200, nil, nil, true},
		{"not a number", 200, with(map[string]string{"5h-utilization": "soon"}), []store.PlanWindow{week}, false},
		{"NaN and Inf", 200, with(map[string]string{"5h-utilization": "NaN", "7d-utilization": "Inf"}), nil, true},
		{"a percentage, not a fraction", 200, with(map[string]string{"5h-utilization": "42"}), []store.PlanWindow{week}, false},
		{"negative", 200, with(map[string]string{"5h-utilization": "-0.1"}), []store.PlanWindow{week}, false},
		{"a reset that can't be", 200, with(map[string]string{"5h-reset": "17"}), []store.PlanWindow{week}, false},
		{"a reset that isn't a time", 200, with(map[string]string{"5h-reset": "later"}), []store.PlanWindow{week}, false},
		{"over the limit", 200, with(map[string]string{"5h-utilization": "1.04"}), []store.PlanWindow{five(100, false), week}, false},
		{"refused", 429, with(map[string]string{"status": "rejected", "5h-utilization": "1", "representative-claim": "five_hour"}), []store.PlanWindow{five(100, true), week}, false},
		{"refused, the claim only", 429, map[string]string{"status": "rejected", "representative-claim": "five_hour", "reset": in(2 * time.Hour)}, []store.PlanWindow{five(100, true)}, true},
		{"refused by another limit", 429, map[string]string{"status": "rejected", "representative-claim": "seven_day_opus", "reset": in(2 * time.Hour)}, nil, true},
		{"a plain 429", 429, map[string]string{}, nil, true},
		{"overloaded", 529, map[string]string{"representative-claim": "five_hour", "reset": in(2 * time.Hour)}, nil, true},
		{"let through on extra usage", 200, with(map[string]string{"status": "rejected", "5h-utilization": "1", "representative-claim": "five_hour"}), []store.PlanWindow{five(100, false), week}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := http.Header{}
			for k, v := range c.h {
				h.Set("anthropic-ratelimit-unified-"+k, v)
			}
			r, partial, ok := planReading(c.status, h, now)
			if !reflect.DeepEqual(r.Windows, c.want) || ok != (len(c.want) > 0) || partial != c.partial {
				t.Errorf("%+v partial=%v ok=%v", r.Windows, partial, ok)
			}
		})
	}
}

// Replies to a subscription's chat pass through the gateway untouched, whatever their
// headers, and leave the plan's latest limits in the usage report; an API account's don't.
func TestGatewayKeepsPlanLimits(t *testing.T) {
	e := newTestEngine(t)
	status, headers := 200, map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for k, v := range headers {
			w.Header().Set("anthropic-ratelimit-unified-"+k, v)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"type":"message","content":[],"usage":{"input_tokens":10,"output_tokens":2}}`)
	}))
	t.Cleanup(srv.Close)
	claudeSubAddress = func(*store.Provider) error { return nil }
	t.Cleanup(func() { claudeSubAddress = AtVendor })
	_, th := claudeSubChat(t, e, srv.URL+"/v1", "sk-ant-oat01-real", "none")
	gw := newGateway(e, th.ID)
	send := func(code int, h map[string]string, kept func(Plan) bool) (p Plan) {
		t.Helper()
		status, headers = code, h
		rec := httptest.NewRecorder()
		gw.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"claude-sonnet-5-5","messages":[]}`)))
		if rec.Code != code || !strings.Contains(rec.Body.String(), `"input_tokens":10`) {
			t.Fatalf("the reply changed on its way: %d %s", rec.Code, rec.Body)
		}
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) { // (kept beside the reply)
			r, err := e.UsageReport(UsageQuery{Days: 1})
			if err != nil || len(r.Plans) != 1 {
				t.Fatalf("%+v %v", r, err)
			}
			if p = r.Plans[0]; kept(p) || time.Now().After(deadline) {
				return p
			}
		}
	}
	any := func(Plan) bool { return true }
	windows := func(n int) func(Plan) bool { return func(p Plan) bool { return len(p.Windows) == n } }
	in := func(d time.Duration) string { return strconv.FormatInt(time.Now().Add(d).Unix(), 10) }

	if p := send(200, nil, any); p.ReadAt != 0 || len(p.Windows) != 0 || p.Tokens5h != 12 {
		t.Errorf("no headers: %+v", p)
	}
	p := send(200, map[string]string{"5h-utilization": "0.42", "5h-reset": in(time.Hour), "7d-utilization": "0.63", "7d-reset": in(48 * time.Hour)}, windows(2))
	if len(p.Windows) != 2 || p.Windows[0].UsedPercent != 42 || p.Windows[1].UsedPercent != 63 || time.Since(time.UnixMilli(p.ReadAt)) > time.Minute {
		t.Errorf("a reading: %+v", p)
	}
	if p = send(200, map[string]string{"5h-utilization": "?"}, any); len(p.Windows) != 2 {
		t.Errorf("headers that don't read keep the last reading: %+v", p)
	}
	// refused, naming the window only: that one is full, the week stays as it was, and the
	// card's time is the week's
	read := p.ReadAt
	time.Sleep(2 * time.Millisecond)
	p = send(429, map[string]string{"status": "rejected", "representative-claim": "five_hour", "reset": in(time.Hour)}, func(p Plan) bool { return p.Windows[0].Limited })
	if len(p.Windows) != 2 || p.ReadAt != read || !p.Windows[0].Limited || p.Windows[0].UsedPercent != 100 || p.Windows[1].UsedPercent != 63 {
		t.Errorf("refused: %+v", p)
	}
	// let through again, on a plan without the 5-hour window by now
	if p = send(200, map[string]string{"7d-utilization": "0.64", "7d-reset": in(48 * time.Hour)}, windows(1)); len(p.Windows) != 1 || p.Windows[0].Key != "7d" || p.Windows[0].Limited {
		t.Errorf("the 5-hour window lifted: %+v", p)
	}

	// another token may be another account: its limits start unknown, and a reply still on its
	// way to the old one doesn't fill them in
	old, err := e.st.Provider(p.ProviderID)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond) // (key_set is in ms)
	if err := e.st.SetProviderKey(old.ID, "sk-ant-oat01-other"); err != nil {
		t.Fatal(err)
	}
	reply := &http.Response{StatusCode: 200, Header: http.Header{
		"Anthropic-Ratelimit-Unified-7d-Utilization": {"0.9"}, "Anthropic-Ratelimit-Unified-7d-Reset": {in(time.Hour)}}}
	e.planLimitsOf(old, reply)()
	if p = send(200, nil, any); p.ReadAt != 0 {
		t.Errorf("the old token's limits: %+v", p)
	}

	if e.planLimitsOf(&store.Provider{ID: old.ID, Kind: KindAnthropic, KeySet: old.KeySet}, reply) != nil {
		t.Error("an API key's reply was read as a plan's")
	}
}
