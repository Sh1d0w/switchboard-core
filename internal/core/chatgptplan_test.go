package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/chatgptstandin"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

const planCallback = "http://127.0.0.1:4444/callback"

// planEngine is an engine whose OpenAI is a stand-in, on a clock the test moves.
func planEngine(t *testing.T, o chatgptstandin.Options) (*Engine, *chatgptstandin.Server, func(time.Duration)) {
	t.Helper()
	s, err := chatgptstandin.New(o)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	s.URL = srv.URL
	was, kind := planAPI, kinds[KindChatGPTPlan]
	t.Cleanup(func() { planAPI, kinds[KindChatGPTPlan] = was, kind })
	if err := UseChatGPTPlanStandIn(srv.URL); err != nil {
		t.Fatal(err)
	}
	e := newTestEngine(t) // (its cleanup runs before the addresses go back)
	var mu sync.Mutex
	now := time.Now()
	e.clock = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	return e, s, func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
}

// planSignIn goes through a sign-in the user allows.
func planSignIn(t *testing.T, e *Engine, s *chatgptstandin.Server, other bool) (*store.Provider, error) {
	t.Helper()
	page, state, err := e.StartPlanAuth(planCallback, other)
	if err != nil {
		t.Fatal(err)
	}
	back, err := s.Approve(page)
	if err != nil {
		t.Fatal(err)
	}
	return e.CompletePlanAuth(context.Background(), PlanAuthReturn{State: state, Redirect: back})
}

func planConnected(t *testing.T, e *Engine, s *chatgptstandin.Server) *store.Provider {
	t.Helper()
	p, err := planSignIn(t, e, s, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.RefreshModels(context.Background(), p.ID); err != nil {
		t.Fatal(err)
	}
	return p
}

func planChat(t *testing.T, e *Engine, p *store.Provider) *store.Thread {
	t.Helper()
	pr := &store.Project{Name: "p", DefaultModel: p.ID + "/gpt-6.2-sol", Network: "none"}
	if err := e.st.CreateProject(pr); err != nil {
		t.Fatal(err)
	}
	th := &store.Thread{ProjectID: pr.ID, Kind: "chat", ModelID: pr.DefaultModel}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	return th
}

func consentToPlan(t *testing.T, e *Engine) {
	t.Helper()
	yes := true
	if _, err := e.SetPlanConsent(KindChatGPTPlan, &yes, nil); err != nil {
		t.Fatal(err)
	}
}

const planStep = `{"model":"gpt-6.2-sol","stream":true,"max_output_tokens":32000,"instructions":"Be brief.",` +
	`"input":[{"role":"system","content":"rules"},{"role":"user","content":[{"type":"input_text","text":"hi"}]}],` +
	`"tools":[{"type":"function","name":"bash","parameters":{"type":"object"}}],"reasoning":{"effort":"low","summary":"auto"},"include":["reasoning.encrypted_content"]}`

func planSend(e *Engine, threadID, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer switchboard")
	newGateway(e, threadID).ServeHTTP(rec, r)
	return rec
}

func TestPlanSignIn(t *testing.T) {
	e, s, _ := planEngine(t, chatgptstandin.Options{})
	p := planConnected(t, e, s)
	if v := p.ChatGPTPlan; v == nil || v.Account != "sam@example.com" || v.State != planOK || v.Consent || v.Automations || !p.HasKey {
		t.Fatalf("connected: %+v %+v", p, v)
	}
	ms := e.ProviderModels(p.ID)
	if len(ms) != 2 || ms[0].Name != "gpt-6.2-sol" && ms[1].Name != "gpt-6.2-sol" {
		t.Fatalf("models: %+v (the hidden one stays out)", ms)
	}
	for _, m := range ms {
		if m.Name == "gpt-6.2-sol" && (m.Caps.Label != "GPT-6.2 Sol" || m.Caps.Context != 400000 || !*m.Caps.Vision || m.Caps.DefaultEffort != "medium" || len(m.Caps.Efforts) != 4) {
			t.Errorf("caps: %+v", m.Caps)
		}
	}
	st := e.planState()

	// the same account again: the same client, the same host, still one provider, the old session ended
	again := planConnected(t, e, s)
	if got := e.planState(); again.ID != p.ID || got.ClientID != st.ClientID || got.HostID != st.HostID {
		t.Errorf("signed in again: %+v, was %+v", got, st)
	}
	waitUntil(t, "the replaced session to end", func() bool {
		n := 0
		s.Look(func(s *chatgptstandin.Server) { n = len(s.Revoked) })
		return n == 1
	})

	// another account: only when asked for, with a registration of its own, and the consent asked again
	consentToPlan(t, e)
	page, state, err := e.StartPlanAuth(planCallback, true)
	if err != nil {
		t.Fatal(err)
	}
	s.Set(func(o *chatgptstandin.Options) { o.Account = "ana@example.com" })
	back, err := s.Approve(page)
	if err != nil {
		t.Fatal(err)
	}
	p, err = e.CompletePlanAuth(context.Background(), PlanAuthReturn{State: state, Redirect: back})
	if err != nil || p.ChatGPTPlan.Account != "ana@example.com" || p.ChatGPTPlan.Consent || e.planState().ClientID == st.ClientID {
		t.Errorf("another account: %+v, %v", p, err)
	}
	if _, err := e.CompletePlanAuth(context.Background(), PlanAuthReturn{State: state, Redirect: back}); err == nil {
		t.Error("a sign-in was finished twice")
	}
}

func TestPlanSignInRefused(t *testing.T) {
	for _, c := range []struct {
		name   string
		o      chatgptstandin.Options
		change func(*PlanAuthReturn)
		want   string
	}{
		{"no plan use", chatgptstandin.Options{NoPlan: true}, nil, "permission to use your ChatGPT plan"},
		{"another nonce", chatgptstandin.Options{BadNonce: true}, nil, "couldn't be verified"},
		{"another state", chatgptstandin.Options{}, func(r *PlanAuthReturn) { r.State = "other" }, "another sign-in"},
		{"another server", chatgptstandin.Options{}, func(r *PlanAuthReturn) {
			r.Redirect = strings.Replace(r.Redirect, "iss=", "iss=https%3A%2F%2Fevil.example%2F", 1)
		}, "unexpected server"},
		{"declined", chatgptstandin.Options{}, func(r *PlanAuthReturn) {
			r.Redirect = planCallback + "?error=access_denied&state=" + r.State
		}, "didn't allow"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, s, _ := planEngine(t, c.o)
			page, state, err := e.StartPlanAuth(planCallback, false)
			if err != nil {
				t.Fatal(err)
			}
			back, err := s.Approve(page)
			if err != nil {
				t.Fatal(err)
			}
			in := PlanAuthReturn{State: state, Redirect: back}
			if c.change != nil {
				c.change(&in)
			}
			_, err = e.CompletePlanAuth(context.Background(), in)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v", err)
			}
			if _, err := e.planProvider(); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("a provider was left: %v", err)
			}
		})
	}
	e, s, _ := planEngine(t, chatgptstandin.Options{})
	for _, cb := range []string{"http://localhost:4444/callback", "http://127.0.0.1:80/callback", "https://127.0.0.1:4444/callback", "http://evil.example:4444/callback"} {
		if _, _, err := e.StartPlanAuth(cb, false); err == nil {
			t.Errorf("callback %s taken", cb)
		}
	}
	// declined once, the next sign-in asks for consent again
	_, state, _ := e.StartPlanAuth(planCallback, false)
	if _, err := e.CompletePlanAuth(context.Background(), PlanAuthReturn{State: state, Error: "access_denied"}); err == nil {
		t.Fatal("a refusal connected")
	}
	if page, _, _ := e.StartPlanAuth(planCallback, false); !strings.Contains(page, "prompt=consent") {
		t.Errorf("after a refusal: %s", page)
	}
	// a client id that isn't the account's
	planConnected(t, e, s)
	s.Set(func(o *chatgptstandin.Options) { o.OtherID = true })
	if _, err := planSignIn(t, e, s, false); err == nil || !strings.Contains(err.Error(), "another registration") {
		t.Errorf("another client: %v", err)
	}
	if p, _ := e.planProvider(); p == nil || !p.HasKey || p.ChatGPTPlan.State != planOK {
		t.Errorf("the working sign-in was touched: %+v", p)
	}
}

func TestPlanSignInDeclined(t *testing.T) {
	e, _, _ := planEngine(t, chatgptstandin.Options{})
	for _, declined := range []bool{false, true} { // (giving up isn't declining)
		_, state, _ := e.StartPlanAuth(planCallback, false)
		if err := e.CancelPlanAuth(state, declined); err != nil {
			t.Fatal(err)
		}
		if page, _, _ := e.StartPlanAuth(planCallback, false); strings.Contains(page, "prompt=consent") != declined {
			t.Errorf("declined %v: %s", declined, page)
		}
	}
}

func TestPlanRenewsOnce(t *testing.T) {
	for _, text := range []bool{false, true} {
		e, s, advance := planEngine(t, chatgptstandin.Options{TokenLife: 3600, Earliest: 3000, DateText: text})
		p := planConnected(t, e, s)
		first, _ := e.st.PlanTokens(p.ID)
		if d := first.EarliestRefresh - e.now().UnixMilli(); d < 2_990_000 || d > 3_010_000 {
			t.Fatalf("earliest renewal in %d ms", d)
		}
		advance(58 * time.Minute)
		if tok, err := e.planToken(context.Background(), p.ID, ""); err != nil || tok != first.Access {
			t.Fatalf("renewed early: %v", err)
		}
		advance(90 * time.Second)
		var wg sync.WaitGroup
		got := make([]string, 20)
		for i := range got {
			wg.Go(func() { got[i], _ = e.planToken(context.Background(), p.ID, "") })
		}
		wg.Wait()
		renewals := 0
		s.Look(func(s *chatgptstandin.Server) { renewals = s.Renewals })
		if renewals != 1 || got[0] == "" || got[0] == first.Access || slices.ContainsFunc(got, func(x string) bool { return x != got[0] }) {
			t.Fatalf("%d renewals, tokens %v", renewals, got)
		}
		if kept, _ := e.st.PlanTokens(p.ID); kept.Access != got[0] || kept.Refresh == first.Refresh {
			t.Error("the rotated tokens weren't kept")
		}
	}
}

// A refused renewal keeps the tokens and says to sign in again; only a chat asks once more
// later, and an answer then puts everything right.
func TestPlanRenewalRefused(t *testing.T) {
	e, s, advance := planEngine(t, chatgptstandin.Options{RefuseWith: "invalid_grant"})
	p := planConnected(t, e, s)
	ctx := context.Background()
	was, _ := e.st.PlanTokens(p.ID)
	advance(59*time.Minute + 30*time.Second)
	e.keepPlanFresh(ctx)
	if p, _ = e.planProvider(); p.ChatGPTPlan.State != planReconnect || p.ChatGPTPlan.Detail == "" {
		t.Fatalf("state %+v", p.ChatGPTPlan)
	}
	if kept, _ := e.st.PlanTokens(p.ID); kept != was {
		t.Fatal("the tokens went")
	}
	if tok, err := e.planToken(ctx, p.ID, ""); err != nil || tok != was.Access {
		t.Errorf("the access token still works for 30 s: %v", err)
	}
	advance(time.Minute)
	renewals := func() (n int) { s.Look(func(s *chatgptstandin.Server) { n = s.Renewals }); return n }
	for range 5 {
		e.keepPlanFresh(ctx)
		var over errPlanSignIn
		if _, err := e.planToken(ctx, p.ID, ""); !errors.As(err, &over) {
			t.Fatalf("got %v", err)
		}
	}
	if n := renewals(); n != 1 {
		t.Fatalf("asked OpenAI %d times", n)
	}
	advance(planRefusedWait)
	e.keepPlanFresh(ctx)
	if n := renewals(); n != 1 {
		t.Fatalf("the clock alone asked again (%d)", n)
	}
	s.Set(func(o *chatgptstandin.Options) { o.RefuseWith = "" })
	if _, err := e.planToken(ctx, p.ID, ""); err != nil {
		t.Fatal(err)
	}
	if p, _ = e.planProvider(); p.ChatGPTPlan.State != planOK || p.ChatGPTPlan.Detail != "" {
		t.Errorf("after it worked: %+v", p.ChatGPTPlan)
	}
}

// OpenAI's sign-in out of reach isn't a lost sign-in.
func TestPlanRenewalUnreachable(t *testing.T) {
	e, s, advance := planEngine(t, chatgptstandin.Options{})
	p := planConnected(t, e, s)
	was, _ := e.st.PlanTokens(p.ID)
	works := planAPI.token
	planAPI.token = "http://127.0.0.1:1/token"
	advance(2 * time.Hour)
	var over errPlanSignIn
	if _, err := e.planToken(context.Background(), p.ID, ""); err == nil || errors.As(err, &over) {
		t.Fatalf("got %v", err)
	}
	// the requests waiting behind it don't each try, and it is tried again a little later
	planAPI.token = works
	if _, err := e.planToken(context.Background(), p.ID, ""); err == nil || errors.As(err, &over) {
		t.Fatalf("got %v", err)
	}
	defer func() {
		advance(planUnreachableWait)
		if _, err := e.planToken(context.Background(), p.ID, ""); err != nil {
			t.Error(err)
		}
	}()
	if kept, _ := e.st.PlanTokens(p.ID); kept != was || e.planState().State != planOK {
		t.Error("an unreachable OpenAI changed the sign-in")
	}
}

func TestPlanGateway(t *testing.T) {
	e, s, _ := planEngine(t, chatgptstandin.Options{})
	// (an address stored for it, by a restore or a hand edit, is never used)
	if _, err := e.st.CreateProvider("ChatGPT plan", KindChatGPTPlan, "http://127.0.0.1:1/v1", ""); err != nil {
		t.Fatal(err)
	}
	p := planConnected(t, e, s)
	th := planChat(t, e, p)
	asked := func() (n int) { s.Look(func(s *chatgptstandin.Server) { n = s.Asked }); return n }

	if rec := planSend(e, th.ID, planStep); rec.Code != 400 || asked() != 0 || !strings.Contains(rec.Body.String(), "Confirm") {
		t.Fatalf("without consent: %d %s", rec.Code, rec.Body)
	}
	e.planStops.Delete(th.ID) // (as the next turn does)
	consentToPlan(t, e)
	_ = e.SetEffort(th.ID, "high")
	n := asked()
	rec := planSend(e, th.ID, planStep)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "response.completed") || asked() != n+1 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var got chatgptstandin.Request
	s.Look(func(s *chatgptstandin.Server) { got = s.Requests[len(s.Requests)-1] })
	tok, _ := e.st.PlanTokens(p.ID)
	if got.Header.Get("Authorization") != "Bearer "+tok.Access || got.Header.Get("User-Agent") != "Switchboard" || got.Header.Get("Session-Id") != th.ID {
		t.Errorf("headers: %v", got.Header)
	}
	if e := got.Body["reasoning"].(map[string]any)["effort"]; e != "high" {
		t.Errorf("effort %v", e)
	}
	// counted, and in the usage report without any window or share
	r, err := e.UsageReport(UsageQuery{Days: 1})
	if err != nil || r.ChatGPTPlan == nil || r.ChatGPTPlan.Requests != 1 || r.ChatGPTPlan.Tokens == 0 || len(r.Plans) != 0 {
		t.Errorf("usage: %+v, %v", r.ChatGPTPlan, err)
	}
	// only inference goes there
	for _, path := range []string{"/v1/models", "/v1/files", "/backend-api/me"} {
		rec := httptest.NewRecorder()
		newGateway(e, th.ID).ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s: %d", path, rec.Code)
		}
	}
	// a hosted tool can't hide in an input item on a project without internet
	hidden := strings.Replace(planStep, `"input":[`, `"input":[{"type":"additional_tools","role":"developer","tools":[{"type":"web_search"}]},`, 1)
	if rec := planSend(e, th.ID, hidden); rec.Code != 400 || !strings.Contains(rec.Body.String(), "full internet access") {
		t.Errorf("a hidden web search: %d %s", rec.Code, rec.Body)
	}
}

// An access token OpenAI no longer takes is renewed and the request sent again, unseen.
func TestPlanGatewayRenewsOn401(t *testing.T) {
	e, s, _ := planEngine(t, chatgptstandin.Options{})
	p := planConnected(t, e, s)
	th := planChat(t, e, p)
	consentToPlan(t, e)
	s.EndTokens()
	if rec := planSend(e, th.ID, planStep); rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if e.planStopOfChat(th.ID) != nil || e.planState().State != planOK {
		t.Errorf("state %+v", e.planState())
	}
}

// Each refusal stops the chat with one row of its own, asks OpenAI once, and leaves the chat's
// model and the fallback alone.
func TestPlanStopsTheChat(t *testing.T) {
	const limit = "subscription_sharing_usage_limit_exceeded"
	for i, c := range []struct {
		code   string
		status int
		kind   string
	}{
		{limit, 429, planStopLimit},
		{limit, 200, planStopLimit}, // (once the answer began)
		{"subscription_sharing_workplace_individual_usage_limit_exceeded", 429, planStopLimit},
		{"subscription_sharing_user_not_eligible", 403, planStopRefused},
		{"subscription_sharing_unsupported_capability", 400, planStopRefused},
		{"chatpass_v2_scope_not_authorized", 403, planStopReconnect},
	} {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			fake := installFakeDocker(t)
			e, s, _ := planEngine(t, chatgptstandin.Options{Fail: c.code, Status: c.status})
			p := planConnected(t, e, s)
			other, err := e.st.CreateProvider("OpenAI", KindOpenAI, "https://api.openai.com/v1", "sk-1")
			if err != nil {
				t.Fatal(err)
			}
			if err := e.st.SyncModels(other.ID, []string{"gpt-x"}, nil); err != nil {
				t.Fatal(err)
			}
			th := planChat(t, e, p)
			consentToPlan(t, e)
			pr, _ := e.st.Project(th.ProjectID)
			pr.FallbackModel = other.ID + "/gpt-x"
			if err := e.st.UpdateProject(pr); err != nil {
				t.Fatal(err)
			}
			seedRunningChat(t, fake, e, th.ID)
			rt, err := e.runtime(th.ID)
			if err != nil {
				t.Fatal(err)
			}
			postEvents(t, rt, `{"type":"run_started","payload":{}}`)
			for range 3 { // (OpenCode trying again)
				planSend(e, th.ID, planStep)
			}
			postEvents(t, rt, `{"type":"error","payload":{"message":"agent error: 400 stand-in"}}`,
				`{"type":"run_finished","payload":{"stop_reason":"error"}}`)
			asked := 0
			s.Look(func(s *chatgptstandin.Server) { asked = s.Asked })
			if asked != 1 {
				t.Errorf("OpenAI was asked %d times", asked)
			}
			errs := errorPayloads(t, e, th.ID)
			if len(errs) != 1 || errs[0]["kind"] != c.kind || errs[0]["code"] != c.code {
				t.Fatalf("errors %v", errs)
			}
			cur, _ := e.st.Thread(th.ID)
			if cur.Status != "error" || cur.ModelID != th.ModelID {
				t.Errorf("status %q, model %q", cur.Status, cur.ModelID)
			}
			if evs, _ := e.st.RecentEvents(th.ID, []string{"rate_limited", "handoff"}, 5); len(evs) != 0 {
				t.Errorf("also said: %v", evs)
			}
			// a compaction OpenCode ends without an error says it too
			postEvents(t, rt, `{"type":"run_started","payload":{"compact":true}}`)
			planSend(e, th.ID, planStep)
			postEvents(t, rt, `{"type":"run_finished","payload":{"stop_reason":"end_turn","compact":true}}`)
			if errs := errorPayloads(t, e, th.ID); len(errs) != 2 || errs[1]["kind"] != c.kind {
				t.Errorf("after the compaction: %v", errs)
			}
			// the next turn asks again, and an answer clears the limit
			s.Set(func(o *chatgptstandin.Options) { o.Fail = "" })
			postEvents(t, rt, `{"type":"run_started","payload":{}}`)
			if rec := planSend(e, th.ID, planStep); rec.Code != 200 || e.planState().State != planOK {
				t.Errorf("after it: %d, %+v", rec.Code, e.planState())
			}
			if limited := e.planState().LastLimitAt > 0; limited != (c.kind == planStopLimit) {
				t.Errorf("last limit %v", e.planState().LastLimitAt)
			}
		})
	}
}

// OpenAI unable to check the usage is an outage: the chat waits, as for any model.
func TestPlanUnavailableIsAnOutage(t *testing.T) {
	e, s, _ := planEngine(t, chatgptstandin.Options{Fail: "subscription_sharing_usage_unavailable", Status: 503})
	p := planConnected(t, e, s)
	th := planChat(t, e, p)
	consentToPlan(t, e)
	if rec := planSend(e, th.ID, planStep); rec.Code != 503 {
		t.Fatalf("%d", rec.Code)
	}
	if e.planStopOfChat(th.ID) != nil || !e.modelFailedFresh(th.ID) {
		t.Error("not taken for an outage")
	}
}

func TestPlanAutomationsNeedTheirOwnConsent(t *testing.T) {
	e, s, _ := planEngine(t, chatgptstandin.Options{})
	p := planConnected(t, e, s)
	th := planChat(t, e, p)
	yes, no := true, false
	if _, err := e.SetPlanConsent(KindChatGPTPlan, nil, &yes); err == nil {
		t.Error("automations allowed before chats")
	}
	consentToPlan(t, e)
	th.Automation = "au_1"
	helper := &store.Thread{ProjectID: th.ProjectID, Kind: "sub", ParentID: th.ID, ModelID: th.ModelID}
	auto := &store.Thread{ProjectID: th.ProjectID, Kind: "chat", ModelID: th.ModelID, Automation: "au_1"}
	if err := e.st.CreateThread(auto); err != nil {
		t.Fatal(err)
	}
	helper.ParentID = auto.ID
	if err := e.st.CreateThread(helper); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{auto.ID, helper.ID} {
		if rec := planSend(e, id, planStep); rec.Code != 400 || !strings.Contains(rec.Body.String(), "automation") {
			t.Errorf("without it: %d %s", rec.Code, rec.Body)
		}
		e.planStops.Delete(id)
	}
	if e.planAutomationRefused(th.ModelID) == nil {
		t.Error("an automation would start")
	}
	if v, err := e.SetPlanConsent(KindChatGPTPlan, nil, &yes); err != nil || !v.ChatGPTPlan.Automations {
		t.Fatalf("%+v, %v", v, err)
	}
	if rec := planSend(e, helper.ID, planStep); rec.Code != 200 || e.planAutomationRefused(th.ModelID) != nil {
		t.Errorf("with it: %d", rec.Code)
	}
	if v, err := e.SetPlanConsent(KindChatGPTPlan, nil, &no); err != nil || v.ChatGPTPlan.Automations || !v.ChatGPTPlan.Consent {
		t.Errorf("taken back: %+v, %v", v, err)
	}
	if _, err := e.SetPlanConsent(KindChatGPTPlan, &no, nil); err == nil {
		t.Error("the plan's use taken back without disconnecting")
	}
}

func TestPlanDisconnect(t *testing.T) {
	for _, fail := range []bool{false, true} {
		e, s, _ := planEngine(t, chatgptstandin.Options{RevokeFail: fail})
		p := planConnected(t, e, s)
		consentToPlan(t, e)
		th := planChat(t, e, p)
		tok, _ := e.st.PlanTokens(p.ID)
		st := e.planState()
		warning, err := e.DeleteProvider(p.ID)
		if err != nil || (warning != "") != fail {
			t.Fatalf("warning %q, %v", warning, err)
		}
		s.Look(func(s *chatgptstandin.Server) {
			if !fail && !slices.Contains(s.Revoked, tok.Refresh) {
				t.Error("the session wasn't ended at OpenAI")
			}
		})
		if _, err := e.st.PlanTokens(p.ID); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("tokens left: %v", err)
		}
		got := e.planState()
		if got.ConsentAt != 0 || got.ClientID != st.ClientID || got.HostID != st.HostID || got.Account != "" {
			t.Errorf("state %+v", got)
		}
		if rec := planSend(e, th.ID, planStep); rec.Code != 400 || !strings.Contains(rec.Body.String(), planStopReconnect) || e.planStopOfChat(th.ID) == nil {
			t.Errorf("a chat on it: %d %s", rec.Code, rec.Body)
		}
		s.Set(func(o *chatgptstandin.Options) { o.RevokeFail = false })
		if again, err := planSignIn(t, e, s, false); err != nil || e.planState().ClientID != st.ClientID || again.ID != p.ID {
			t.Errorf("signing in again: %+v, %v", again, err)
		}
	}
}

// Nothing of Switchboard's own runs on the plan, and nothing else stands in for signing in.
func TestPlanOwnCallsRefused(t *testing.T) {
	e, s, _ := planEngine(t, chatgptstandin.Options{})
	p := planConnected(t, e, s)
	ctx := context.Background()
	full, _ := e.st.Provider(p.ID)
	if _, _, err := complete(ctx, full, "gpt-6.2-sol", "", "hi"); !errors.Is(err, errPlanOwnCalls) {
		t.Errorf("a completion: %v", err)
	}
	if err := operatorRefused(modelKind(e.st, p.ID+"/gpt-6.2-sol")); err == nil {
		t.Error("Operator takes it")
	}
	if _, _, err := NormalizeProvider(KindChatGPTPlan, "", "tok"); err == nil {
		t.Error("added with a pasted token")
	}
	key := "sk-other"
	if _, _, err := e.PatchProvider(ctx, p.ID, ProviderPatch{APIKey: &key}); err == nil {
		t.Error("its key was replaced")
	}
	asked := 0
	s.Look(func(s *chatgptstandin.Server) { asked = s.Asked })
	if asked != 0 {
		t.Errorf("OpenAI was asked %d times", asked)
	}
	b, _ := json.Marshal(p)
	tok, _ := e.st.PlanTokens(p.ID)
	if strings.Contains(string(b), tok.Access) || strings.Contains(string(b), tok.Refresh) {
		t.Error("the provider's JSON carries a token")
	}
}

// OpenAI refusing the code: its page once more, under the same registration, then a plain
// refusal that doesn't guess which plan the account has.
func TestPlanSignInOnceMore(t *testing.T) {
	for refusals := 1; refusals <= 2; refusals++ {
		e, s, _ := planEngine(t, chatgptstandin.Options{RefuseCode: refusals})
		_, err := planSignIn(t, e, s, false)
		var again *PlanAuthAgain
		if !errors.As(err, &again) {
			t.Fatalf("got %v", err)
		}
		client := e.planState().PendingClient
		if client == "" || !strings.Contains(again.URL, "client_id="+client+"&") {
			t.Fatalf("the second page %s, client %q", again.URL, client)
		}
		back, err := s.Approve(again.URL)
		if err != nil {
			t.Fatal(err)
		}
		p, err := e.CompletePlanAuth(context.Background(), PlanAuthReturn{State: again.State, Redirect: back})
		if refusals == 1 {
			if err != nil || p.ChatGPTPlan.State != planOK {
				t.Errorf("the second try: %v", err)
			}
			continue
		}
		if err == nil || errors.As(err, &again) || !strings.Contains(err.Error(), "Plus or Pro is needed") {
			t.Errorf("refused twice: %v", err)
		}
		if _, err := e.planProvider(); !errors.Is(err, store.ErrNotFound) {
			t.Error("a provider was left")
		}
		// that account's registration isn't another account's
		s.Set(func(o *chatgptstandin.Options) { o.Account = "ana@example.com" })
		if p, err := planSignIn(t, e, s, true); err != nil || p.ChatGPTPlan.Account != "ana@example.com" {
			t.Errorf("another account after it: %v", err)
		}
	}
}
