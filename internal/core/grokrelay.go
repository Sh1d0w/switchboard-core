package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// How a chat on the Grok plan is answered. OpenCode asks the gateway as on any model, so the
// checks, the consent, the effort and the meter are the same. The step then goes to the Grok
// bridge in the chat's own container (runner/grok), which runs the SDK:
//
//	GET  /grok/next         the bridge waits for what it is to do: a step, or a step's end
//	POST /grok/steps/{id}   its answer, streamed as chat completion chunks
//	POST /grok/sdk/…        the SDK's own calls, signed here and sent to xAI (grokRoutes)
//
// The bridge runs where the agent does, so what it says (an answer, its tokens, a limit) is
// believed about that chat only, and the key is never given to it.

const (
	grokPoll = 25 * time.Second
	grokOuts = 10
)

var grokBridgeWait = newTunable(90 * time.Second) // (a container starting)

// grokRoutes are the SDK's calls that reach xAI. Its telemetry, its settings service and every
// cloud agent route are left out (the SDK runs on without them).
var grokRoutes = map[string]bool{
	"/aiserver.v1.DashboardService/GetUserPrivacyMode":                     true,
	"/aiserver.v1.DashboardService/GetTeamAdminSettingsOrEmptyIfNotInTeam": true,
	"/aiserver.v1.DashboardService/GetTeamReposOrEmptyIfNotInTeam":         true,
	"/aiserver.v1.AiService/AvailableModels":                               true,
	grokRun:                                                                true,
	grokAppend:                                                             true,
	"/aiserver.v1.ServerConfigService/GetServerConfig":                     false,
	"/aiserver.v1.AnalyticsService/BootstrapStatsig":                       false,
	"/aiserver.v1.AnalyticsService/TrackEvents":                            false,
}

const (
	grokRun    = "/agent.v1.AgentService/RunSSE"
	grokAppend = "/aiserver.v1.BidiService/BidiAppend"
)

// grokStep is one of OpenCode's requests, waiting for the bridge's answer.
type grokStep struct {
	ID     string             `json:"id"`
	Model  string             `json:"model,omitempty"`
	Params []store.ModelParam `json:"params,omitempty"`
	Side   bool               `json:"side,omitempty"` // a summary: no part of the conversation
	Body   json.RawMessage    `json:"body,omitempty"`
	Cancel bool               `json:"cancel,omitempty"` // the step is over: nobody reads its answer
	Fail   *grokFailure       `json:"fail,omitempty"`   // the step can't be answered: xAI refused a call its run needs

	answer   chan *http.Response
	answered bool // (under the queue's lock)
}

type grokFailure struct {
	Outcome string `json:"outcome"` // (as in grokOutcome)
	Message string `json:"message"`
}

// grokQueue is what the gateway and a chat's bridge owe each other.
type grokQueue struct {
	mu    sync.Mutex
	todo  []*grokStep
	wake  chan struct{}
	taken map[string]*grokStep // handed to the bridge, not answered to the end
	outs  int                  // calls in a row that xAI was out for (fail)
}

func newGrokQueue() *grokQueue {
	return &grokQueue{wake: make(chan struct{}, 1), taken: map[string]*grokStep{}}
}

func (q *grokQueue) push(s *grokStep) {
	q.mu.Lock()
	q.todo = append(q.todo, s)
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// take is the next thing to do (nil: none yet).
func (q *grokQueue) take() *grokStep {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.todo) == 0 {
		return nil
	}
	s := q.todo[0]
	q.todo = q.todo[1:]
	if !s.Cancel && s.Fail == nil {
		q.taken[s.ID] = s
	}
	return s
}

// drop ends a step nobody reads any more: unsent it is forgotten, taken the bridge hears of it.
func (q *grokQueue) drop(id string) {
	q.mu.Lock()
	for i, s := range q.todo {
		if s.ID == id && s.Fail == nil {
			q.todo = append(q.todo[:i:i], q.todo[i+1:]...)
			q.mu.Unlock()
			return
		}
	}
	_, taken := q.taken[id]
	delete(q.taken, id)
	q.mu.Unlock()
	if taken {
		q.push(&grokStep{ID: id, Cancel: true})
	}
}

// resume: a bridge asks that has these steps and no others (a new one has none). What was handed
// out besides is lost, and a step it has that is over is cancelled: it may not have heard.
func (q *grokQueue) resume(have []string) {
	q.mu.Lock()
	var lost []*grokStep
	for id, s := range q.taken {
		if !slices.Contains(have, id) {
			lost = append(lost, s)
			delete(q.taken, id)
		}
	}
	var over []string
	for _, id := range have {
		if id != "" && q.taken[id] == nil {
			over = append(over, id)
		}
	}
	q.mu.Unlock()
	for _, s := range lost {
		if !s.answered { // (answering already: that connection ended with the bridge)
			s.answer <- grokAnswer(http.StatusServiceUnavailable, "the Grok SDK stopped in the middle of an answer")
		}
	}
	for _, id := range over {
		q.push(&grokStep{ID: id, Cancel: true})
	}
}

// underway are the steps the bridge works on.
func (q *grokQueue) underway() (ids []string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for id := range q.taken {
		ids = append(ids, id)
	}
	return ids
}

// fail has the bridge end the steps a refused call was made for, so that their run isn't waited
// for, whatever the SDK makes of the refusal. OpenCode tries an "unavailable" one again with a
// new run, which costs the plan: after grokOuts in a row the turn ends instead.
func (q *grokQueue) fail(ids []string, f grokFailure) {
	q.mu.Lock()
	var over []*grokStep
	for _, id := range ids {
		if q.taken[id] != nil {
			over = append(over, &grokStep{ID: id, Fail: &f})
		}
	}
	if len(over) > 0 && f.Outcome == "unavailable" {
		if q.outs++; q.outs >= grokOuts {
			q.outs = 0
			f.Outcome = "stuck"
		}
	}
	q.mu.Unlock()
	for _, s := range over {
		q.push(s)
	}
}

// tookCall: xAI takes calls again, or the user tries again.
func (q *grokQueue) tookCall() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.outs = 0
}

func (q *grokQueue) running(id string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.taken[id] != nil
}

// answer gives a step its one answer (false: it is over, or answered already).
func (q *grokQueue) answer(id string, resp *http.Response) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	s := q.taken[id]
	if s == nil || s.answered {
		return false
	}
	s.answered = true
	s.answer <- resp // (room for one)
	return true
}

func (q *grokQueue) finished(id string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.taken, id)
}

func (q *grokQueue) busy() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.taken) > 0
}

func (g *gateway) serveGrok(w http.ResponseWriter, r *http.Request, t *store.Thread, pv *store.Provider, route string) {
	id, isStep := strings.CutPrefix(route, "/steps/")
	sdk, isSDK := strings.CutPrefix(route, "/sdk/")
	switch {
	case r.Method == http.MethodGet && route == "/next": // (whatever the chat's model is now: it may be switched back)
		g.grokNext(w, r)
	case pv.Kind != KindGrokPlan:
		http.Error(w, "this chat doesn't run on a Grok plan", http.StatusNotFound)
	case r.Method == http.MethodPost && isStep:
		g.grokAnswered(w, r, id)
	case r.Method == http.MethodPost && isSDK:
		g.grokRelay(w, r, t, pv, "/"+sdk)
	default:
		http.Error(w, "this API call is not forwarded", http.StatusNotFound)
	}
}

func (g *gateway) grokNext(w http.ResponseWriter, r *http.Request) {
	if q := r.URL.Query(); q.Has("have") { // (its first poll, or the one before was lost)
		g.grok.resume(strings.Split(q.Get("have"), ","))
	}
	end := time.NewTimer(grokPoll)
	defer end.Stop()
	for {
		if r.Context().Err() != nil { // (gone already: it takes no step with it)
			return
		}
		if s := g.grok.take(); s != nil {
			writeBody := func() error {
				w.Header().Set("Content-Type", "application/json")
				if err := json.NewEncoder(w).Encode(s); err != nil {
					return err
				}
				return http.NewResponseController(w).Flush()
			}
			if err := writeBody(); err != nil && !s.Cancel && s.Fail == nil {
				g.grok.answer(s.ID, grokAnswer(http.StatusServiceUnavailable, "the Grok SDK went away"))
				g.grok.finished(s.ID)
			}
			return
		}
		select {
		case <-g.grok.wake:
		case <-end.C:
			w.WriteHeader(http.StatusNoContent)
			return
		case <-r.Context().Done():
			return
		}
	}
}

// grokOutcome: why the bridge couldn't answer, in the header of an answer that is the reason,
// or as "sb_outcome" in the stream once one had begun.
const grokOutcome = "X-Sb-Outcome"

// grokAnswered hands the bridge's answer to the request that waits for it, as it arrives.
func (g *gateway) grokAnswered(w http.ResponseWriter, r *http.Request, id string) {
	var resp *http.Response
	var pw *io.PipeWriter
	if why := r.Header.Get(grokOutcome); why != "" {
		b, _ := io.ReadAll(io.LimitReader(r.Body, 4<<10))
		resp = grokAnswer(http.StatusBadGateway, string(b))
		resp.Header.Set(grokOutcome, why)
	} else {
		var pr *io.PipeReader
		pr, pw = io.Pipe()
		resp = &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, ContentLength: -1,
			Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: pr}
	}
	if !g.grok.answer(id, resp) {
		http.Error(w, "that step is over", http.StatusGone)
		return
	}
	if pw != nil {
		_, err := io.Copy(pw, r.Body)
		pw.CloseWithError(err)
	}
	g.grok.finished(id)
	w.WriteHeader(http.StatusNoContent)
}

func grokAnswer(status int, message string) *http.Response {
	b, _ := json.Marshal(map[string]any{"error": map[string]string{"message": cleanLabel(message, 500)}})
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(b)), ContentLength: int64(len(b))}
}

// grokTransport answers OpenCode's request through the chat's bridge.
type grokTransport struct {
	g      *gateway
	chat   string
	model  *store.Model
	effort string
	side   bool
}

func (t *grokTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(r.Body)
	r.Body.Close()
	if err != nil {
		return nil, err
	}
	id, err := randomURLText()
	if err != nil {
		return nil, err
	}
	s := &grokStep{ID: id, Model: t.model.Name, Params: grokParams(t.model.Caps, t.effort), Side: t.side, Body: body,
		answer: make(chan *http.Response, 1)}
	q := t.g.grok
	if fromUser(body) { // (a new message, not a tool's result tried again)
		q.tookCall()
	}
	q.push(s)
	late := time.NewTimer(grokBridgeWait.get())
	defer late.Stop()
	for {
		select {
		case resp := <-s.answer:
			if why := resp.Header.Get(grokOutcome); why != "" {
				return t.refused(resp, why), nil
			}
			if resp.StatusCode == http.StatusOK {
				resp.Body = &grokBody{ReadCloser: resp.Body, over: func() { q.drop(id) }}
			}
			return resp, nil
		case <-r.Context().Done():
			q.drop(id)
			select {
			case resp := <-s.answer: // (it came just then: its sender waits for a reader)
				resp.Body.Close()
			default:
			}
			return nil, r.Context().Err()
		case <-late.C:
			if q.running(id) { // (the SDK has it: a model may think for long)
				continue
			}
			q.drop(id)
			return t.refused(grokAnswer(http.StatusBadRequest, "the Grok SDK isn't running"), "absent"), nil
		}
	}
}

func fromUser(body []byte) bool {
	var v struct {
		Messages []struct {
			Role string `json:"role"`
		} `json:"messages"`
	}
	return json.Unmarshal(body, &v) == nil && len(v.Messages) > 0 && v.Messages[len(v.Messages)-1].Role == "user"
}

// grokBody tells the bridge when its answer isn't read to the end.
type grokBody struct {
	io.ReadCloser
	over func()
	eof  bool
}

func (b *grokBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.eof = b.eof || err == io.EOF
	return n, err
}

func (b *grokBody) Close() error {
	if !b.eof {
		b.over()
	}
	return b.ReadCloser.Close()
}

// refused is an answer that is a reason. One that stops the chat, or is the request's own fault,
// reaches OpenCode as a 400, which it neither retries nor takes for a wrong key.
func (t *grokTransport) refused(resp *http.Response, why string) *http.Response {
	var v struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(peekBody(resp), &v)
	s := t.g.e.planStopOfChat(t.chat) // (the relay saw xAI's own answer: the SDK words a 429 as an outage)
	if s == nil {
		if s = grokStopOf(why, v.Error.Message); s != nil {
			t.g.e.planStopped(t.chat, s)
		}
	}
	if s != nil {
		resp.Body.Close()
		return planRefusal(resp, s)
	}
	if why == "unavailable" {
		resp.StatusCode, resp.Status = http.StatusServiceUnavailable, "503 Service Unavailable"
	} else {
		resp.StatusCode, resp.Status = http.StatusBadRequest, "400 Bad Request"
	}
	return resp
}

// grokParams are the model's own settings with the chat's effort in place.
func grokParams(c store.Caps, effort string) []store.ModelParam {
	out := append([]store.ModelParam{}, c.Params...)
	for i := range out {
		if effort != "" && out[i].ID == c.EffortParam {
			out[i].Value = effort
		}
	}
	return out
}

func grokStopSignIn(why string) *planStop {
	return &planStop{Kind: planStopReconnect, Plan: KindGrokPlan, Message: why + " Reconnect your Grok plan in Settings → Models, then send a message to carry on."}
}

// grokStopOf is why an outcome stops the chat (nil: it doesn't).
func grokStopOf(why, detail string) *planStop {
	switch why {
	case "limit":
		return &planStop{Kind: planStopLimit, Plan: KindGrokPlan, UsageURL: GrokUsageURL,
			Message: "Usage limit reached: your Grok plan has no more room for now. xAI doesn't tell Switchboard when that changes. Look at " + GrokUsageURL + ", then send a message to carry on."}
	case "auth":
		return grokStopSignIn(planKinds[KindGrokPlan].lost)
	case "stuck":
		return &planStop{Kind: planStopRefused, Plan: KindGrokPlan, Message: "xAI keeps failing to take the results of this chat's tools. Send a message to carry on."}
	case "absent":
		return &planStop{Kind: planStopRefused, Plan: KindGrokPlan, Message: "The Grok SDK isn't running in this chat's container. If an older version started it, stop the chat, then send a message."}
	case "refused":
		msg := "xAI refused this request"
		if detail = cleanLabel(detail, 200); detail != "" {
			msg += " (" + detail + ")"
		}
		return &planStop{Kind: planStopRefused, Plan: KindGrokPlan, Message: msg + ". Pick another model for this chat, or look at your plan at " + GrokUsageURL + "."}
	}
	return nil
}

// grokEvent reads what the bridge adds to its answer: the SDK's own token count, which covers
// the turn and comes with its last step, and a refusal once the answer had begun.
func (e *Engine) grokEvent(threadID string, ev map[string]any, used *tokenUsage) {
	if u, ok := ev["sb_usage"].(map[string]any); ok {
		n := func(k string) int64 {
			f, _ := u[k].(float64)
			if f < 0 || f > 1e12 {
				return 0
			}
			return int64(f)
		}
		*used = tokenUsage{Input: n("input"), Cached: n("cached"), CacheWrite: n("cache_write"), Output: n("output")}
	}
	if ev["sb_finished"] == true {
		e.planAnswered(KindGrokPlan)
	}
	if why, ok := ev["sb_outcome"].(string); ok {
		detail := ""
		if x, ok := ev["error"].(map[string]any); ok {
			detail, _ = x["message"].(string)
		}
		if s := grokStopOf(why, detail); s != nil && e.planStopOfChat(threadID) == nil {
			e.planStopped(threadID, s)
		}
	}
}

// ---------- the SDK's own calls ----------

func (g *gateway) grokRelay(w http.ResponseWriter, r *http.Request, t *store.Thread, pv *store.Provider, route string) {
	if route == "/auth/exchange_user_api_key" { // (the real exchange is grokToken's: the SDK gets a placeholder)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"accessToken":"switchboard","refreshToken":"switchboard"}`)
		return
	}
	forward, known := grokRoutes[route]
	if !forward {
		if !known {
			log.Printf("gateway %s: a Grok SDK call isn't forwarded: %q", g.threadID, route)
		}
		http.Error(w, "this API call is not forwarded", http.StatusNotFound)
		return
	}
	stop := g.e.planStopOfChat(t.ID)
	if stop == nil {
		stop = g.e.planGate(t, KindGrokPlan)
	}
	if stop != nil {
		http.Error(w, stop.Message, http.StatusForbidden)
		return
	}
	if route == grokRun && !g.grok.busy() { // (a run answers a step OpenCode asked for)
		http.Error(w, "no step of this chat is waiting for an answer", http.StatusForbidden)
		return
	}
	steps := g.grok.underway() // (a refusal that comes late isn't the next message's)
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxModelRequest))
	if err != nil {
		http.Error(w, "the request is too large", http.StatusRequestEntityTooLarge)
		return
	}
	target, err := url.Parse(grokAPI.backend)
	if err != nil {
		http.Error(w, "bad address", http.StatusBadGateway)
		return
	}
	base := g.base
	if base == nil {
		base = http.DefaultTransport
	}
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL = &url.URL{Scheme: target.Scheme, Host: target.Host, Path: route, RawQuery: r.URL.RawQuery}
			pr.Out.Host = target.Host
			for _, h := range []string{"Cookie", "Authorization", "Proxy-Authorization"} {
				pr.Out.Header.Del(h)
			}
			pr.Out.Body, pr.Out.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
			pr.Out.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del("Set-Cookie")
			if route != grokRun && route != grokAppend {
				return nil
			}
			why := ""
			switch {
			case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusPaymentRequired:
				why = "limit"
			case resp.StatusCode == http.StatusForbidden:
				why = "refused"
			case resp.StatusCode == http.StatusUnauthorized: // (grokSigned has stopped the chat)
				why = "auth"
			case resp.StatusCode >= 500:
				why = "unavailable"
			}
			if why == "limit" || why == "refused" {
				g.e.planStopped(t.ID, grokStopOf(why, ""))
			}
			if why != "" && route == grokAppend { // (a refused run ends by itself)
				g.grok.fail(steps, grokFailure{why, "xAI answered " + resp.Status})
			} else if route == grokAppend {
				g.grok.tookCall()
			}
			return nil
		},
		FlushInterval: -1,
		Transport:     grokSigned{e: g.e, base: base, chat: t.ID, key: pv.APIKey},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if over := (errPlanSignIn{}); errors.As(err, &over) {
				g.e.planStopped(t.ID, grokStopSignIn(over.why))
				if route == grokAppend {
					g.grok.fail(steps, grokFailure{"auth", over.why})
				}
				http.Error(w, over.why, http.StatusUnauthorized)
				return
			}
			if r.Context().Err() == nil {
				log.Printf("gateway %s: Grok SDK: %v", g.threadID, err)
				if route == grokAppend {
					g.grok.fail(steps, grokFailure{"unavailable", "xAI can't be reached: " + err.Error()})
				}
			}
			http.Error(w, "xAI can't be reached: "+err.Error(), http.StatusServiceUnavailable)
		},
	}
	rp.ServeHTTP(w, r)
}

// grokSigned signs the SDK's calls with the session token, exchanged again once when xAI no
// longer takes it.
type grokSigned struct {
	e         *Engine
	base      http.RoundTripper
	chat, key string
}

func (s grokSigned) RoundTrip(r *http.Request) (*http.Response, error) {
	send := func(failed string) (*http.Response, string, error) {
		token, err := s.e.grokToken(r.Context(), s.key, failed)
		if err != nil {
			return nil, "", err
		}
		out := r.Clone(r.Context())
		if out.Body, err = r.GetBody(); err != nil {
			return nil, "", err
		}
		out.Header.Set("Authorization", "Bearer "+token)
		resp, err := s.base.RoundTrip(out)
		return resp, token, err
	}
	resp, token, err := send("")
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	resp.Body.Close()
	if resp, _, err = send(token); err == nil && resp.StatusCode == http.StatusUnauthorized {
		s.e.planStopped(s.chat, grokStopSignIn(planKinds[KindGrokPlan].lost))
	}
	return resp, err
}
