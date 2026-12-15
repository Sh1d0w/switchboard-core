package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// ---------- network requests (netask.go) ----------

func netAskFixture(t *testing.T, network string, allow ...string) (*Engine, *store.Project, *store.Thread) {
	t.Helper()
	e := newTestEngine(t)
	p := &store.Project{Name: "p", Network: network, Allow: allow}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	th := &store.Thread{ProjectID: p.ID, Kind: "orchestrator"}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	return e, p, th
}

// blockNet records that the chat's proxy refused host (as the egress proxy reports it).
func blockNet(t *testing.T, e *Engine, th *store.Thread, host string) {
	t.Helper()
	e.egressBlocked(th.ID, host, host+" is not in this project's allowlist")
}

func askNet(t *testing.T, e *Engine, th *store.Thread, host string) (string, error) {
	t.Helper()
	got, err := e.callTool(context.Background(), nil, th, "ask_user", json.RawMessage(`{"network":{"host":"`+host+`"}}`))
	return got, err
}

func lastNetAsk(t *testing.T, e *Engine) *store.InboxItem {
	t.Helper()
	items, err := e.st.Inbox(true)
	if err != nil || len(items) == 0 {
		t.Fatalf("no pending inbox item: %v", err)
	}
	return &items[len(items)-1]
}

func netAskMail(t *testing.T, e *Engine, th *store.Thread) string {
	t.Helper()
	ms, err := e.st.TakeMail(th.ID, 10, false)
	if err != nil || len(ms) == 0 {
		t.Fatalf("no mail for the chat: %v", err)
	}
	return ms[len(ms)-1].Body
}

func TestNetAskAllowForChat(t *testing.T) {
	e, p, th := netAskFixture(t, "restricted", "already.example")
	blockNet(t, e, th, "api.example.com")
	out, err := askNet(t, e, th, "api.example.com")
	if err != nil || !strings.Contains(out, "Question sent") {
		t.Fatalf("ask: %q %v", out, err)
	}
	it := lastNetAsk(t, e)
	var ask Ask
	if err := json.Unmarshal(it.Ask, &ask); err != nil {
		t.Fatal(err)
	}
	if ask.Network == nil || ask.Network.Host != "api.example.com" || ask.Kind != "choice" || ask.AllowOther {
		t.Fatalf("the card is not the server's: %+v", ask)
	}
	if len(ask.Options) != 3 || ask.Options[0].Label != netAskDeny || ask.Options[1].Label != netAskChat || ask.Options[2].Label != netAskAlways {
		t.Fatalf("the card's options are not the fixed three: %+v", ask.Options)
	}
	if !strings.Contains(it.Body, "api.example.com") || !strings.Contains(it.Body, "asked for access") {
		t.Errorf("the card's text is not the server's: %q", it.Body)
	}
	if err := e.AnswerInboxAlways(it.ID, netAskChat, false); err != nil {
		t.Fatal(err)
	}
	gs, err := e.st.NetGrants(th.ID, time.Now().UnixMilli())
	if err != nil || len(gs) != 1 || gs[0].Host != "api.example.com" {
		t.Fatalf("the grant did not land: %+v %v", gs, err)
	}
	if gs[0].Expires < time.Now().Add(23*time.Hour).UnixMilli() || gs[0].Expires > time.Now().Add(25*time.Hour).UnixMilli() {
		t.Errorf("the grant's expiry is not ~24h: %d", gs[0].Expires)
	}
	logs, _ := e.st.NetGrantLog(p.ID, 10)
	if len(logs) != 1 || logs[0].Scope != "chat" || logs[0].InboxID != it.ID || logs[0].Host != "api.example.com" {
		t.Fatalf("the audit row is wrong: %+v", logs)
	}
	if m := netAskMail(t, e, th); !strings.Contains(m, "You can retry now") {
		t.Errorf("the mail doesn't tell the chat to retry: %q", m)
	}
	// the chat's policy now lets it through, and only that chat
	t2, _ := e.st.Thread(th.ID)
	pol := e.policyFor(t2, p)
	if err := pol.allows("api.example.com"); err != nil {
		t.Errorf("the grant doesn't let the chat through: %v", err)
	}
	if err := pol.allows("other.example"); err == nil {
		t.Error("the grant widened to another host")
	}
	other := &store.Thread{ProjectID: p.ID, Kind: "orchestrator"}
	_ = e.st.CreateThread(other)
	t3, _ := e.st.Thread(other.ID)
	if err := e.policyFor(t3, p).allows("api.example.com"); err == nil {
		t.Error("another chat got the grant")
	}
}

func TestNetAskAlwaysAllow(t *testing.T) {
	e, p, th := netAskFixture(t, "restricted")
	blockNet(t, e, th, "api.example.com")
	if _, err := askNet(t, e, th, "api.example.com"); err != nil {
		t.Fatal(err)
	}
	it := lastNetAsk(t, e)
	if err := e.AnswerInboxAlways(it.ID, netAskAlways, false); err != nil {
		t.Fatal(err)
	}
	p2, _ := e.st.Project(p.ID)
	if !hostAllowed("api.example.com", p2.Allow) {
		t.Fatalf("the host didn't join the project's allowlist: %v", p2.Allow)
	}
	if gs, _ := e.st.NetGrants(th.ID, time.Now().UnixMilli()); len(gs) != 0 {
		t.Errorf("always allow also made a chat grant: %+v", gs)
	}
	logs, _ := e.st.NetGrantLog(p.ID, 10)
	if len(logs) != 1 || logs[0].Scope != "project" {
		t.Fatalf("the audit row is wrong: %+v", logs)
	}
	if m := netAskMail(t, e, th); !strings.Contains(m, "allowlist") || !strings.Contains(m, "You can retry now") {
		t.Errorf("the mail doesn't tell the chat to retry: %q", m)
	}
	// and every chat of the project passes now
	if err := (NetPolicy{Network: "restricted", Allow: p2.Allow}).allows("api.example.com"); err != nil {
		t.Errorf("the allowlist entry doesn't let a chat through: %v", err)
	}
}

func TestNetAskDenyAndCooldown(t *testing.T) {
	e, p, th := netAskFixture(t, "restricted")
	blockNet(t, e, th, "api.example.com")
	if _, err := askNet(t, e, th, "api.example.com"); err != nil {
		t.Fatal(err)
	}
	it := lastNetAsk(t, e)
	if err := e.AnswerInboxAlways(it.ID, netAskDeny, false); err != nil {
		t.Fatal(err)
	}
	logs, _ := e.st.NetGrantLog(p.ID, 10)
	if len(logs) != 1 || logs[0].Scope != "deny" {
		t.Fatalf("the audit row is wrong: %+v", logs)
	}
	if m := netAskMail(t, e, th); !strings.Contains(m, "Don't retry") {
		t.Errorf("the denial mail isn't actionable: %q", m)
	}
	if gs, _ := e.st.NetGrants(th.ID, time.Now().UnixMilli()); len(gs) != 0 {
		t.Errorf("a denial made a grant: %+v", gs)
	}
	// the chat retries, is blocked again, and may not ask again (the cooldown)
	blockNet(t, e, th, "api.example.com")
	if _, err := askNet(t, e, th, "api.example.com"); err == nil || !strings.Contains(err.Error(), "denied") {
		t.Fatalf("the cooldown didn't refuse the second ask: %v", err)
	}
}

func TestNetAskNeedsARealBlock(t *testing.T) {
	e, _, th := netAskFixture(t, "restricted")
	// no block at all
	if _, err := askNet(t, e, th, "api.example.com"); err == nil || !strings.Contains(err.Error(), "no recent record") {
		t.Fatalf("an ask without a block was accepted: %v", err)
	}
	// a block of another host doesn't cover this one
	blockNet(t, e, th, "blocked.example")
	if _, err := askNet(t, e, th, "other.example"); err == nil || !strings.Contains(err.Error(), "no recent record") {
		t.Fatalf("a block of X covered an ask for Y: %v", err)
	}
	// a refusal that isn't the allowlist's (a private address) isn't askable
	e.egressBlocked(th.ID, "sneaky.example", "sneaky.example resolves to a private or local address; refused")
	if _, err := askNet(t, e, th, "sneaky.example"); err == nil || !strings.Contains(err.Error(), "no recent record") {
		t.Fatalf("a private-address refusal was askable: %v", err)
	}
	// the blocked host itself is
	if _, err := askNet(t, e, th, "blocked.example"); err != nil {
		t.Fatalf("the blocked host wasn't askable: %v", err)
	}
	// (answer it: the pending cap is what refuses the next ask while a card waits)
	if err := e.AnswerInboxAlways(lastNetAsk(t, e).ID, netAskChat, false); err != nil {
		t.Fatal(err)
	}
	// and a block can be asked about once (the record is consumed): after the card is gone,
	// the same host has no record left to ask about
	if _, err := askNet(t, e, th, "blocked.example"); err == nil || !strings.Contains(err.Error(), "no recent record") {
		t.Fatalf("a block was asked about twice: %v", err)
	}
}

func TestNetAskHostValidation(t *testing.T) {
	for _, host := range []string{"*.example.com", "@npm", "1.2.3.4", "::1", "example.com:443", "https://example.com", "exa mple.com", "-x.com", "x..com", "", "ex.com/path", "user@example.com",
		"2130706433", "127.1", "0177.0.0.1", "0x7f.0.0.1"} { // the last four: address forms a lax resolver might read as one
		if _, _, err := parseAsk(json.RawMessage(`{"network":{"host":"` + host + `"}}`)); err == nil {
			t.Errorf("host %q was accepted", host)
		}
	}
	q, a, err := parseAsk(json.RawMessage(`{"network":{"host":"API.Example.com."}}`))
	if err != nil || a.Network == nil || a.Network.Host != "api.example.com" || q != "" || a.Kind != "choice" || a.AllowOther {
		t.Fatalf("a plain host: %q %+v %v", q, a, err)
	}
	if _, _, err := parseAsk(json.RawMessage(`{"network":{"host":"4.alibaba.com"}}`)); err != nil {
		t.Errorf("a numeric label in a real host name: %v", err)
	}
	// not in a non-allowlist project
	e, _, th := netAskFixture(t, "open")
	if _, err := askNet(t, e, th, "api.example.com"); err == nil || !strings.Contains(err.Error(), "allowlist") {
		t.Fatalf("an ask in an open project: %v", err)
	}
	e2, _, th2 := netAskFixture(t, "none")
	if _, err := askNet(t, e2, th2, "api.example.com"); err == nil {
		t.Fatal("an ask in a network-off project was accepted")
	}
}

func TestNetAskAlreadyAllowed(t *testing.T) {
	e, _, th := netAskFixture(t, "restricted", "api.example.com")
	if _, err := askNet(t, e, th, "api.example.com"); err == nil || !strings.Contains(err.Error(), "already") {
		t.Fatalf("an ask for an allowed host: %v", err)
	}
}

func TestNetAskBlockHostCanon(t *testing.T) { // the proxy records the host as the request sent it; an ask is lower-cased: one canonical form keeps the refusal askable
	e, _, th := netAskFixture(t, "restricted")
	e.egressBlocked(th.ID, "API.Example.COM", "API.Example.COM is not in this project's allowlist")
	e.egressBlocked(th.ID, "dot.example.com.", "dot.example.com. is not in this project's allowlist")
	if _, err := askNet(t, e, th, "api.example.com"); err != nil {
		t.Fatalf("a refusal recorded with its case kept isn't askable: %v", err)
	}
	it := lastNetAsk(t, e)
	if err := e.AnswerInboxAlways(it.ID, netAskDeny, false); err != nil {
		t.Fatal(err)
	}
	if _, err := askNet(t, e, th, "dot.example.com"); err != nil {
		t.Fatalf("a refusal recorded with a trailing dot isn't askable: %v", err)
	}
}

func TestNetAskAlreadyAllowedAtAnswer(t *testing.T) { // the host joined the allowlist while the card waited: nothing is granted, the chat is told why
	e, p, th := netAskFixture(t, "restricted")
	blockNet(t, e, th, "api.example.com")
	if _, err := askNet(t, e, th, "api.example.com"); err != nil {
		t.Fatal(err)
	}
	it := lastNetAsk(t, e)
	if _, err := e.st.AddProjectAllow(p.ID, "api.example.com"); err != nil {
		t.Fatal(err)
	}
	if err := e.AnswerInboxAlways(it.ID, netAskChat, false); err != nil {
		t.Fatal(err)
	}
	if gs, _ := e.st.NetGrants(th.ID, time.Now().UnixMilli()); len(gs) != 0 {
		t.Fatalf("an answer after the host was allowed granted anyway: %+v", gs)
	}
	if logs, _ := e.st.NetGrantLog(p.ID, 10); len(logs) != 0 {
		t.Errorf("an unapplied answer was audited as a decision: %+v", logs)
	}
	if m := netAskMail(t, e, th); !strings.Contains(m, "could not be applied") {
		t.Errorf("the chat wasn't told why nothing was granted: %q", m)
	}
}

func TestNetAskOnePendingPerChat(t *testing.T) {
	e, _, th := netAskFixture(t, "restricted")
	blockNet(t, e, th, "one.example")
	blockNet(t, e, th, "two.example")
	if _, err := askNet(t, e, th, "one.example"); err != nil {
		t.Fatal(err)
	}
	if _, err := askNet(t, e, th, "two.example"); err == nil || !strings.Contains(err.Error(), "waiting") {
		t.Fatalf("a second pending card was accepted: %v", err)
	}
	// once answered, the next ask goes through
	it := lastNetAsk(t, e)
	if err := e.AnswerInboxAlways(it.ID, netAskDeny, false); err != nil {
		t.Fatal(err)
	}
	if _, err := askNet(t, e, th, "two.example"); err != nil {
		t.Fatalf("an ask after the answer: %v", err)
	}
}

func TestNetAskReplay(t *testing.T) {
	e, _, th := netAskFixture(t, "restricted")
	blockNet(t, e, th, "api.example.com")
	if _, err := askNet(t, e, th, "api.example.com"); err != nil {
		t.Fatal(err)
	}
	it := lastNetAsk(t, e)
	if err := e.AnswerInboxAlways(it.ID, netAskChat, false); err != nil {
		t.Fatal(err)
	}
	if err := e.AnswerInboxAlways(it.ID, netAskAlways, false); err == nil || !errors.Is(err, store.ErrConflict) {
		t.Fatalf("a replay was accepted: %v", err)
	}
	// and a free-text answer is not one of the three labels
	blockNet(t, e, th, "two.example")
	if _, err := askNet(t, e, th, "two.example"); err != nil {
		t.Fatal(err)
	}
	it2 := lastNetAsk(t, e)
	if err := e.AnswerInboxAlways(it2.ID, "sure, go ahead", false); err == nil {
		t.Fatal("a free-text answer was accepted")
	}
	if gs, _ := e.st.NetGrants(th.ID, time.Now().UnixMilli()); len(gs) != 1 || gs[0].Host != "api.example.com" {
		t.Errorf("the free-text answer made a grant: %+v", gs) // (the one grant is the card answered above)
	}
}

func TestNetAskNoGrantTool(t *testing.T) { // self-approval has no path: only the user's answer grants
	e, _, th := netAskFixture(t, "restricted")
	for _, name := range []string{"net_allow", "grant_net", "answer_inbox", "allow_host", "set_policy"} {
		if _, err := e.callTool(context.Background(), nil, th, name, json.RawMessage(`{}`)); err == nil || !(strings.Contains(err.Error(), "unknown tool") || strings.Contains(err.Error(), "not available")) {
			t.Errorf("tool %q is callable: %v", name, err)
		}
	}
}

func TestNetAskAnswerAfterSettingChanges(t *testing.T) {
	e, p, th := netAskFixture(t, "restricted")
	blockNet(t, e, th, "api.example.com")
	if _, err := askNet(t, e, th, "api.example.com"); err != nil {
		t.Fatal(err)
	}
	it := lastNetAsk(t, e)
	p.Network = "none" // the user turned the network off while the card waited
	if err := e.st.UpdateProject(p); err != nil {
		t.Fatal(err)
	}
	if err := e.AnswerInboxAlways(it.ID, netAskChat, false); err != nil {
		t.Fatal(err)
	}
	if gs, _ := e.st.NetGrants(th.ID, time.Now().UnixMilli()); len(gs) != 0 {
		t.Fatalf("an answer after the setting changed granted: %+v", gs)
	}
	if logs, _ := e.st.NetGrantLog(p.ID, 10); len(logs) != 0 {
		t.Errorf("an unapplied answer was audited as a decision: %+v", logs)
	}
	if m := netAskMail(t, e, th); !strings.Contains(m, "could not be applied") {
		t.Errorf("the chat wasn't told why nothing was granted: %q", m)
	}
}

func TestNetGrantExpiryAtDial(t *testing.T) {
	pol := NetPolicy{Network: "restricted", Grants: []NetGrantEntry{{Host: "api.example.com", Expires: time.Now().Add(-time.Hour).UnixMilli()}}}
	if err := pol.allows("api.example.com"); err == nil {
		t.Error("an expired grant still lets through")
	}
	pol.Grants[0].Expires = time.Now().Add(time.Hour).UnixMilli()
	if err := pol.allows("api.example.com"); err != nil {
		t.Errorf("a live grant refuses: %v", err)
	}
	if err := pol.allows("API.example.COM"); err != nil { // the proxy's comparison is case-insensitive
		t.Errorf("a live grant refuses another case: %v", err)
	}
}

func TestNetAskArchiveEndsGrants(t *testing.T) {
	e, _, th := netAskFixture(t, "restricted")
	blockNet(t, e, th, "api.example.com")
	if _, err := askNet(t, e, th, "api.example.com"); err != nil {
		t.Fatal(err)
	}
	it := lastNetAsk(t, e)
	if err := e.AnswerInboxAlways(it.ID, netAskChat, false); err != nil {
		t.Fatal(err)
	}
	if err := e.SetArchived(th.ID, true); err != nil {
		t.Fatal(err)
	}
	if gs, _ := e.st.NetGrants(th.ID, time.Now().UnixMilli()); len(gs) != 0 {
		t.Errorf("archiving left the grant: %+v", gs)
	}
}

// The whole flow through the real components: the chat's egress proxy refuses a host (and
// the refusal becomes the record), the agent asks (the runner's own tool entry point), the
// user's answer is applied, and the proxy now lets the host through — no longer a policy
// refusal (what follows is the connection itself, which this sandbox has no direct route
// for: an upstream failure, not a 403).
func TestNetAskE2EThroughTheProxy(t *testing.T) {
	e, _, th := netAskFixture(t, "restricted")
	proxy := e.egressFor(th.ID)
	req := func() int {
		rec := httptest.NewRecorder()
		proxy.ServeHTTP(rec, httptest.NewRequest("GET", "http://api.example.com/", nil))
		return rec.Code
	}
	if code := req(); code != http.StatusForbidden {
		t.Fatalf("the proxy let the host through before any grant: %d", code)
	}
	// the refusal is the record the agent can ask about
	if _, err := askNet(t, e, th, "api.example.com"); err != nil {
		t.Fatalf("the ask after a real refusal: %v", err)
	}
	if err := e.AnswerInboxAlways(lastNetAsk(t, e).ID, netAskChat, false); err != nil {
		t.Fatal(err)
	}
	if code := req(); code == http.StatusForbidden {
		t.Fatal("the proxy still refuses the host by policy after the grant")
	}
	// a denial's cooldown survives a retry's new refusal
	e2, _, th2 := netAskFixture(t, "restricted")
	e2.egressBlocked(th2.ID, "no.example", "no.example is not in this project's allowlist")
	if _, err := askNet(t, e2, th2, "no.example"); err != nil {
		t.Fatal(err)
	}
	if err := e2.AnswerInboxAlways(lastNetAsk(t, e2).ID, netAskDeny, false); err != nil {
		t.Fatal(err)
	}
	e2.egressBlocked(th2.ID, "no.example", "no.example is not in this project's allowlist") // the chat retries, blocked again
	if _, err := askNet(t, e2, th2, "no.example"); err == nil || !strings.Contains(err.Error(), "denied") {
		t.Fatalf("the cooldown didn't survive the retry: %v", err)
	}
}
