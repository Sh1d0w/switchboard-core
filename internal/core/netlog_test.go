package core

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

type netLines struct {
	mu sync.Mutex
	ls []store.NetLine
}

func (n *netLines) add(l store.NetLine) { n.mu.Lock(); n.ls = append(n.ls, l); n.mu.Unlock() }
func (n *netLines) all() []store.NetLine {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]store.NetLine(nil), n.ls...)
}

// A plain HTTP request is recorded as its host and port, with the bytes of both ways; its
// path, query, headers and body aren't.
func TestNetLogPlainHTTP(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write(make([]byte, 5000))
	}))
	defer up.Close()
	var got netLines
	h := NewEgressProxy(func() (NetPolicy, error) { return NetPolicy{Network: "open"}, nil }, func(string, string) {})
	LogEgress(h, ViaContainer, got.add)
	h.(*egressProxy).tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", up.Listener.Addr().String())
	}
	px := httptest.NewServer(EgressVia(h, ViaDocker))
	defer px.Close()
	pu, _ := url.Parse(px.URL)
	c := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}}
	req, _ := http.NewRequest("POST", "http://user:CANARY-USER@Example.TEST./CANARY-PATH?token=CANARY-QUERY", strings.NewReader("CANARY-BODY"+strings.Repeat("x", 989)))
	req.Header.Set("Authorization", "Bearer CANARY-HEADER")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	px.Close() // (waits for the handler, which records as it ends)
	ls := got.all()
	if len(ls) != 1 {
		t.Fatalf("%+v", ls)
	}
	l := ls[0]
	if l.Host != "example.test" || l.Port != 80 || l.Via != ViaDocker || l.Outcome != netOK || l.N != 1 || l.Up < 1000 || l.Up > 2000 || l.Down < 5000 || l.Down > 6000 {
		t.Errorf("%+v", l)
	}
	if b, _ := json.Marshal(ls); strings.Contains(strings.ToUpper(string(b)), "CANARY") {
		t.Errorf("a canary is in the log: %s", b)
	}
}

// A refused tunnel is recorded once per try, with why.
func TestNetLogRefusals(t *testing.T) {
	for _, tc := range []struct {
		p      NetPolicy
		target string
		want   string
	}{
		{NetPolicy{Network: "restricted"}, "blocked.example:443", "blocked.example:443 refused allowlist"},
		{NetPolicy{Network: "none"}, "blocked.example:8443", "blocked.example:8443 refused off"},
		{NetPolicy{Network: "open"}, "127.0.0.1:22", "127.0.0.1:22 refused private"},
		{NetPolicy{Network: "open"}, "[::1]:22", "[::1]:22 refused private"},
	} {
		var got netLines
		h := NewEgressProxy(func() (NetPolicy, error) { return tc.p, nil }, func(string, string) {})
		LogEgress(h, ViaBrowser, got.add)
		for range 2 {
			r := httptest.NewRequest("CONNECT", "http://x/", nil)
			r.Host = tc.target
			h.ServeHTTP(httptest.NewRecorder(), r)
		}
		ls := got.all()
		if len(ls) != 2 {
			t.Fatalf("%s: %+v", tc.target, ls)
		}
		if g := fmt.Sprintf("%s:%d %s %s", ls[0].Host, ls[0].Port, ls[0].Outcome, ls[0].Reason); g != tc.want {
			t.Errorf("got %q, want %q", g, tc.want)
		}
	}
}

// What the registry cache serves itself counts no connection; a refusal there counts one.
func TestNetLogCache(t *testing.T) {
	var got netLines
	h := NewEgressProxy(func() (NetPolicy, error) { return NetPolicy{Network: "restricted", Allow: []string{"ghcr.io"}}, nil }, func(string, string) {})
	LogEgress(h, ViaContainer, got.add)
	v := EgressVia(h, ViaDocker).(egressView)
	if v.Allowed("ghcr.io") != nil || v.Allowed("quay.io:5000") == nil {
		t.Fatal("the policy")
	}
	ls := got.all()
	if len(ls) != 2 || ls[0].N != 0 || ls[0].Outcome != netOK || ls[1].N != 1 || ls[1].Outcome != netRefused || ls[1].Host != "quay.io" || ls[1].Port != 5000 {
		t.Fatalf("%+v", ls)
	}
	hs := auditHosts(ls)
	if hs[0].Outcome != netOK || hs[0].Why == "" || hs[1].Outcome != netRefused {
		t.Errorf("%+v", hs)
	}
}

func TestNetOutcome(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}, "failed closed"},
		{&net.OpError{Op: "dial", Err: os.ErrDeadlineExceeded}, "failed timeout"},
		{context.Canceled, "failed timeout"},
		{resolveError{"x"}, "failed dns"},
		{fmt.Errorf("odd"), "failed error"},
	} {
		if o, r := netOutcome(tc.err); o+" "+r != tc.want {
			t.Errorf("%v: %s %s, want %s", tc.err, o, r, tc.want)
		}
	}
}

// Opening and ending a tunnel are two lines of one connection.
func TestNetRecorderFolds(t *testing.T) {
	r := &NetRecorder{}
	l := store.NetLine{TS: 1000, Last: 1100, Via: ViaContainer, Host: "a.example", Port: 443, Outcome: netOK, N: 1}
	end := l
	end.N, end.Last, end.Up, end.Down = 0, 90_000, 5, 7
	later := l
	later.TS, later.Last = 149_000, 149_100
	far := l
	far.TS, far.Last = 300_000, 300_100
	for _, x := range []store.NetLine{l, end, later, far} {
		r.Add("t", x)
	}
	ls := r.Take("t")
	if len(ls) != 2 || len(r.Take("t")) != 0 {
		t.Fatalf("%+v", ls)
	}
	if ls[0].TS != 1000 || ls[0].Last != 149_100 || ls[0].N != 2 || ls[0].Up != 5 || ls[1].N != 1 {
		t.Errorf("%+v", ls)
	}
	for i := range maxNetPending + 50 {
		x := l
		x.Host = fmt.Sprintf("h%d.example", i)
		r.Add("t", x)
	}
	n := int64(0)
	ls = r.Take("t")
	for _, x := range ls {
		n += x.N
	}
	if len(ls) != maxNetPending+1 || n != maxNetPending+50 {
		t.Errorf("%d lines, %d connections", len(ls), n)
	}
}

// A project's secret put in a host name is masked, however it's cased.
func TestNetLogMasksHosts(t *testing.T) {
	c := newChats(t)
	th := c.add(nil, "chat", false, 0, "")
	if err := c.e.st.PutSecret(c.p.ID, "KEY", "Sk-SeCrEt123", "env"); err != nil {
		t.Fatal(err)
	}
	host, port := netHost("SK-secret123.evil.example:443", "https")
	c.e.netlog.Add(th.ID, store.NetLine{TS: 1, Last: 2, Via: ViaContainer, Host: host, Port: port, Outcome: netOK, N: 1})
	x, err := c.e.AuditNetwork(th.ID, AuditQuery{})
	if err != nil || len(x.Hosts) != 1 {
		t.Fatalf("%v %+v", err, x)
	}
	if h := x.Hosts[0].Host; strings.Contains(h, "secret123") || !strings.HasSuffix(h, ".evil.example") {
		t.Errorf("%q", h)
	}
	host, port = netHost(strings.Repeat("sk-secret123", 200)+":443", "https")
	c.e.netlog.Add(th.ID, store.NetLine{TS: 1, Last: 2, Via: ViaContainer, Host: host, Port: port, Outcome: netRefused, N: 1})
	if x, _ := c.e.AuditNetwork(th.ID, AuditQuery{Failed: true}); len(x.Hosts) != 1 || strings.ContainsAny(x.Hosts[0].Host, "sk-ecrt123") {
		t.Errorf("a name cut in a secret: %+v", x.Hosts)
	}
}

// A machine's batches: added once though sent twice, its clock corrected, taken after the
// chat stopped, and only from the machine the chat is on.
func TestMachineNetLog(t *testing.T) {
	e := newTestEngine(t)
	a, b := twoChats(t, e)
	m, tok, err := e.st.CreateMachine("box", nil, 2)
	if err != nil {
		t.Fatal(err)
	}
	_ = e.st.SetThreadMachine(a.ID, m.ID)
	post := func(id string, batch NetBatch) int {
		t.Helper()
		body, _ := json.Marshal(batch)
		req := httptest.NewRequest("POST", "/machine/v1/t/"+id+"/netlog", strings.NewReader(string(body)))
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		e.MachineAPI().ServeHTTP(rec, req)
		return rec.Code
	}
	behind := time.Now().Add(-time.Hour).UnixMilli()
	batch := NetBatch{ID: "b1", SentAt: behind, Lines: []store.NetLine{
		{TS: behind - 1000, Last: behind, Via: ViaDevice, Host: "a.example", Port: 443, Outcome: netOK, N: 3},
		{TS: 1, Last: 2, Via: "nowhere", Host: "x", Outcome: netOK, N: 1},
		{TS: 1, Last: 2, Via: ViaDevice, Host: "x", Port: 70000, Outcome: netOK, N: 1},
		{TS: 1, Last: 2, Via: ViaDevice, Host: "x", Port: 443, Outcome: netRefused, Reason: netPrivate},
	}}
	for range 2 {
		if code := post(a.ID, batch); code != http.StatusNoContent {
			t.Fatal(code)
		}
	}
	if code := post(b.ID, batch); code != http.StatusGone {
		t.Errorf("another machine's chat: %d", code)
	}
	ls, _ := e.st.NetLog(a.ID)
	if len(ls) != 1 || ls[0].N != 3 || time.Since(time.UnixMilli(ls[0].Last)) > time.Minute || ls[0].Last-ls[0].TS != 1000 {
		t.Errorf("%+v", ls)
	}
}

// However many and long the names a program makes up, every batch is small enough to be taken.
func TestNetBatchesFit(t *testing.T) {
	r, n := &NetRecorder{}, 0
	for i := range maxNetPending {
		host, port := netHost(fmt.Sprintf("%06d%s:443", i, strings.Repeat("<", 5000)), "https")
		r.Add("t", store.NetLine{TS: 1, Last: 2, Via: ViaContainer, Host: host, Port: port, Outcome: netRefused, Reason: netNotListed, N: 1})
	}
	ids := map[string]bool{}
	for _, b := range NetBatches(r.Take("t"), func() string { return store.NewID("b") }) {
		body, err := json.Marshal(b)
		if err != nil || len(body) > 1_000_000 {
			t.Fatalf("%v: %d bytes", err, len(body))
		}
		ids[b.ID] = true
		n += len(b.Lines)
	}
	if n != maxNetPending || len(ids) != maxNetPending/maxNetBatch {
		t.Errorf("%d lines in %d batches", n, len(ids))
	}
}

// A host's row adds up its stretches; the filters and the totals agree with it.
func TestAuditNetwork(t *testing.T) {
	c := newChats(t)
	th := c.add(nil, "chat", false, 0, "")
	day := time.Date(2027, 1, 2, 13, 0, 0, 0, time.UTC).UnixMilli()
	line := func(via, host string, at, secs, n int64, outcome, reason string) store.NetLine {
		l := store.NetLine{TS: day + at*1000, Last: day + (at+secs)*1000, Via: via, Host: host, Port: 443, N: n, Outcome: outcome, Reason: reason}
		if outcome == netOK {
			l.Up, l.Down = n*10, n*100
		}
		return l
	}
	if err := c.e.st.AddNetLines(th.ID, []store.NetLine{
		line(ViaContainer, "npm.example", 300, 38, 186, netOK, ""),
		line(ViaContainer, "npm.example", 1200, 6, 9, netOK, ""),
		line(ViaContainer, "npm.example", 1201, 2, 1, netFailed, netNoAnswer),
		line(ViaBrowser, "fonts.example", 1100, 10, 2, netFailed, netNoAnswer),
		line(ViaContainer, "cert.example", 1000, 0, 1, netRefused, netNotListed),
		line(ViaBrowser, "npm.example", -3600*14, 1, 1, netOK, ""),
	}); err != nil {
		t.Fatal(err)
	}
	show := func(q AuditQuery) string {
		q.Loc = time.UTC
		x, err := c.e.AuditNetwork(th.ID, q)
		if err != nil {
			t.Fatal(err)
		}
		out := ""
		for _, h := range x.Hosts {
			out += fmt.Sprintf("%s %s %ds n%d f%d %s/%s s%d; ", h.Via, h.Host, h.OpenMS/1000, h.Connections, h.Failed, h.Outcome, h.Reason, len(h.Stretches))
		}
		return out + fmt.Sprintf("%d hosts %d conns %d down more=%v %v", x.Total, x.Connections, x.Received, x.More, x.Days)
	}
	for q, want := range map[AuditQuery]string{
		{}: "container npm.example 44s n196 f1 mixed/timeout s3; browser fonts.example 10s n2 f2 failed/timeout s1; container cert.example 0s n1 f1 refused/allowlist s1; browser npm.example 1s n1 f0 ok/ s1; " +
			"4 hosts 200 conns 19600 down more=false [{2027-01-02 0 3 199} {2027-01-01 0 1 1}]",
		{Failed: true, Text: " FONTS "}: "browser fonts.example 10s n2 f2 failed/timeout s1; 1 hosts 2 conns 0 down more=false [{2027-01-02 0 1 2}]",
		{Limit: 1, Offset: 2}:           "container cert.example 0s n1 f1 refused/allowlist s1; 4 hosts 200 conns 19600 down more=true [{2027-01-02 0 3 199} {2027-01-01 0 1 1}]",
	} {
		if got := show(q); got != want {
			t.Errorf("%+v:\ngot  %s\nwant %s", q, got, want)
		}
	}
	var b strings.Builder
	if err := c.e.AuditLines(&b, th.ID, true, AuditQuery{}, 400); err != nil {
		t.Fatal(err)
	}
	n := 0
	for s := bufio.NewScanner(strings.NewReader(b.String())); s.Scan(); n++ {
		if !json.Valid(s.Bytes()) {
			t.Errorf("a broken line: %s", s.Text())
		}
	}
	if n < 2 || n > 4 || b.Len() > 400 || !strings.HasSuffix(b.String(), "\n"+auditMore) {
		t.Errorf("%d lines, %d bytes: %s", n, b.Len(), b.String())
	}
	b.Reset()
	if err := c.e.AuditLines(&b, th.ID, true, AuditQuery{}, 1<<20); err != nil || strings.Contains(b.String(), auditMore) {
		t.Errorf("%v: %s", err, b.String())
	}
}

// The commands come from the stored tool calls, older runners' and cut ones too.
func TestAuditCommands(t *testing.T) {
	c := newChats(t)
	th := c.add(nil, "chat", false, 0, "")
	long := strings.Repeat("a\"\\\n", 2000)
	in, _ := json.Marshal(map[string]any{"workdir": "/work/shop", "command": long})
	emit := func(p map[string]any) {
		p["id"], p["kind"] = store.NewID("call_"), map[bool]any{true: "execute", false: p["kind"]}[p["kind"] == nil]
		c.e.Emit(c.p.ID, th.ID, "tool_call", p, false)
	}
	start := time.Now().Add(-10 * time.Second).UnixMilli()
	emit(map[string]any{"title": "npm test", "status": "completed", "input": `{"command":"npm test","workdir":"/work/shop"}`, "exit": 0, "started": start, "ms": 3000, "output": "fine" + c.e.noteFrame(th.ID, "answer the user")})
	emit(map[string]any{"title": "read", "kind": "read", "status": "completed", "input": `{}`})
	emit(map[string]any{"title": "x", "status": "completed", "input": `{"command":"sleep 99"}`, "exit": nil, "timed_out": true, "started": start + 3_600_000, "ms": 1000})
	emit(map[string]any{"title": "x", "status": "completed", "input": string(in[:1000]) + "\n…(7000 more chars)", "exit": 2})
	x, err := c.e.AuditCommands(th.ID, AuditQuery{})
	if err != nil || x.Total != 3 || len(x.Commands) != 3 {
		t.Fatalf("%v %+v", err, x)
	}
	cut, late, first := x.Commands[0], x.Commands[1], x.Commands[2]
	if !cut.Cut || !strings.HasPrefix(long, cut.Command) || len(cut.Command) < 400 || cut.Result != "failed" || *cut.ExitCode != 2 || cut.MS != nil {
		t.Errorf("cut: %+v", cut)
	}
	if late.Result != "timed_out" || late.Started > time.Now().UnixMilli() {
		t.Errorf("a clock that runs ahead: %+v", late)
	}
	if first.Command != "npm test" || first.Cwd != "/work/shop" || first.Started != start || *first.MS != 3000 || first.Result != "ok" || first.Output != "fine" {
		t.Errorf("first: %+v", first)
	}
	if x, _ := c.e.AuditCommands(th.ID, AuditQuery{Failed: true, Text: "SLEEP"}); x.Total != 1 || x.Commands[0].Command != "sleep 99" {
		t.Errorf("filters: %+v", x)
	}
	p1, _ := c.e.AuditCommands(th.ID, AuditQuery{Limit: 2})
	p2, _ := c.e.AuditCommands(th.ID, AuditQuery{Limit: 2, Before: p1.Commands[1].ID})
	if !p1.More || p1.Total != 3 || p2.More || len(p2.Commands) != 1 || p2.Commands[0].Command != "npm test" {
		t.Errorf("pages: %+v %+v", p1, p2)
	}
}

// A secret that JSON escapes is masked in the log and in the stored event, also where a
// command holds JSON of its own, and the filter doesn't find it.
func TestAuditCommandsMaskEscapedSecrets(t *testing.T) {
	c := newChats(t)
	th := c.add(nil, "chat", false, 0, "")
	secrets := []string{`pa"ss\word-99`, "{\n  \"private_key\": \"MIIabcdefgh\\nQQQQ\"\n}"}
	for i, v := range secrets {
		if err := c.e.st.PutSecret(c.p.ID, fmt.Sprintf("KEY%d", i), v, "env"); err != nil {
			t.Fatal(err)
		}
	}
	for _, v := range secrets {
		inner, _ := json.Marshal(map[string]string{"key": v})
		for _, cmd := range []string{"login '" + v + "'", "post '" + string(inner) + "'"} {
			in, _ := json.Marshal(map[string]any{"command": cmd})
			c.e.Emit(c.p.ID, th.ID, "tool_call", map[string]any{"id": store.NewID("call_"), "kind": "execute", "title": "x", "status": "completed", "input": string(in)}, false)
		}
	}
	x, err := c.e.AuditCommands(th.ID, AuditQuery{})
	if err != nil || x.Total != 4 {
		t.Fatalf("%v %+v", err, x)
	}
	for _, cmd := range x.Commands {
		if !strings.Contains(cmd.Command, secretMark) || strings.Contains(cmd.Command, "word-99") || strings.Contains(cmd.Command, "MIIabc") {
			t.Errorf("%q", cmd.Command)
		}
	}
	for _, q := range []string{"word-99", "miiabc"} {
		if x, _ := c.e.AuditCommands(th.ID, AuditQuery{Text: q}); x.Total != 0 {
			t.Errorf("%s: found", q)
		}
	}
	evs, _ := c.e.st.Events("", th.ID, 0, 100)
	for _, ev := range evs {
		if p := string(ev.Payload); strings.Contains(p, "MIIabc") || strings.Contains(p, "word-99") {
			t.Errorf("stored: %s", p)
		}
	}
}
