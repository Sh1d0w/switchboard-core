package core

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The user's ChatGPT plan, through OpenAI's own programme for open-source apps (Sign in with
// ChatGPT, with ChatGPT plan usage). The browser signs in at OpenAI and comes back to the app's
// listener; this server exchanges the code and is the only place the tokens are ever held or
// renewed. Chats reach OpenAI through the gateway, which signs their requests (net.go) and
// sends them nowhere but to planAPI. It is a kind of its own: never merged with the OpenAI API
// key's, and never swapped for it when the plan runs out.
//
// Not checked with a real account: everything here follows OpenAI's documents
// (developers.openai.com/siwc/token-sharing-open-source) and runs against a stand-in.

const KindChatGPTPlan = store.ChatGPTPlanKind

// PlanUsageURL is where OpenAI shows what is left of a plan; nothing on this route reports it.
const PlanUsageURL = "https://chatgpt.com/settings/usage"

const (
	planResource  = "https://api.openai.com/v1"
	planScopes    = "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct"
	planUseScope  = "chatgpt.tokens.use.direct"
	planNewClient = "dynamic_agent_client" // the first sign-in's client id; OpenAI answers with one of the account's own
	planSetting   = "chatgpt_plan"         // planState
	planLock      = "chatgpt-plan"         // one sign-in, renewal or disconnect at a time

	planAuthTTL     = 10 * time.Minute
	maxPlanAuths    = 16
	planRenewBefore = time.Minute
	// a refused renewal isn't tried again before this, and then only for a chat that asks
	planRefusedWait = 10 * time.Minute
	// OpenAI's sign-in out of reach: nor before this
	planUnreachableWait = 30 * time.Second
)

// planEndpoints are where the plan's requests go, fixed here: no stored address is ever used.
type planEndpoints struct {
	issuer, authorize, token, revoke, jwks string
	api                                    string // with /v1
}

var planAPI = planEndpointsAt("https://auth.openai.com", planResource)

func planEndpointsAt(issuer, api string) planEndpoints {
	return planEndpoints{issuer: issuer, authorize: issuer + "/api/accounts/authorize", token: issuer + "/api/accounts/oauth/token",
		revoke: issuer + "/api/accounts/oauth/revoke", jwks: issuer + "/.well-known/jwks.json", api: api}
}

func init() {
	if v := os.Getenv("SB_CHATGPT_PLAN_API"); v != "" {
		if err := UseChatGPTPlanStandIn(v); err != nil {
			log.Printf("SB_CHATGPT_PLAN_API ignored: %v", err)
		}
	}
}

// UseChatGPTPlanStandIn points the ChatGPT plan's sign-in and API at a stand-in, for
// development: https anywhere, plain http only on this computer.
func UseChatGPTPlanStandIn(raw string) error {
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || u.Host == "" || u.Path != "" || u.RawQuery != "" {
		return errors.New("an http(s) address without a path is required")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && isLoopbackHost(u.Hostname())) {
		return errors.New("plain http only for a stand-in on this computer (127.0.0.1, ::1, localhost)")
	}
	planAPI = planEndpointsAt(u.String(), u.String()+"/v1")
	k := kinds[KindChatGPTPlan]
	k.baseURL = planAPI.api
	kinds[KindChatGPTPlan] = k
	log.Printf("!!! SB_CHATGPT_PLAN_API: the ChatGPT plan is a stand-in at %s (sign-ins and chats go there) !!!", u)
	return nil
}

// ---------- what is kept about it (no token: those are store.PlanTokens) ----------

// planState is kept through a disconnect and in backups: signing in again to the same account
// reuses its client id, as OpenAI asks.
type planState struct {
	HostID   string `json:"host_id"`   // this server, to OpenAI: made once
	ClientID string `json:"client_id"` // issued to Switchboard for this account
	Subject  string `json:"subject"`
	Account  string `json:"account"` // its email address, to show
	// PendingClient was issued in a sign-in that didn't finish: the next one uses it
	PendingClient string `json:"pending_client,omitempty"`
	// AskAgain: the last sign-in left plan use out, so OpenAI's consent page must show again
	AskAgain bool `json:"ask_again,omitempty"`

	ConsentAt     int64  `json:"consent_at"`     // the user agreed that chats use the plan
	AutomationsAt int64  `json:"automations_at"` // …and, separately, automations
	State         string `json:"state"`          // planOK, planLimit or planReconnect
	Detail        string `json:"detail,omitempty"`
	LastLimitAt   int64  `json:"last_limit_at"`
	RefusedAt     int64  `json:"refused_at,omitempty"` // OpenAI refused a renewal
}

const (
	planOK        = "ok"
	planLimit     = "limit"
	planReconnect = "reconnect"
)

func (e *Engine) planState() planState {
	var s planState
	_ = json.Unmarshal([]byte(e.st.Setting(planSetting)), &s)
	s.State = cmp.Or(s.State, planOK)
	return s
}

// updatePlanState changes the state; every app hears of it when it changed.
func (e *Engine) updatePlanState(change func(*planState)) error {
	e.planStateMu.Lock()
	was := e.planState()
	s := was
	change(&s)
	if s == was {
		e.planStateMu.Unlock()
		return nil
	}
	err := e.st.SetSetting(planSetting, jsonString(s))
	e.planStateMu.Unlock()
	if err == nil {
		e.emitPlan()
	}
	return err
}

func (e *Engine) emitPlan() {
	if p, err := e.planProvider(); err == nil {
		e.Emit("", "", "provider", p, true)
	}
}

// planProvider is the server's ChatGPT plan (store.ErrNotFound: none), as the apps see it.
func (e *Engine) planProvider() (*store.Provider, error) {
	ps, err := e.st.Providers()
	if err != nil {
		return nil, err
	}
	for i := range ps {
		if ps[i].Kind == KindChatGPTPlan {
			e.fillPlan(&ps[i])
			return &ps[i], nil
		}
	}
	return nil, store.ErrNotFound
}

// Providers are the providers, the ChatGPT plan's with its account and state.
func (e *Engine) Providers() ([]store.Provider, error) {
	ps, err := e.st.Providers()
	for i := range ps {
		e.fillPlan(&ps[i])
	}
	return ps, err
}

func (e *Engine) fillPlan(p *store.Provider) {
	if p.Kind != KindChatGPTPlan {
		return
	}
	s := e.planState()
	if !p.HasKey { // (a restore: a backup holds no sign-in)
		s.State, s.Detail = planReconnect, "This server has no ChatGPT sign-in. Sign in again."
	}
	p.ChatGPTPlan = &store.ChatGPTPlan{Account: s.Account, State: s.State, Detail: s.Detail, LastLimitAt: s.LastLimitAt,
		Consent: s.ConsentAt > 0, Automations: s.AutomationsAt > 0, UsageURL: PlanUsageURL}
}

// SetPlanConsent records what the user allows the plan to be used for: use (their chats) can
// only be taken back by disconnecting, automations at any time.
func (e *Engine) SetPlanConsent(use, automations *bool) (*store.Provider, error) {
	l := e.lock(planLock) // (a disconnect resets it)
	l.Lock()
	defer l.Unlock()
	if _, err := e.planProvider(); err != nil {
		return nil, err
	}
	if use == nil && automations == nil {
		return nil, errors.New("nothing to change: send use or automations")
	}
	if use != nil && !*use {
		return nil, errors.New("disconnect the ChatGPT plan to stop using it")
	}
	if automations != nil && *automations && use == nil && e.planState().ConsentAt == 0 {
		return nil, errors.New("confirm using your ChatGPT plan first")
	}
	at := e.now().UnixMilli()
	if err := e.updatePlanState(func(s *planState) {
		if use != nil && s.ConsentAt == 0 {
			s.ConsentAt = at
		}
		switch {
		case automations == nil:
		case !*automations:
			s.AutomationsAt = 0
		case s.AutomationsAt == 0:
			s.AutomationsAt = at
		}
	}); err != nil {
		return nil, err
	}
	return e.planProvider()
}

// ---------- signing in ----------

type planAuth struct {
	verifier, nonce, callback string
	client                    string // "" registers a new one
	subject                   string // the account it must be ("" any)
	again                     bool   // the second try, after OpenAI refused the first one's code
	started                   time.Time
}

func randomURLText() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func newHostID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80 // (UUID version 4)
	return fmt.Sprintf("urn:uuid:%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:]), nil
}

// StartPlanAuth begins a sign-in and returns the page the browser opens. The browser comes
// back to callback as given (OpenAI lets only its port vary), so its return is known by state.
// other: with another ChatGPT account than the last one.
func (e *Engine) StartPlanAuth(callback string, other bool) (authURL, state string, err error) {
	if err := validLoopbackCallback(callback); err != nil {
		return "", "", err
	}
	if u, _ := url.Parse(callback); u.Hostname() != "127.0.0.1" {
		return "", "", errors.New("the callback must be http://127.0.0.1:<port>/callback (OpenAI doesn't take localhost)")
	}
	if e.planState().HostID == "" {
		id, err := newHostID()
		if err != nil {
			return "", "", err
		}
		if err := e.updatePlanState(func(s *planState) { s.HostID = cmp.Or(s.HostID, id) }); err != nil {
			return "", "", err
		}
	}
	s := e.planState()
	a := planAuth{callback: callback}
	switch {
	case s.ClientID != "" && !other:
		a.client, a.subject = s.ClientID, s.Subject
	case s.PendingClient != "" && !other: // (it is the account's that was signing in)
		a.client = s.PendingClient
	}
	return e.beginPlanAuth(a)
}

// beginPlanAuth is the page for sign-in a, which it keeps until the browser is back.
func (e *Engine) beginPlanAuth(a planAuth) (authURL, state string, err error) {
	s := e.planState()
	a.started = time.Now()
	for _, v := range []*string{&a.verifier, &a.nonce, &state} {
		if *v, err = randomURLText(); err != nil {
			return "", "", err
		}
	}
	sum := sha256.Sum256([]byte(a.verifier))
	q := url.Values{
		"response_type": {"code"}, "redirect_uri": {a.callback}, "scope": {planScopes}, "resource": {planResource},
		"state": {state}, "nonce": {a.nonce}, "ext_agent_host_id": {s.HostID},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
	}
	if a.client == "" {
		q.Set("agent_name_hint", "Switchboard")
	}
	if a.subject != "" && s.Account != "" {
		q.Set("login_hint", s.Account)
	}
	q.Set("client_id", cmp.Or(a.client, planNewClient))
	if s.AskAgain {
		q.Set("prompt", "consent")
	}
	e.planAuths.Lock()
	oldest := ""
	for k, p := range e.planAuths.m {
		if time.Since(p.started) > planAuthTTL {
			delete(e.planAuths.m, k)
		} else if oldest == "" || p.started.Before(e.planAuths.m[oldest].started) {
			oldest = k
		}
	}
	if len(e.planAuths.m) >= maxPlanAuths {
		delete(e.planAuths.m, oldest)
	}
	if e.planAuths.m == nil {
		e.planAuths.m = map[string]planAuth{}
	}
	e.planAuths.m[state] = a
	e.planAuths.Unlock()
	return planAPI.authorize + "?" + q.Encode(), state, nil
}

// CancelPlanAuth forgets a sign-in the user gave up on, or declined on OpenAI's page.
func (e *Engine) CancelPlanAuth(state string, declined bool) error {
	e.planAuths.Lock()
	_, ok := e.planAuths.m[state]
	delete(e.planAuths.m, state)
	e.planAuths.Unlock()
	if !ok || !declined {
		return nil
	}
	return e.updatePlanState(func(s *planState) { s.AskAgain = true })
}

// PlanAuthReturn is what the browser came back to the app with, or the address it ended on.
type PlanAuthReturn struct {
	State    string `json:"state"`
	Code     string `json:"code"`
	ClientID string `json:"client_id"`
	Error    string `json:"error"`
	Iss      string `json:"iss"`
	Redirect string `json:"redirect"`
}

var planClientID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,200}$`)

// PlanAuthAgain: OpenAI refused the sign-in's code, so the browser goes through its page once
// more, at URL, and comes back to the same callback. OpenAI's guide asks for it, and its page
// then tells someone whose account may not share a plan why.
type PlanAuthAgain struct{ URL, State string }

func (*PlanAuthAgain) Error() string { return "OpenAI asks to sign in once more" }

// CompletePlanAuth finishes a sign-in: it exchanges the code, checks who signed in and that
// they allowed plan use, and saves the tokens. Nothing of the current sign-in changes before
// all of that holds. The code and the tokens are never logged or echoed.
func (e *Engine) CompletePlanAuth(ctx context.Context, in PlanAuthReturn) (*store.Provider, error) {
	if in.Redirect != "" {
		r, err := parseMcpRedirect(in.Redirect)
		if err != nil {
			return nil, err
		}
		if in.State != "" && r.State != in.State {
			return nil, errors.New("that address belongs to another sign-in")
		}
		u, _ := url.Parse(strings.TrimSpace(in.Redirect))
		in = PlanAuthReturn{State: r.State, Code: r.Code, Error: r.Error, Iss: r.Iss, ClientID: u.Query().Get("client_id")}
	}
	e.planAuths.Lock()
	a, ok := e.planAuths.m[in.State]
	delete(e.planAuths.m, in.State)
	e.planAuths.Unlock()
	if in.State == "" || !ok || time.Since(a.started) > planAuthTTL {
		return nil, errors.New("this sign-in expired or was already used; sign in again")
	}
	if in.Iss != "" && in.Iss != planAPI.issuer {
		return nil, errors.New("the sign-in came back from an unexpected server and was refused; sign in again")
	}
	if in.Error != "" {
		if in.Error == "access_denied" {
			_ = e.updatePlanState(func(s *planState) { s.AskAgain = true })
			return nil, errors.New("you didn't allow Switchboard to use your ChatGPT plan; nothing was connected")
		}
		return nil, fmt.Errorf("OpenAI didn't sign you in (%s)", cleanLabel(in.Error, 100))
	}
	if !validCode(in.Code) {
		return nil, errors.New("OpenAI didn't send back a usable code; sign in again")
	}
	client := cmp.Or(a.client, in.ClientID)
	if in.ClientID != "" && in.ClientID != client {
		return nil, errors.New("OpenAI answered for another registration than this account's, so nothing was changed; sign in again, or use a different account")
	}
	if !planClientID.MatchString(client) || client == planNewClient {
		return nil, errors.New("OpenAI didn't finish registering Switchboard; sign in again")
	}
	if a.subject == "" { // (issued already: signing in again must not register another)
		if err := e.updatePlanState(func(s *planState) { s.PendingClient = client }); err != nil {
			return nil, err
		}
	}
	// (once the code is used up, a client that goes away must not lose what it bought)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 90*time.Second)
	defer cancel()
	tok, err := planTokenRequest(ctx, url.Values{"grant_type": {"authorization_code"}, "client_id": {client}, "code": {in.Code},
		"code_verifier": {a.verifier}, "redirect_uri": {a.callback}, "resource": {planResource}})
	var refused *oauthError
	switch {
	case errors.As(err, &refused) && refused.Code == "invalid_grant" && a.again:
		return nil, errors.New("OpenAI didn't allow this account to share its plan. Plus or Pro is needed.")
	case errors.As(err, &refused) && refused.Code == "invalid_grant":
		page, state, err := e.beginPlanAuth(planAuth{callback: a.callback, client: client, subject: a.subject, again: true})
		if err != nil {
			return nil, err
		}
		return nil, &PlanAuthAgain{page, state}
	case err != nil:
		return nil, err
	}
	p, err := e.keepPlanSignIn(ctx, a, client, tok)
	if err != nil {
		if rerr := planRevoke(ctx, client, tok.Refresh); rerr != nil {
			log.Printf("ChatGPT plan: a sign-in that wasn't kept couldn't be revoked: %v", rerr)
		}
		return nil, err
	}
	return p, nil
}

func (e *Engine) keepPlanSignIn(ctx context.Context, a planAuth, client string, tok *planTokenAnswer) (*store.Provider, error) {
	who, err := verifyPlanID(ctx, tok.IDToken, client, a.nonce, tok.at)
	if err != nil {
		return nil, err
	}
	if a.subject != "" && who.Subject != a.subject {
		return nil, errors.New("that is another ChatGPT account than the one connected before; choose “Use a different account” to switch")
	}
	if !slices.Contains(strings.Fields(tok.Scope), planUseScope) {
		_ = e.updatePlanState(func(s *planState) { s.AskAgain = true })
		return nil, errors.New("the sign-in didn't include permission to use your ChatGPT plan; sign in again and allow it")
	}
	if tok.Access == "" || tok.Refresh == "" {
		return nil, errors.New("OpenAI didn't send the tokens it should have; sign in again")
	}
	l := e.lock(planLock)
	l.Lock()
	defer l.Unlock()
	p, err := e.planProvider()
	if errors.Is(err, store.ErrNotFound) {
		var name string
		if name, err = e.st.FreeProviderName("ChatGPT plan"); err == nil {
			p, err = e.st.CreateProvider(name, KindChatGPTPlan, planAPI.api, "")
		}
	}
	if err != nil {
		return nil, err
	}
	old, err := e.st.PlanTokens(p.ID)
	if err != nil {
		return nil, err
	}
	oldClient := e.planState().ClientID
	if err := e.st.SetPlanTokens(p.ID, tok.stored(e.now()), true); err != nil {
		return nil, err
	}
	if err := e.updatePlanState(func(s *planState) {
		if s.Subject != who.Subject { // (what one account's owner agreed to isn't another's)
			s.ConsentAt, s.AutomationsAt, s.LastLimitAt = 0, 0, 0
		}
		s.ClientID, s.Subject, s.Account = client, who.Subject, cleanLabel(who.Email, 200)
		s.PendingClient, s.AskAgain = "", false
		s.State, s.Detail, s.RefusedAt = planOK, "", 0
	}); err != nil {
		if rerr := e.st.SetPlanTokens(p.ID, old, true); rerr != nil { // (the caller ends the new ones)
			log.Printf("ChatGPT plan: putting the last sign-in back: %v", rerr)
		}
		return nil, err
	}
	if old.Refresh != "" && old.Refresh != tok.Refresh {
		e.goBG(func() {
			ctx, cancel := context.WithTimeout(e.bgCtx, 15*time.Second)
			defer cancel()
			if err := planRevoke(ctx, oldClient, old.Refresh); err != nil {
				log.Printf("ChatGPT plan: ending the replaced sign-in: %v", err)
			}
		})
	}
	return e.planProvider()
}

// planTokenAnswer is the token endpoint's answer.
type planTokenAnswer struct {
	Access   string          `json:"access_token"`
	Refresh  string          `json:"refresh_token"`
	IDToken  string          `json:"id_token"`
	Expires  int64           `json:"expires_in"`
	Scope    string          `json:"scope"`
	Earliest json.RawMessage `json:"earliest_refresh_at"`
	at       time.Time       // OpenAI's own clock as it answered: this server's may be off
}

func (t *planTokenAnswer) stored(now time.Time) store.PlanTokens {
	life := time.Hour // (OpenAI's documented life, should it not say)
	if t.Expires > 0 {
		life = time.Duration(t.Expires) * time.Second
	}
	earliest := planTime(t.Earliest)
	if earliest > 0 { // (to this server's clock)
		earliest += now.UnixMilli() - t.at.UnixMilli()
	}
	return store.PlanTokens{Access: t.Access, Refresh: t.Refresh, Expires: now.Add(life).UnixMilli(), EarliestRefresh: earliest}
}

// planTime reads earliest_refresh_at, a number (unix seconds) or a date as text: 0 when neither.
func planTime(raw json.RawMessage) int64 {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		if at, err := time.Parse(time.RFC3339, text); err == nil {
			return at.UnixMilli()
		}
		raw = json.RawMessage(text)
	}
	if secs, err := strconv.ParseFloat(string(raw), 64); err == nil && secs > 0 && secs < 1e11 {
		return int64(secs * 1000)
	}
	return 0
}

func planPost(ctx context.Context, address string, form url.Values) (*http.Response, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", address, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Switchboard")
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, nil, errPlanUnreachable
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, nil, errPlanUnreachable
	}
	return resp, b, nil
}

var errPlanUnreachable = errors.New("couldn't reach OpenAI's sign-in service; try again shortly")

// planTokenRequest asks the token endpoint. A refusal is an *oauthError, with OpenAI's code
// and none of its text (it may quote what was sent).
func planTokenRequest(ctx context.Context, form url.Values) (*planTokenAnswer, error) {
	resp, b, err := planPost(ctx, planAPI.token, form)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, &oauthError{Code: planErrorOf(b).code, Status: resp.StatusCode}
	}
	var t planTokenAnswer
	if json.Unmarshal(b, &t) != nil || t.Access == "" {
		return nil, errors.New("OpenAI's sign-in service sent an answer that can't be read")
	}
	if t.at, err = http.ParseTime(resp.Header.Get("Date")); err != nil {
		t.at = time.Now()
	}
	return &t, nil
}

// planRevoke ends a sign-in at OpenAI (a token that no longer works counts as ended).
func planRevoke(ctx context.Context, client, refresh string) error {
	if client == "" || refresh == "" {
		return nil
	}
	var err error
	for range 2 {
		var resp *http.Response
		resp, _, err = planPost(ctx, planAPI.revoke, url.Values{"token": {refresh}, "token_type_hint": {"refresh_token"}, "client_id": {client}})
		if err == nil && resp.StatusCode == http.StatusOK {
			return nil
		}
		if err == nil {
			if err = fmt.Errorf("OpenAI answered HTTP %d", resp.StatusCode); resp.StatusCode < 500 {
				break
			}
		}
	}
	return err
}

// disconnectPlan ends the sign-in at OpenAI and removes the provider with its tokens, whether
// or not OpenAI confirmed: confirmed says which.
func (e *Engine) disconnectPlan(id string) (confirmed bool, err error) {
	l := e.lock(planLock)
	l.Lock()
	defer l.Unlock()
	tok, err := e.st.PlanTokens(id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		log.Printf("ChatGPT plan: reading the sign-in to end it: %v", err) // (removed all the same)
	}
	ctx, cancel := context.WithTimeout(e.bgCtx, 15*time.Second)
	defer cancel()
	rerr := err
	if err == nil {
		rerr = planRevoke(ctx, e.planState().ClientID, tok.Refresh)
	}
	if rerr != nil {
		log.Printf("ChatGPT plan: OpenAI didn't confirm the disconnection: %v", rerr)
	}
	if err := e.st.DeleteProvider(id); err != nil {
		return false, err
	}
	return rerr == nil, e.updatePlanState(func(s *planState) {
		s.ConsentAt, s.AutomationsAt, s.LastLimitAt, s.RefusedAt = 0, 0, 0, 0
		s.State, s.Detail, s.Account = planOK, "", ""
	})
}

// ---------- the access token ----------

// errPlanSignIn: only the user can fix it, by signing in again.
type errPlanSignIn struct{ why string }

func (e errPlanSignIn) Error() string { return e.why }

const (
	planSignInLost   = "OpenAI no longer accepts this ChatGPT sign-in."
	planDisconnected = "This server's ChatGPT plan is disconnected."
)

// planRenewalOver are the refusals that end a refresh token (OpenAI's list).
var planRenewalOver = []string{"invalid_grant", "invalid_refresh_token", "token_expired", "refresh_token_expired",
	"refresh_token_invalidated", "refresh_token_reused", "invalid_client"}

// planToken is an access token that works now, renewed when it is about to end or when failed
// (the one a request was just refused with) is still the current one. One renewal runs at a
// time, never before OpenAI's earliest_refresh_at, and the rotated tokens are saved before the
// new one is used. A refused renewal keeps the tokens: the access token serves until it ends,
// and a chat that asks later tries once more (some apps report refusals that pass:
// github.com/openai/sign-in-with-chatgpt-devkit/issues/5).
func (e *Engine) planToken(ctx context.Context, id, failed string) (string, error) {
	l := e.lock(planLock)
	l.Lock()
	defer l.Unlock()
	t, err := e.st.PlanTokens(id)
	if errors.Is(err, store.ErrNotFound) {
		return "", errPlanSignIn{planDisconnected}
	}
	if err != nil {
		return "", err
	}
	if t.Refresh == "" {
		return "", errPlanSignIn{"This server has no ChatGPT sign-in."}
	}
	now := e.now()
	alive := t.Access != "" && now.UnixMilli() < t.Expires && t.Access != failed
	if alive && (failed != "" || now.Add(planRenewBefore).UnixMilli() < t.Expires || now.UnixMilli() < t.EarliestRefresh) {
		return t.Access, nil
	}
	s := e.planState()
	switch {
	case now.UnixMilli() < t.EarliestRefresh:
		return "", errPlanSignIn{planSignInLost}
	case s.RefusedAt > 0 && now.Sub(time.UnixMilli(s.RefusedAt)) < planRefusedWait:
		if alive {
			return t.Access, nil
		}
		return "", errPlanSignIn{cmp.Or(s.Detail, planSignInLost)}
	case now.Sub(e.planUnreachable) < planUnreachableWait: // (every chat's request waits here: one try serves them all)
		if alive {
			return t.Access, nil
		}
		return "", errors.New("OpenAI's sign-in service can't be reached")
	}
	// (its own time: a rotated token must not be lost because the chat that asked went away)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
	defer cancel()
	ans, err := planTokenRequest(ctx, url.Values{"grant_type": {"refresh_token"}, "client_id": {s.ClientID}, "refresh_token": {t.Refresh}, "resource": {planResource}})
	var refused *oauthError
	switch {
	case errors.As(err, &refused) && slices.Contains(planRenewalOver, refused.Code):
		why := planSignInLost
		if refused.Code == "invalid_client" {
			why = "OpenAI no longer knows this server's registration. Use a different account to register again."
		}
		log.Printf("ChatGPT plan: OpenAI refused to renew the sign-in (%s)", refused.Code)
		_ = e.updatePlanState(func(s *planState) {
			s.State, s.Detail, s.RefusedAt = planReconnect, why, now.UnixMilli()
		})
		if alive {
			return t.Access, nil
		}
		return "", errPlanSignIn{why}
	case err != nil:
		e.planUnreachable = e.now()
		if alive {
			return t.Access, nil
		}
		if refused != nil {
			err = fmt.Errorf("OpenAI's sign-in service answered HTTP %d", refused.Status)
		}
		return "", err
	}
	next := ans.stored(now)
	next.Refresh = cmp.Or(next.Refresh, t.Refresh)
	if err := e.st.SetPlanTokens(id, next, false); err != nil {
		return "", fmt.Errorf("saving the renewed ChatGPT sign-in: %w", err)
	}
	if s.State == planReconnect || s.RefusedAt > 0 {
		_ = e.updatePlanState(func(s *planState) { s.State, s.Detail, s.RefusedAt = planOK, "", 0 })
	}
	return next.Access, nil
}

// keepPlanFresh (every minute) renews the sign-in as it ends though no chat asks: a refresh
// token lasts 30 days from its last use. A refused one isn't tried again here.
func (e *Engine) keepPlanFresh(ctx context.Context) {
	p, err := e.planProvider()
	if err != nil || !p.HasKey || e.planState().RefusedAt > 0 {
		return
	}
	if _, err := e.planToken(ctx, p.ID, ""); err != nil && ctx.Err() == nil {
		log.Printf("ChatGPT plan: renewing the sign-in: %v", err)
	}
}

// ---------- models ----------

// planModels is the account's own model list, in OpenAI's order.
func (e *Engine) planModels(ctx context.Context, id string) ([]string, map[string]store.Caps, error) {
	tok, err := e.planToken(ctx, id, "")
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", planAPI.api+"/models", nil)
	if err != nil {
		return nil, nil, err
	}
	planHeaders(req.Header, tok)
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, nil, errors.New("couldn't reach OpenAI")
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode != http.StatusOK {
		if stop := planStopOf(resp.StatusCode, planErrorOf(b)); stop != nil {
			return nil, nil, errors.New(stop.Message)
		}
		return nil, nil, fmt.Errorf("OpenAI answered HTTP %d", resp.StatusCode)
	}
	return readPlanModels(b)
}

func readPlanModels(b []byte) ([]string, map[string]store.Caps, error) {
	var r struct {
		Models []struct {
			Slug       string   `json:"slug"`
			Name       string   `json:"display_name"`
			Visibility string   `json:"visibility"`
			Context    int      `json:"context_window"`
			Input      []string `json:"input_modalities"`
			Efforts    []struct {
				Effort string `json:"effort"`
			} `json:"supported_reasoning_levels"`
			DefaultEffort string `json:"default_reasoning_level"`
		} `json:"models"`
	}
	if err := json.Unmarshal(b, &r); err != nil || r.Models == nil {
		return nil, nil, errors.New("OpenAI sent a model list that can't be read")
	}
	yes := true
	var names []string
	caps := map[string]store.Caps{}
	for _, m := range r.Models {
		if m.Visibility != "list" || m.Slug == "" || len(m.Slug) > 200 || strings.ContainsFunc(m.Slug, func(c rune) bool { return c <= ' ' || c > '~' || c == '`' }) {
			continue
		}
		if _, dup := caps[m.Slug]; dup {
			continue
		}
		c := store.Caps{Tools: &yes, Label: cleanLabel(m.Name, 80), Context: max(m.Context, 0)}
		if m.Input != nil {
			sees := slices.Contains(m.Input, "image")
			c.Vision = &sees
		}
		if m.Efforts != nil {
			c.Efforts = []string{}
			for _, level := range effortLevels {
				if slices.ContainsFunc(m.Efforts, func(x struct {
					Effort string `json:"effort"`
				}) bool {
					return x.Effort == level
				}) {
					c.Efforts = append(c.Efforts, level)
				}
			}
			reasons := len(m.Efforts) > 0
			c.Reason = &reasons
			if slices.Contains(c.Efforts, m.DefaultEffort) {
				c.DefaultEffort = m.DefaultEffort
			}
		}
		names = append(names, m.Slug)
		caps[m.Slug] = c
	}
	return names, caps, nil
}

// ---------- what the plan is not used for ----------

var errPlanOwnCalls = errors.New("a ChatGPT plan's models answer agents only, not Switchboard's own calls (titles, advisor, Operator, model tests, memory search)")

// ownCallsRefused: a kind whose sign-in answers agents only, through the gateway (nil: it takes
// Switchboard's own calls).
func ownCallsRefused(kind string) error {
	switch kind {
	case KindClaudeSub:
		return errClaudeSubOwnCalls
	case KindChatGPTPlan:
		return errPlanOwnCalls
	}
	return nil
}

// operatorRefused: Operator runs on Switchboard's own model client, which can't use a sign-in.
func operatorRefused(kind string) error {
	switch kind {
	case KindClaudeSub:
		return errClaudeSubOperator
	case KindChatGPTPlan:
		return errors.New("a ChatGPT plan's model can't run Operator: it answers agents only; choose a model of an API key or a self-hosted one in Settings → Operator")
	}
	return nil
}

// modelKind is the kind of a model's provider ("" when either is gone; no key is read).
func modelKind(st *store.Store, modelID string) string {
	m, err := st.Model(modelID)
	if err != nil {
		return ""
	}
	kind, _ := st.ProviderKind(m.ProviderID)
	return kind
}

const planNoAutomations = "automations may not use your ChatGPT plan yet: allow it in Settings → Models, or pick another model"

// planAutomationRefused: an automation (or a tidy nobody asked for) would run on the ChatGPT
// plan without the user's separate consent.
func (e *Engine) planAutomationRefused(modelID string) bool {
	return modelKind(e.st, modelID) == KindChatGPTPlan && e.planState().AutomationsAt == 0
}

// automated: the chat, or one that started it, is an automation's run or a tidy nobody asked for.
func (e *Engine) automated(t *store.Thread) bool {
	for range 32 { // (a chat's tree is shallow; never a loop)
		if t.Automation != "" {
			return true
		}
		if r := e.tidyRunOf(t.ID); r != nil && r.Trigger != "manual" {
			return true
		}
		if t.ParentID == "" {
			return false
		}
		p, err := e.st.Thread(t.ParentID)
		if err != nil {
			return false
		}
		t = p
	}
	return false
}
