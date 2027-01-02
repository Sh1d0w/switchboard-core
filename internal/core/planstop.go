package core

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// When a plan's vendor refuses a chat's request for the plan's sake (a limit, an account that may not,
// a sign-in that ended), the chat stops: one error row says why (planStop), nothing is sent
// again in that turn, and no other model takes over. Neither vendor gives a time a limit ends at, so
// nothing wakes the chat either: the user's next message tries again.

// planStop is why a chat stopped, and its error event (kind: what the apps show it as).
type planStop struct {
	Message  string `json:"message"`
	Kind     string `json:"kind"`
	Code     string `json:"code,omitempty"`      // the vendor's own
	UsageURL string `json:"usage_url,omitempty"` // a limit's
	Plan     string `json:"plan_kind"`           // whose: the provider kind
}

const (
	planStopLimit     = "plan_limit"
	planStopReconnect = "plan_reconnect" // sign in again
	planStopConsent   = "plan_consent"   // the user hasn't allowed this use yet
	planStopRefused   = "plan_refused"   // the account, or the request, isn't one the plan takes
)

func planStopLimited(code string) *planStop {
	return &planStop{Kind: planStopLimit, Code: code, UsageURL: PlanUsageURL,
		Message: "Usage limit reached: your ChatGPT plan, or the share of it Switchboard may use, has no more room for now. " +
			"OpenAI doesn't tell Switchboard when that changes. Look at " + PlanUsageURL + ", then send a message to carry on."}
}

func planStopSignIn(why, code string) *planStop {
	return &planStop{Kind: planStopReconnect, Code: code, Message: why + " Reconnect your ChatGPT plan in Settings → Models, then send a message to carry on."}
}

// planError is what an OpenAI error body says.
type planError struct{ code, param, detail string }

// planErrorOf reads an error body of any of OpenAI's shapes: {"error":{"code"…}} from the
// Responses API, {"error":"code"} from sign-in, {"detail":…} before a request is let in.
func planErrorOf(b []byte) planError {
	var v map[string]any
	if json.Unmarshal(b, &v) != nil {
		return planError{}
	}
	return planErrorIn(v)
}

func planErrorIn(v map[string]any) (e planError) {
	for range 4 {
		if in, ok := v["error"].(map[string]any); ok {
			v = in
		} else if in, ok := v["detail"].(map[string]any); ok {
			v = in
		} else {
			break
		}
	}
	text := func(k string) string { s, _ := v[k].(string); return s }
	e.code, e.param, e.detail = text("error"), cleanLabel(text("param"), 80), cleanLabel(text("detail"), 200)
	if e.code == "" {
		e.code = text("code")
	}
	if len(e.code) > 100 || strings.ContainsFunc(e.code, func(r rune) bool {
		return r != '_' && r != '-' && r != '.' && (r < '0' || r > '9') && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z')
	}) {
		e.code = ""
	}
	return e
}

// planStopOf is why an answer stops the chat (nil: it doesn't; a passing failure, or the
// request's own fault, which OpenCode handles as any provider's). status 0: inside a response
// that had started.
func planStopOf(status int, e planError) *planStop {
	refused := func(why string) *planStop { return &planStop{Kind: planStopRefused, Code: e.code, Message: why} }
	switch code := strings.Replace(e.code, "subscription_sharing_v2_", "subscription_sharing_", 1); {
	case strings.HasPrefix(code, "subscription_sharing_") && strings.HasSuffix(code, "usage_limit_exceeded"):
		return planStopLimited(e.code)
	case code == "subscription_sharing_user_not_eligible":
		return refused("OpenAI doesn't let this ChatGPT account or workspace use its plan in other apps. Pick another model for this chat.")
	case code == "subscription_sharing_client_not_enabled":
		return refused("OpenAI doesn't let Switchboard use ChatGPT plans at the moment. Pick another model for this chat.")
	case code == "subscription_sharing_unsupported_capability":
		what := "something in this request"
		if e.param != "" {
			what = fmt.Sprintf("this request's %q", e.param)
		}
		return refused("OpenAI doesn't take " + what + " on a ChatGPT plan. Pick another model for this chat.")
	case code == "subscription_sharing_route_not_supported":
		return refused("OpenAI doesn't take this kind of request on a ChatGPT plan. Pick another model for this chat.")
	case strings.HasPrefix(code, "chatpass_v2_"):
		return planStopSignIn("This ChatGPT sign-in doesn't allow using the plan.", e.code)
	case code == "subscription_sharing_invalid_user", status == http.StatusUnauthorized:
		return planStopSignIn(planSignInLost, e.code)
	case status == http.StatusRequestEntityTooLarge:
		return refused("This chat has grown larger than OpenAI takes at once on a ChatGPT plan. Clear its context, or start a new chat.")
	case status == http.StatusForbidden:
		why := "OpenAI refused this request"
		if e.detail != "" {
			why += " (" + e.detail + ")"
		}
		return refused(why + ". It may not offer ChatGPT plan use where this server runs.")
	}
	return nil
}

// planStopped records why a chat stops, for the end of its turn (takePlanStop) and for any
// request the turn still makes, and what it says of the plan itself.
func (e *Engine) planStopped(threadID string, s *planStop) {
	s.Plan = cmp.Or(s.Plan, KindChatGPTPlan)
	e.planStops.Store(threadID, s)
	switch s.Kind {
	case planStopLimit:
		at := e.now().UnixMilli()
		_ = e.updatePlanStateOf(s.Plan, func(p *planState) {
			if p.State != planReconnect {
				p.State, p.Detail = planLimit, ""
			}
			p.LastLimitAt = at
		})
	case planStopReconnect:
		_ = e.updatePlanStateOf(s.Plan, func(p *planState) {
			if p.State != planReconnect {
				p.State, p.Detail = planReconnect, planKinds[s.Plan].lost
			}
		})
	}
}

func (e *Engine) planStopOfChat(threadID string) *planStop {
	if s, ok := e.planStops.Load(threadID); ok {
		return s.(*planStop)
	}
	return nil
}

func (e *Engine) takePlanStop(threadID string) *planStop {
	if s, ok := e.planStops.LoadAndDelete(threadID); ok {
		return s.(*planStop)
	}
	return nil
}

// planAnswered: the vendor finished an answer on the plan, so no limit holds and the sign-in works.
func (e *Engine) planAnswered(kind string) {
	if e.planStateOf(kind).State == planOK {
		return
	}
	_ = e.updatePlanStateOf(kind, func(s *planState) {
		if s.RefusedAt == 0 { // (a renewal refused: the last access token still works, for up to an hour)
			s.State, s.Detail = planOK, ""
		}
	})
}

// planEvent reads a streamed answer's end: a limit may come once it has begun (HTTP 200).
func (e *Engine) planEvent(threadID string, ev map[string]any) {
	switch ev["type"] {
	case "response.completed":
		e.planAnswered(KindChatGPTPlan)
	case "response.failed", "error":
		in, ok := ev["response"].(map[string]any)
		if !ok {
			in = ev
		}
		if s := planStopOf(0, planErrorIn(in)); s != nil {
			e.planStopped(threadID, s)
		}
	}
}

// planGate is why this chat may not use a plan at all (nil: it may).
func (e *Engine) planGate(t *store.Thread, kind string) *planStop {
	s := e.planStateOf(kind)
	switch {
	case s.ConsentAt == 0:
		return &planStop{Kind: planStopConsent, Plan: kind, Message: "Confirm that Switchboard may use your " + planKinds[kind].name + " in Settings → Models, then send a message to carry on."}
	case s.AutomationsAt == 0 && e.automated(t):
		return &planStop{Kind: planStopConsent, Plan: kind, Message: "This chat was started by an automation, and " + errPlanNoAutomations(kind).Error() + "."}
	}
	return nil
}

// planHeaders signs a request with the plan's access token, under Switchboard's own name.
func planHeaders(h http.Header, token string) {
	h.Set("Authorization", "Bearer "+token)
	h.Set("User-Agent", "Switchboard")
}

// planSession names the conversation as OpenAI's own client does: its prompt cache goes by it.
func planSession(out, in http.Header, threadID string) {
	id := cmp.Or(in.Get("X-Session-Affinity"), in.Get("X-Session-Id"), threadID)
	out.Set("Session-Id", id)
	out.Set("Thread-Id", id)
	out.Set("X-Client-Request-Id", id)
}

// planTransport sends a chat's request to the plan. An access token OpenAI refuses is renewed
// and the request sent once more. A refusal that stops the chat reaches OpenCode as a plain 400,
// the one status it neither retries nor takes for a wrong key.
type planTransport struct {
	e              *Engine
	base           http.RoundTripper
	chat, provider string
	token          string
	side           bool // a title or a subagent's: a refusal of the request itself isn't the chat's
}

func (p *planTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := p.base.RoundTrip(r)
	if err != nil || resp.StatusCode < 400 {
		return resp, err
	}
	body := peekBody(resp)
	if resp.StatusCode == http.StatusUnauthorized && r.GetBody != nil {
		next, terr := p.e.planToken(r.Context(), p.provider, p.token)
		var over errPlanSignIn
		switch {
		case errors.As(terr, &over):
			return p.stop(resp, planStopSignIn(over.why, planErrorOf(body).code)), nil
		case terr != nil: // (OpenAI's sign-in can't be reached: the chat waits, as for any model)
			resp.Body.Close()
			return nil, terr
		}
		again := r.Clone(r.Context())
		if again.Body, err = r.GetBody(); err != nil {
			return resp, nil
		}
		planHeaders(again.Header, next)
		resp.Body.Close()
		if resp, err = p.base.RoundTrip(again); err != nil || resp.StatusCode < 400 {
			return resp, err
		}
		body = peekBody(resp)
	}
	if s := planStopOf(resp.StatusCode, planErrorOf(body)); s != nil {
		return p.stop(resp, s), nil
	}
	return resp, nil
}

// peekBody reads the start of an error's body, and leaves all of it to be read.
func peekBody(resp *http.Response) []byte {
	peek, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(peek), resp.Body), resp.Body}
	return peek
}

func (p *planTransport) stop(resp *http.Response, s *planStop) *http.Response {
	if !p.side || s.Kind != planStopRefused {
		p.e.planStopped(p.chat, s)
	}
	resp.Body.Close()
	return planRefusal(resp, s)
}

// refusePlan answers a chat's request here, without OpenAI.
func (e *Engine) refusePlan(w http.ResponseWriter, threadID string, s *planStop) {
	e.planStopped(threadID, s)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_, _ = w.Write(planRefusalBody(s))
}

func planRefusalBody(s *planStop) []byte {
	b, _ := json.Marshal(map[string]any{"error": map[string]string{"message": s.Message, "type": "invalid_request_error", "code": s.Kind}})
	return b
}

func planRefusal(resp *http.Response, s *planStop) *http.Response {
	b := planRefusalBody(s)
	out := *resp
	out.StatusCode, out.Status = http.StatusBadRequest, "400 Bad Request"
	out.Header = http.Header{"Content-Type": {"application/json"}}
	out.Body, out.ContentLength = io.NopCloser(bytes.NewReader(b)), int64(len(b))
	return &out
}
