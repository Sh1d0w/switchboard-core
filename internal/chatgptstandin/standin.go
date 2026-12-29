// Package chatgptstandin plays OpenAI for the ChatGPT plan's development and tests: sign-in,
// token renewal, the model list and the Responses API, refusing what OpenAI's documents say it
// refuses (developers.openai.com/siwc/token-sharing-open-source). It is no proof of how the
// real service behaves. A server uses it through SB_CHATGPT_PLAN_API.
package chatgptstandin

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	useScope = "chatgpt.tokens.use.direct"
	resource = "https://api.openai.com/v1"
	kid      = "standin-1"
)

// Options say how it behaves; POST /standin changes them while it runs.
type Options struct {
	Account    string `json:"account"`     // the email address that signs in
	NoPlan     bool   `json:"no_plan"`     // the user allows sign-in but not plan use
	OtherID    bool   `json:"other_id"`    // the callback names another client than the one that asked
	BadNonce   bool   `json:"bad_nonce"`   // the ID token carries another nonce
	TokenLife  int    `json:"token_life"`  // seconds
	Earliest   int    `json:"earliest"`    // earliest_refresh_at, in seconds from now
	DateText   bool   `json:"date_text"`   // …as a date
	RefuseWith string `json:"refuse_with"` // every renewal is refused with this code
	RefuseCode int    `json:"refuse_code"` // the next sign-ins refused at the exchange (invalid_grant)
	RevokeFail bool   `json:"revoke_fail"` // revocation answers 500

	// Fail refuses chats with this code: as an HTTP error of Status, or, with Status 200, as
	// response.failed once the answer has begun. Times counts down (0: until changed).
	Fail   string `json:"fail"`
	Status int    `json:"status"`
	Times  int    `json:"times"`
}

// Request is a chat request it took.
type Request struct {
	Header http.Header
	Body   map[string]any
}

type grant struct{ client, account, nonce, challenge, redirect, scope string }

// Server is the stand-in: an http.Handler whose URL is set once it listens.
type Server struct {
	URL string
	key *rsa.PrivateKey

	mu       sync.Mutex
	o        Options
	n        int
	codes    map[string]grant
	refresh  map[string]grant // live refresh tokens
	access   map[string]time.Time
	owners   map[string]string // client id → account
	Requests []Request
	Renewals int
	Revoked  []string
	Asked    int // chat requests, refused ones included
}

func New(o Options) (*Server, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	s := &Server{key: key, codes: map[string]grant{}, refresh: map[string]grant{}, access: map[string]time.Time{}, owners: map[string]string{}}
	s.Set(func(x *Options) { *x = o })
	return s, nil
}

// Set changes how it behaves.
func (s *Server) Set(change func(*Options)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(&s.o)
	if s.o.Account == "" {
		s.o.Account = "sam@example.com"
	}
	if s.o.TokenLife == 0 {
		s.o.TokenLife = 3600
	}
}

// Look runs f with the server's records held still.
func (s *Server) Look(f func(*Server)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(s)
}

// EndTokens makes every access token refused, as when OpenAI ends a session early.
func (s *Server) EndTokens() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.access)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method + " " + r.URL.Path {
	case "GET /api/accounts/authorize":
		s.page(w, r)
	case "POST /api/accounts/oauth/token":
		s.token(w, r)
	case "POST /api/accounts/oauth/revoke":
		s.revoke(w, r)
	case "GET /.well-known/jwks.json":
		reply(w, 200, map[string]any{"keys": []any{map[string]string{"kty": "RSA", "kid": kid, "use": "sig", "alg": "RS256",
			"n": b64(s.key.N.Bytes()), "e": b64(big.NewInt(int64(s.key.E)).Bytes())}}})
	case "GET /v1/models":
		if s.signedIn(w, r) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, models)
		}
	case "POST /v1/responses":
		if s.signedIn(w, r) {
			s.respond(w, r)
		}
	case "POST /standin":
		var err error
		s.Set(func(o *Options) { err = json.NewDecoder(r.Body).Decode(o) })
		if err != nil {
			http.Error(w, err.Error(), 400)
		}
	case "GET /standin":
		s.mu.Lock()
		defer s.mu.Unlock()
		reply(w, 200, map[string]any{"options": s.o, "asked": s.Asked, "renewals": s.Renewals, "revoked": len(s.Revoked), "requests": s.Requests})
	default:
		if strings.HasPrefix(r.URL.Path, "/v1/") {
			fail(w, 403, "subscription_sharing_route_not_supported", "")
			return
		}
		http.NotFound(w, r)
	}
}

// ---------- sign-in ----------

var loopback = regexp.MustCompile(`^http://127\.0\.0\.1:\d+/[^?#]*$`)

// Approve is where the browser goes once the user allowed the sign-in at address, or why
// OpenAI would show an error page instead.
func (s *Server) Approve(address string) (string, error) { return s.decide(address, true) }

// Decline is where the browser goes once the user refused.
func (s *Server) Decline(address string) (string, error) { return s.decide(address, false) }

func (s *Server) decide(address string, allow bool) (string, error) {
	u, err := url.Parse(address)
	if err != nil {
		return "", err
	}
	q := u.Query()
	for k, want := range map[string]string{"response_type": "code", "resource": resource, "code_challenge_method": "S256"} {
		if q.Get(k) != want {
			return "", fmt.Errorf("%s is %q", k, q.Get(k))
		}
	}
	for _, k := range []string{"state", "nonce", "code_challenge", "ext_agent_host_id", "client_id"} {
		if q.Get(k) == "" {
			return "", fmt.Errorf("no %s", k)
		}
	}
	if !loopback.MatchString(q.Get("redirect_uri")) {
		return "", fmt.Errorf("redirect_uri %q", q.Get("redirect_uri"))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	client := q.Get("client_id")
	if client == "dynamic_agent_client" {
		if q.Get("agent_name_hint") == "" {
			return "", fmt.Errorf("no agent_name_hint")
		}
		client = s.next("client")
	} else if owner, ok := s.owners[client]; !ok || owner != "" && owner != s.o.Account {
		return "", fmt.Errorf("client %q isn't %s's", client, s.o.Account)
	}
	s.owners[client] = s.o.Account
	back := url.Values{"state": {q.Get("state")}, "iss": {s.URL}, "client_id": {client}}
	if s.o.OtherID {
		back.Set("client_id", "client-other")
	}
	if !allow {
		back.Set("error", "access_denied")
		return q.Get("redirect_uri") + "?" + back.Encode(), nil
	}
	scope := q.Get("scope")
	if s.o.NoPlan {
		scope = strings.Join(slices.DeleteFunc(strings.Fields(scope), func(x string) bool { return x == useScope }), " ")
	}
	code := s.next("code")
	s.codes[code] = grant{client, s.o.Account, q.Get("nonce"), q.Get("code_challenge"), q.Get("redirect_uri"), scope}
	back.Set("code", code)
	return q.Get("redirect_uri") + "?" + back.Encode(), nil
}

func (s *Server) page(w http.ResponseWriter, r *http.Request) {
	address := r.URL.String()
	if d := r.URL.Query().Get("decision"); d != "" {
		to, err := s.decide(address, d == "allow")
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		http.Redirect(w, r, to, http.StatusFound)
		return
	}
	s.mu.Lock()
	account := s.o.Account
	s.mu.Unlock()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprintf(w, `<!doctype html><meta name="viewport" content="width=device-width"><title>Stand-in sign-in</title>
<style>body{font:16px/1.5 system-ui;max-width:26rem;margin:12vh auto;padding:0 1rem}a{display:block;padding:.7rem;margin:.6rem 0;border:1px solid #888;border-radius:.5rem;text-align:center;color:inherit;text-decoration:none}</style>
<p><small>Development stand-in, not OpenAI</small><h1>Switchboard wants to use your ChatGPT plan</h1><p>Signed in as %s
<a id="allow" href="%s">Allow</a><a id="decline" href="%s">Don't allow</a>`,
		html.EscapeString(account), html.EscapeString(address+"&decision=allow"), html.EscapeString(address+"&decision=decline"))
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	f := r.PostForm
	s.mu.Lock()
	defer s.mu.Unlock()
	refuse := func(code string) { reply(w, 400, map[string]string{"error": code}) }
	var g grant
	switch f.Get("grant_type") {
	case "authorization_code":
		var ok bool
		g, ok = s.codes[f.Get("code")]
		delete(s.codes, f.Get("code"))
		if s.o.RefuseCode > 0 {
			s.o.RefuseCode--
			refuse("invalid_grant")
			return
		}
		sum := sha256.Sum256([]byte(f.Get("code_verifier")))
		if !ok || g.client != f.Get("client_id") || g.redirect != f.Get("redirect_uri") || g.challenge != b64(sum[:]) {
			refuse("invalid_grant")
			return
		}
	case "refresh_token":
		s.Renewals++
		if s.o.RefuseWith != "" {
			refuse(s.o.RefuseWith)
			return
		}
		var ok bool
		g, ok = s.refresh[f.Get("refresh_token")]
		delete(s.refresh, f.Get("refresh_token"))
		if !ok || g.client != f.Get("client_id") {
			refuse("refresh_token_reused")
			return
		}
		g.nonce = ""
	default:
		refuse("unsupported_grant_type")
		return
	}
	if f.Get("resource") != resource {
		refuse("invalid_target")
		return
	}
	now := time.Now()
	access, refresh := s.next("access"), s.next("refresh")
	s.access[access] = now.Add(time.Duration(s.o.TokenLife) * time.Second)
	s.refresh[refresh] = g
	nonce := g.nonce
	if s.o.BadNonce {
		nonce = "another"
	}
	out := map[string]any{"access_token": access, "refresh_token": refresh, "token_type": "Bearer", "expires_in": s.o.TokenLife, "scope": g.scope,
		"id_token": s.sign(map[string]any{"iss": s.URL, "aud": g.client, "sub": "user-" + g.account, "email": g.account, "nonce": nonce,
			"iat": now.Unix(), "exp": now.Add(time.Hour).Unix()})}
	at := now.Add(time.Duration(s.o.Earliest) * time.Second)
	if out["earliest_refresh_at"] = at.Unix(); s.o.DateText {
		out["earliest_refresh_at"] = at.UTC().Format(time.RFC3339)
	}
	reply(w, 200, out)
}

func (s *Server) sign(claims map[string]any) string {
	head, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": kid, "typ": "JWT"})
	body, _ := json.Marshal(claims)
	text := b64(head) + "." + b64(body)
	sum := sha256.Sum256([]byte(text))
	sig, _ := rsa.SignPKCS1v15(rand.Reader, s.key, crypto.SHA256, sum[:])
	return text + "." + b64(sig)
}

func (s *Server) revoke(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.o.RevokeFail {
		http.Error(w, "stand-in", 500)
		return
	}
	if _, ok := s.owners[r.PostForm.Get("client_id")]; !ok {
		reply(w, 400, map[string]string{"error": "invalid_client"})
		return
	}
	t := r.PostForm.Get("token")
	delete(s.refresh, t)
	s.Revoked = append(s.Revoked, t)
	w.WriteHeader(200)
}

func (s *Server) signedIn(w http.ResponseWriter, r *http.Request) bool {
	s.mu.Lock()
	until, ok := s.access[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	s.mu.Unlock()
	if !ok || time.Now().After(until) {
		fail(w, 401, "subscription_sharing_invalid_user", "")
		return false
	}
	return true
}

// ---------- the API ----------

const models = `{"models":[
 {"slug":"gpt-6.2-sol","display_name":"GPT-6.2 Sol","visibility":"list","supported_in_api":true,"context_window":400000,"input_modalities":["text","image"],
  "default_reasoning_level":"medium","supported_reasoning_levels":[{"effort":"low"},{"effort":"medium"},{"effort":"high"},{"effort":"xhigh"}]},
 {"slug":"gpt-6-luna","display_name":"GPT-6 Luna","visibility":"list","supported_in_api":true,"context_window":272000,"input_modalities":["text"],
  "default_reasoning_level":"low","supported_reasoning_levels":[{"effort":"low"},{"effort":"medium"}]},
 {"slug":"gpt-internal","display_name":"Internal","visibility":"hide","supported_in_api":false,"context_window":1000,"input_modalities":["text"]}]}`

var unsupported = strings.Fields(`background conversation max_output_tokens max_tool_calls metadata moderation multi_agent prompt
	prompt_cache_retention safety_identifier temperature top_logprobs top_p truncation user previous_response_id service_tier`)

// check is the first thing in a request OpenAI documents as refused ("": none).
func check(b map[string]any) string {
	for _, k := range unsupported {
		if _, ok := b[k]; ok {
			return k
		}
	}
	if b["store"] != false {
		return "store"
	}
	if b["stream"] != true {
		return "stream"
	}
	items, ok := b["input"].([]any)
	if !ok {
		return "input"
	}
	for i, x := range items {
		it, _ := x.(map[string]any)
		if it["role"] == "system" || it["type"] == "item_reference" {
			return fmt.Sprintf("input[%d]", i)
		}
	}
	tools, _ := b["tools"].([]any)
	for i, x := range tools {
		if t, _ := x.(map[string]any); t["type"] != "namespace" && t["type"] != "web_search" {
			return fmt.Sprintf("tools[%d]", i)
		}
	}
	return ""
}

func (s *Server) respond(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	s.mu.Lock()
	s.Asked++
	id := s.next("resp")
	code, status := s.o.Fail, s.o.Status
	if code != "" && s.o.Times > 0 {
		if s.o.Times--; s.o.Times == 0 {
			s.o.Fail = ""
		}
	}
	s.mu.Unlock()
	if len(raw) > 1<<20 {
		fail(w, 413, "request_too_large", "")
		return
	}
	if json.Unmarshal(raw, &body) != nil {
		fail(w, 400, "invalid_json", "")
		return
	}
	if p := check(body); p != "" {
		fail(w, 400, "subscription_sharing_unsupported_capability", p)
		return
	}
	if code != "" && status != 200 {
		fail(w, status, code, "")
		return
	}
	s.mu.Lock()
	s.Requests = append(s.Requests, Request{r.Header.Clone(), body})
	s.mu.Unlock()

	// (no Content-Type of its own: the real route may leave it out)
	w.Header()["Content-Type"] = nil
	send := func(kind string, v map[string]any) {
		v["type"] = kind
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, b)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	answer := func(status string) map[string]any {
		return map[string]any{"id": id, "object": "response", "created_at": time.Now().Unix(), "model": body["model"], "status": status, "output": []any{}}
	}
	send("response.created", map[string]any{"response": answer("in_progress")})
	if code != "" {
		a := answer("failed")
		a["error"] = map[string]string{"code": code, "message": "stand-in"}
		send("response.failed", map[string]any{"response": a})
		return
	}
	item := modelReply(body, id)
	added := map[string]any{}
	for k, v := range item {
		added[k] = v
	}
	added["status"] = "in_progress"
	if item["type"] == "message" {
		added["content"] = []any{}
	} else {
		added["arguments"] = ""
	}
	send("response.output_item.added", map[string]any{"output_index": 0, "item": added})
	if item["type"] == "message" {
		text := item["content"].([]any)[0].(map[string]any)["text"].(string)
		at := func(more map[string]any) map[string]any {
			more["item_id"], more["output_index"], more["content_index"] = item["id"], 0, 0
			return more
		}
		send("response.content_part.added", at(map[string]any{"part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}}}))
		for _, word := range strings.SplitAfter(text, " ") {
			send("response.output_text.delta", at(map[string]any{"delta": word}))
		}
		send("response.output_text.done", at(map[string]any{"text": text}))
		send("response.content_part.done", at(map[string]any{"part": map[string]any{"type": "output_text", "text": text, "annotations": []any{}}}))
	} else {
		at := map[string]any{"item_id": item["id"], "output_index": 0, "delta": item["arguments"]}
		send("response.function_call_arguments.delta", at)
		send("response.function_call_arguments.done", map[string]any{"item_id": item["id"], "output_index": 0, "arguments": item["arguments"]})
	}
	send("response.output_item.done", map[string]any{"output_index": 0, "item": item})
	a := answer("completed")
	a["output"] = []any{item}
	in := len(raw) / 4
	a["usage"] = map[string]any{"input_tokens": in, "output_tokens": 40, "total_tokens": in + 40,
		"input_tokens_details": map[string]int{"cached_tokens": in / 2}, "output_tokens_details": map[string]int{"reasoning_tokens": 0}}
	send("response.completed", map[string]any{"response": a})
}

var directive = regexp.MustCompile(`(?m)^\s*(tool|say) (.+)$`)

// modelReply is the "model": it does what the user's newest message with directives says, a line at
// a time ("tool <name> <json arguments>"), then says the "say" line; what the user wrote after
// that message is acknowledged at the end. Without directives it greets.
func modelReply(body map[string]any, id string) map[string]any {
	var steps [][]string
	done, later := 0, []string{}
	items, _ := body["input"].([]any)
	for _, x := range items {
		it, _ := x.(map[string]any)
		switch {
		case it["role"] == "user":
			text := textOf(it["content"])
			if d := directive.FindAllStringSubmatch(text, -1); d != nil {
				steps, done, later = d, 0, nil
			} else if strings.TrimSpace(text) != "" {
				later = append(later, text)
			}
		case it["type"] == "function_call":
			done++
		}
	}
	say := "Hello from the stand-in for your ChatGPT plan."
	if steps != nil {
		say, done = "Done.", min(done, len(steps))
		for i, d := range steps {
			if d[1] == "say" {
				say = d[2]
				if i < done {
					done++ // (a line that calls nothing isn't one of the calls)
				}
				continue
			}
			if i < done {
				continue
			}
			name, args, _ := strings.Cut(d[2], " ")
			return map[string]any{"type": "function_call", "id": "fc_" + id, "call_id": "call_" + id, "name": name, "arguments": args, "status": "completed"}
		}
		for _, l := range later {
			if len(l) > 200 {
				l = l[len(l)-200:]
			}
			say += " You also said: " + strings.TrimSpace(l)
		}
	}
	return map[string]any{"type": "message", "id": "msg_" + id, "role": "assistant", "status": "completed",
		"content": []any{map[string]any{"type": "output_text", "text": say, "annotations": []any{}}}}
}

func textOf(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	var out []string
	parts, _ := v.([]any)
	for _, p := range parts {
		o, _ := p.(map[string]any)
		if t, ok := o["text"].(string); ok {
			out = append(out, t)
		}
	}
	return strings.Join(out, "\n")
}

func (s *Server) next(what string) string {
	s.n++
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%s-%d-%x", what, s.n, b)
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, code, param string) {
	reply(w, status, map[string]any{"error": map[string]string{"code": code, "param": param, "type": "invalid_request_error", "message": "stand-in"}})
}
