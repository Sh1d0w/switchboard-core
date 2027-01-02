package core

import (
	"cmp"
	"context"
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
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The user's Grok plan (an xAI subscription), through the Grok Build SDK with the user's own
// API key (docs.grok.com/build/agents-window/sdk/typescript). The SDK runs in the chat's
// container (runner/grok); the key stays here: the gateway relays the SDK's calls and signs them
// (grokrelay.go). The SDK's traffic is passed on unread, as xAI's terms forbid decoding it.
//
// Not checked with a real account: what follows is from xAI's documents and from what the SDK
// sent to a stand-in.

const KindGrokPlan = store.GrokPlanKind

const (
	GrokUsageURL = "https://grok.com/dashboard/usage"
	GrokKeysURL  = "https://grok.com/dashboard/api-keys"
)

// grokEndpoints are where the plan's requests go, fixed here: no stored address is ever used.
type grokEndpoints struct{ rest, backend string }

var grokAPI = grokEndpoints{rest: "https://api.cursor.com", backend: "https://api2.cursor.sh"}

func init() {
	if v := os.Getenv("SB_GROK_PLAN_API"); v != "" {
		if err := UseGrokPlanStandIn(v); err != nil {
			log.Printf("SB_GROK_PLAN_API ignored: %v", err)
		}
	}
}

// UseGrokPlanStandIn points the Grok plan at a stand-in, for development.
func UseGrokPlanStandIn(raw string) error {
	u, err := standInAddress(raw)
	if err != nil {
		return err
	}
	grokAPI = grokEndpoints{rest: u.String(), backend: u.String()}
	log.Printf("!!! SB_GROK_PLAN_API: the Grok plan is a stand-in at %s (the API key and chats go there) !!!", u)
	return nil
}

var (
	errGrokOwnCalls    = errors.New("a Grok plan's models answer agents only, not Switchboard's own calls (titles, advisor, Operator, model tests, memory search)")
	errGrokUnreachable = errors.New("couldn't reach xAI; try again shortly")
)

// grokRefusal is xAI's answer to a request the key was sent with (nothing of its text: it may
// quote what was sent).
type grokRefusal struct{ status int }

func (r grokRefusal) Error() string { return fmt.Sprintf("xAI answered HTTP %d", r.status) }

func grokRefused(err error) bool {
	var r grokRefusal
	return errors.As(err, &r) && (r.status == http.StatusUnauthorized || r.status == http.StatusForbidden)
}

func grokCall(ctx context.Context, method, address, key, body string, into any) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, address, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Switchboard")
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return errGrokUnreachable
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return errGrokUnreachable
	}
	if resp.StatusCode != http.StatusOK {
		return grokRefusal{resp.StatusCode}
	}
	if json.Unmarshal(b, into) != nil {
		return errors.New("xAI sent an answer that can't be read")
	}
	return nil
}

var grokKeyForm = regexp.MustCompile(`^[A-Za-z0-9._~+/=-]{8,500}$`)

// ConnectGrokPlan saves the user's API key once xAI takes it, for a new plan or in place of the
// key before.
func (e *Engine) ConnectGrokPlan(ctx context.Context, key string) (*store.Provider, error) {
	key = strings.TrimSpace(key)
	if !grokKeyForm.MatchString(key) {
		return nil, errors.New("that isn't a Grok API key: copy it whole from " + GrokKeysURL)
	}
	var me struct {
		Email string `json:"userEmail"`
		Name  string `json:"apiKeyName"`
	}
	if err := grokCall(ctx, "GET", grokAPI.rest+"/v1/me", key, "", &me); grokRefused(err) {
		return nil, errors.New("xAI didn't accept this API key; check it, or make a new one at " + GrokKeysURL)
	} else if err != nil {
		return nil, err
	}
	token, err := grokExchange(ctx, key)
	if grokRefused(err) {
		return nil, errors.New("xAI doesn't let this API key sign in to the SDK: make one with “Run agents” and “Sign in to the Grok Build CLI and SDK” at " + GrokKeysURL)
	} else if err != nil {
		return nil, err
	}
	l := e.lock(KindGrokPlan)
	l.Lock()
	defer l.Unlock()
	p, err := e.planProviderOf(KindGrokPlan)
	switch {
	case errors.Is(err, store.ErrNotFound):
		name, nerr := e.st.FreeProviderName("Grok plan")
		if nerr != nil {
			return nil, nerr
		}
		p, err = e.st.CreateProvider(name, KindGrokPlan, kinds[KindGrokPlan].baseURL, key)
	case err == nil:
		err = e.st.SetProviderKey(p.ID, key)
	}
	if err != nil {
		return nil, err
	}
	e.grok.keep(key, token)
	account := cleanLabel(cmp.Or(me.Email, me.Name), 200)
	if err := e.updatePlanStateOf(KindGrokPlan, func(s *planState) {
		if s.Account != account || me.Email == "" { // (what one account's owner agreed to isn't another's, and a key's name doesn't tell whose it is)
			s.ConsentAt, s.AutomationsAt, s.LastLimitAt = 0, 0, 0
		}
		s.Account, s.State, s.Detail = account, planOK, ""
	}); err != nil {
		return nil, err
	}
	return e.planProviderOf(KindGrokPlan)
}

func (e *Engine) disconnectGrokPlan(id string) error {
	l := e.lock(KindGrokPlan)
	l.Lock()
	defer l.Unlock()
	if err := e.st.DeleteProvider(id); err != nil {
		return err
	}
	e.grok.keep("", "")
	return e.updatePlanStateOf(KindGrokPlan, func(s *planState) { *s = planState{State: planOK} })
}

// grokExchange signs the key in, as the SDK does by itself before its calls.
func grokExchange(ctx context.Context, key string) (string, error) {
	var t struct {
		Access string `json:"accessToken"`
	}
	if err := grokCall(ctx, "POST", grokAPI.backend+"/auth/exchange_user_api_key", key, "{}", &t); err != nil {
		return "", err
	}
	if t.Access == "" {
		return "", errors.New("xAI sent no session for this API key")
	}
	return t.Access, nil
}

// grokSession is the session token the key was last exchanged for, in memory only.
type grokSession struct {
	mu         sync.Mutex
	key, token string
}

func (s *grokSession) keep(key, token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.key, s.token = key, token
}

// grokToken is a session token for the key; failed is the one xAI just refused.
func (e *Engine) grokToken(ctx context.Context, key, failed string) (string, error) {
	if key == "" {
		return "", errPlanSignIn{planKinds[KindGrokPlan].noSignIn}
	}
	s := &e.grok
	s.mu.Lock() // (one exchange serves every chat that waits)
	defer s.mu.Unlock()
	if s.key == key && s.token != "" && s.token != failed {
		return s.token, nil
	}
	token, err := grokExchange(ctx, key)
	if grokRefused(err) {
		return "", errPlanSignIn{planKinds[KindGrokPlan].lost}
	}
	if err != nil {
		return "", err
	}
	s.key, s.token = key, token
	return token, nil
}

// grokModels is the account's own model list, in xAI's order.
func grokModels(ctx context.Context, key string) ([]string, map[string]store.Caps, error) {
	if key == "" {
		return nil, nil, errors.New(planKinds[KindGrokPlan].noSignIn)
	}
	var r struct {
		Items []grokModel `json:"items"`
	}
	if err := grokCall(ctx, "GET", grokAPI.rest+"/v1/models", key, "", &r); grokRefused(err) {
		return nil, nil, errors.New(planKinds[KindGrokPlan].lost)
	} else if err != nil {
		return nil, nil, err
	}
	if r.Items == nil {
		return nil, nil, errors.New("xAI sent a model list that can't be read")
	}
	var names []string
	caps := map[string]store.Caps{}
	for _, m := range r.Items {
		if m.ID == "" || len(m.ID) > 200 || strings.ContainsFunc(m.ID, func(c rune) bool { return c <= ' ' || c > '~' || c == '`' }) {
			continue
		}
		if _, dup := caps[m.ID]; !dup {
			names = append(names, m.ID)
			caps[m.ID] = m.caps()
		}
	}
	return names, caps, nil
}

type grokModel struct {
	ID         string `json:"id"`
	Name       string `json:"displayName"`
	Parameters []struct {
		ID     string `json:"id"`
		Values []struct {
			Value string `json:"value"`
		} `json:"values"`
	} `json:"parameters"`
	Variants []struct {
		Params  []store.ModelParam `json:"params"`
		Default bool               `json:"isDefault"`
	} `json:"variants"`
}

// caps reads what the list says of a model. Its parameters differ by model and only examples are
// documented (reasoning effort, "context": "300k"): the default variant's are sent as they are,
// and an effort is offered when one of them takes Switchboard's levels.
func (m grokModel) caps() store.Caps {
	yes := true
	c := store.Caps{Tools: &yes, Label: cleanLabel(m.Name, 80), Efforts: []string{}}
	for _, v := range m.Variants {
		if v.Default {
			c.Params = v.Params
		}
	}
	for _, p := range m.Parameters {
		i := slices.IndexFunc(c.Params, func(x store.ModelParam) bool { return x.ID == p.ID })
		if i < 0 && len(p.Values) > 0 { // (left out, a run takes the first value: said, so it is known here)
			c.Params = append(slices.Clip(c.Params), store.ModelParam{ID: p.ID, Value: p.Values[0].Value})
			i = len(c.Params) - 1
		}
		if i < 0 {
			continue
		}
		id := strings.ToLower(p.ID)
		if id == "context" {
			c.Context = contextSize(c.Params[i].Value)
		}
		if c.EffortParam != "" || !strings.Contains(id, "effort") && !strings.Contains(id, "reasoning") {
			continue
		}
		for _, level := range effortLevels {
			for _, v := range p.Values {
				if v.Value == level {
					c.Efforts = append(c.Efforts, level)
				}
			}
		}
		if len(c.Efforts) > 0 {
			c.EffortParam, c.Reason = p.ID, &yes
			if slices.Contains(c.Efforts, c.Params[i].Value) {
				c.DefaultEffort = c.Params[i].Value
			}
		}
	}
	return c
}

// contextSize reads "300k" or "1m" (0: neither).
func contextSize(s string) int {
	s = strings.ToLower(s)
	for suffix, n := range map[string]int{"k": 1000, "m": 1_000_000} {
		if v, ok := strings.CutSuffix(s, suffix); ok {
			if x, err := strconv.Atoi(v); err == nil && x > 0 && x < 100_000 {
				return x * n
			}
		}
	}
	return 0
}

// standInAddress is a development stand-in's address: https anywhere, plain http only on this
// computer.
func standInAddress(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || u.Host == "" || u.Path != "" || u.RawQuery != "" {
		return nil, errors.New("an http(s) address without a path is required")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && isLoopbackHost(u.Hostname())) {
		return nil, errors.New("plain http only for a stand-in on this computer (127.0.0.1, ::1, localhost)")
	}
	return u, nil
}
