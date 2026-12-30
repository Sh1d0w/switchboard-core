package antigravitystandin

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// ---------- sign-in ----------

// token exchanges a pasted code (any that starts "4/standin") and renews.
func (s *Server) token(w http.ResponseWriter, body []byte) {
	q, err := url.ParseQuery(string(body))
	if err != nil {
		reply(w, 400, map[string]any{"error": "invalid_request"})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	refuse := func(why string) {
		reply(w, 400, map[string]any{"error": "invalid_grant", "error_description": why})
	}
	refresh := ""
	switch q.Get("grant_type") {
	case "authorization_code":
		if s.o.RefuseCode > 0 || !strings.HasPrefix(q.Get("code"), "4/standin") {
			s.o.RefuseCode = max(0, s.o.RefuseCode-1)
			refuse("Malformed auth code.")
			return
		}
		s.o.Revoked = false
	case "refresh_token":
		refresh = q.Get("refresh_token")
		if s.o.Revoked || !s.refresh[refresh] {
			refuse("Token has been expired or revoked.")
			return
		}
		s.Renewals++
	default:
		reply(w, 400, map[string]any{"error": "unsupported_grant_type"})
		return
	}
	if refresh == "" || s.o.Rotate {
		delete(s.refresh, refresh)
		refresh = "1//" + s.next("standin-refresh")
		s.refresh[refresh] = true
	}
	access := "ya29." + s.next("standin-access")
	s.access[access] = time.Now().Add(time.Duration(s.o.TokenLife) * time.Second)
	reply(w, 200, map[string]any{"access_token": access, "refresh_token": refresh, "expires_in": s.o.TokenLife, "token_type": "Bearer", "scope": q.Get("scope")})
}

func (s *Server) signedIn(r *http.Request) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return time.Now().Before(s.access[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")])
}

// ---------- models and limits ----------

func models() map[string]any {
	m := map[string]any{}
	var ids []string
	add := func(id, name string, extra map[string]any) {
		v := map[string]any{"displayName": name, "supportsImages": true, "supportsThinking": true, "maxTokens": 1048576, "maxOutputTokens": 65536,
			"apiProvider": "API_PROVIDER_GOOGLE_GEMINI", "modelProvider": "MODEL_PROVIDER_GOOGLE", "recommended": true, "quotaInfo": map[string]any{"remainingFraction": 1},
			"model": fmt.Sprintf("MODEL_PLACEHOLDER_M%d", 20+len(ids))}
		for k, x := range extra {
			v[k] = x
		}
		m[id] = v
		ids = append(ids, id)
	}
	for _, l := range []string{"high", "medium", "low"} {
		add("gemini-4-neon-"+l, "Gemini Neon ("+strings.ToUpper(l[:1])+l[1:]+")", nil)
	}
	add("gemini-helium-high", "Gemini Helium (High)", nil)
	add("claude-sonnet-5-5", "Claude Sonnet 5.5", map[string]any{"apiProvider": "API_PROVIDER_ANTHROPIC_VERTEX", "modelProvider": "MODEL_PROVIDER_ANTHROPIC"})
	return map[string]any{"models": m, "defaultAgentModelId": "gemini-4-neon-high",
		"agentModelSorts": []any{map[string]any{"displayName": "Recommended", "groups": []any{map[string]any{"modelIds": ids}}}},
		"commandModelIds": []string{"gemini-helium-high"}, "commitMessageModelIds": []string{"gemini-helium-high"},
		"tieredModelIds": map[string]any{"flashLite": []string{"gemini-helium-high"}, "flash": []string{"gemini-helium-high"}, "pro": []string{"gemini-4-neon-high"}}}
}

func quota(o Options) map[string]any {
	at := func(d time.Duration) string {
		return time.Now().Add(d).UTC().Truncate(time.Minute).Format(time.RFC3339)
	}
	b := []any{
		map[string]any{"bucketId": "five_hour", "displayName": "5-hour limit", "window": "5h", "remainingFraction": o.FiveHour, "resetTime": at(2*time.Hour + 14*time.Minute)},
		map[string]any{"bucketId": "weekly", "displayName": "Weekly limit", "window": "7d", "remainingFraction": o.Weekly, "resetTime": at(4*24*time.Hour + 6*time.Hour)},
	}
	return map[string]any{"buckets": b, "groups": []any{map[string]any{"displayName": "Gemini and Claude models", "buckets": b}}}
}

// ---------- the model ----------

// A prompt scripts the reply: each [[tool {json}]] in the last message of the user's is a call
// the model makes, one a step (without a tool of that name: said so); [[wait N]] keeps it busy N
// seconds, a second a word; what's left is echoed at the end. Text between the marks is dropped.
var mark = regexp.MustCompile(`(?s)\[\[(\w+)\s*(.*?)\]\]`)

type part struct {
	Text             string `json:"text,omitempty"`
	Thought          bool   `json:"thought,omitempty"`
	FunctionCall     *fcall `json:"functionCall,omitempty"`
	FunctionResponse *struct {
		Name     string         `json:"name"`
		Response map[string]any `json:"response"`
	} `json:"functionResponse,omitempty"`
}
type fcall struct {
	Name string         `json:"name"`
	Args map[string]any `json:"args"`
	ID   string         `json:"id,omitempty"`
}
type content struct {
	Role  string `json:"role"`
	Parts []part `json:"parts"`
}

func (s *Server) generate(w http.ResponseWriter, r *http.Request, body []byte, stream bool) {
	var q struct {
		Model   string `json:"model"`
		Request struct {
			Contents []content `json:"contents"`
		} `json:"request"`
	}
	if err := json.Unmarshal(body, &q); err != nil {
		failure(w, 400, "INVALID_ARGUMENT", err.Error(), nil)
		return
	}
	said, step, result := script(q.Request.Contents)
	s.mu.Lock()
	s.LastBody = body
	s.Calls = append(s.Calls, Call{Model: q.Model, Text: said, Access: r.Header.Get("Authorization")})
	o := s.o
	if s.o.Fail != "" && s.o.Times > 0 {
		if s.o.Times--; s.o.Times == 0 {
			s.o.Fail = ""
		}
	}
	s.mu.Unlock()
	if refuse(w, o) {
		return
	}

	marks := mark.FindAllStringSubmatch(said, -1)
	var out []part
	wait := 0
	if step < len(marks) {
		m := marks[step]
		if m[1] == "wait" {
			_, _ = fmt.Sscan(m[2], &wait)
			out = append(out, part{Text: "Working on it. "})
		} else {
			args := map[string]any{}
			if err := json.Unmarshal([]byte(m[2]), &args); err != nil {
				out = append(out, part{Text: "bad script: " + err.Error()})
			} else {
				out = append(out, part{Text: "Thinking it through.", Thought: true}, part{FunctionCall: &fcall{Name: m[1], Args: args}})
			}
		}
	} else {
		rest := strings.TrimSpace(mark.ReplaceAllString(said, ""))
		if result != "" {
			rest = strings.TrimSpace(rest + "\n\nThe last step answered:\n\n```\n" + result + "\n```")
		}
		if rest == "" {
			rest = "Done."
		}
		for _, x := range strings.SplitAfter(rest, " ") {
			out = append(out, part{Text: x})
		}
	}
	use := map[string]any{"promptTokenCount": 1200 + len(said)/4, "candidatesTokenCount": 40, "totalTokenCount": 1240 + len(said)/4, "cachedContentTokenCount": 800}
	event := func(p part, end bool) map[string]any {
		c := map[string]any{"index": 0, "content": content{Role: "model", Parts: []part{p}}}
		if end {
			c["finishReason"] = "STOP"
		}
		return map[string]any{"response": map[string]any{"candidates": []any{c}, "usageMetadata": use, "modelVersion": q.Model, "responseId": "standin"}, "traceId": "standin"}
	}
	if !stream {
		all := ""
		for _, p := range out {
			if !p.Thought {
				all += p.Text
			}
		}
		reply(w, 200, event(part{Text: all}, true))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(v any) bool {
		b, _ := json.Marshal(v)
		if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
			return false
		}
		_ = http.NewResponseController(w).Flush()
		return true
	}
	for i := range wait {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(time.Second):
		}
		out = append(out, part{})
		if !send(event(part{Text: fmt.Sprintf("%d… ", i+1)}, false)) {
			return
		}
	}
	var texts []part
	for _, p := range out {
		if p.Text != "" || p.FunctionCall != nil {
			texts = append(texts, p)
		}
	}
	for i, p := range texts {
		if !send(event(p, i == len(texts)-1)) {
			return
		}
		time.Sleep(time.Duration(o.Pause) * time.Millisecond)
	}
}

// script finds the user's last message, how many of its steps were made, and the last one's result.
func script(cs []content) (said string, step int, result string) {
	for i := len(cs) - 1; i >= 0; i-- {
		c := cs[i]
		for _, p := range c.Parts {
			if p.FunctionCall != nil {
				step++
			}
			if p.FunctionResponse != nil && result == "" {
				b, _ := json.Marshal(p.FunctionResponse.Response)
				result = string(b)
				if o, ok := p.FunctionResponse.Response["output"].(string); ok {
					result = o
				}
			}
			if c.Role == "model" && strings.HasPrefix(p.Text, "Working on it.") {
				step++
			}
		}
		if c.Role != "user" {
			continue
		}
		for _, p := range c.Parts {
			if p.FunctionResponse == nil && p.Text != "" {
				said += p.Text + "\n"
			}
		}
		if said != "" {
			break
		}
	}
	if u := regexp.MustCompile(`(?s)<USER_REQUEST>(.*?)</USER_REQUEST>`).FindAllStringSubmatch(said, -1); len(u) > 0 {
		said = u[len(u)-1][1]
	}
	return strings.TrimSpace(said), step, result
}

// refuse answers as Google does at a limit, for a suspended account, a refused request, or when it's down.
func refuse(w http.ResponseWriter, o Options) bool {
	info := func(reason string, meta map[string]string) []any {
		return []any{map[string]any{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": reason, "domain": "cloudcode-pa.googleapis.com", "metadata": meta}}
	}
	switch o.Fail {
	case "limit":
		d := 2*time.Hour + 14*time.Minute
		at := time.Now().Add(d).UTC().Format(time.RFC3339)
		det := append(info("QUOTA_EXHAUSTED", map[string]string{"quotaResetTimeStamp": at, "quotaResetDelay": fmt.Sprintf("%.0fs", math.Round(d.Seconds()))}),
			map[string]any{"@type": "type.googleapis.com/google.rpc.RetryInfo", "retryDelay": fmt.Sprintf("%.0fs", d.Seconds())})
		failure(w, 429, "RESOURCE_EXHAUSTED", "You have exhausted your capacity on this model. Your quota will reset after 2h14m0s.", det)
	case "suspended":
		failure(w, 403, "PERMISSION_DENIED", "This service has been disabled in this account for violation of Terms of Service. If you believe this is an error, submit an appeal.", info("TOS_VIOLATION", nil))
	case "refused":
		failure(w, 403, "PERMISSION_DENIED", "The caller does not have permission", nil)
	case "unavailable":
		failure(w, 503, "UNAVAILABLE", "The service is currently unavailable.", nil)
	default:
		return false
	}
	return true
}
