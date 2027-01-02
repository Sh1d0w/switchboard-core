// Package grokstandin plays xAI for the Grok plan's development and tests: the documented REST
// routes, the sign-in the SDK makes with an API key, and the SDK's own routes. What the real SDK
// sends on those is private, so they are only recorded; the SDK in sdk/, which stands in for
// the real one by its documented API, speaks a plain JSON of its own there. It is no proof of how
// the real service behaves. A server uses it through SB_GROK_PLAN_API.
package grokstandin

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
)

const (
	pathRun    = "/agent.v1.AgentService/RunSSE"
	pathAppend = "/aiserver.v1.BidiService/BidiAppend"
	pathSignIn = "/auth/exchange_user_api_key"
)

var codes = map[int]string{429: "resource_exhausted", 401: "unauthenticated", 403: "permission_denied", 503: "unavailable"}

// Call is a tool the model calls.
type Call struct {
	Tool string         `json:"tool"`
	Args map[string]any `json:"args"`
}

// Turn is what the model does with one message: it says Text, makes its Calls (all at once),
// then says After.
type Turn struct {
	Think string `json:"think"`
	Text  string `json:"text"`
	Calls []Call `json:"calls"`
	After string `json:"after"`
}

// Options say how it behaves; POST /standin changes them while it runs.
type Options struct {
	Key     string `json:"key"`     // the only API key it takes ("": any)
	Account string `json:"account"` // the email address the key belongs to
	NoSDK   bool   `json:"no_sdk"`  // the key may not sign in to the SDK
	Models  string `json:"models"`  // GET /v1/models' items, as JSON
	Fail    int    `json:"fail"`    // runs are refused with this HTTP status
	// FailAppend refuses a tool's result with this HTTP status.
	FailAppend int    `json:"fail_append"`
	NoEmail    bool   `json:"no_email"` // the key's account isn't named, only the key
	Turns      []Turn `json:"turns"`    // what it does with the next messages, then the plain answer
}

const defaultModels = `[
 {"id":"grok-build-1","displayName":"Grok Build 1","parameters":[
   {"id":"effort","values":[{"value":"low"},{"value":"medium"},{"value":"high"}]},
   {"id":"context","values":[{"value":"200k"},{"value":"1m"}]}],
  "variants":[{"params":[{"id":"effort","value":"medium"},{"id":"context","value":"200k"}],"displayName":"Grok Build 1","isDefault":true}]},
 {"id":"grok-build-1-mini","displayName":"Grok Build 1 Mini"}]`

// Request is one it took.
type Request struct {
	Path, Auth string
	Body       []byte
}

type Server struct {
	mu       sync.Mutex
	o        Options
	n        int
	session  string
	results  map[string]chan string
	Requests []Request
}

func New(o Options) *Server {
	return &Server{o: o, results: map[string]chan string{}}
}

func (s *Server) Set(change func(*Options)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(&s.o)
}

// Expire ends the session token, as xAI may at any time.
func (s *Server) Expire() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.session = ""
}

// Seen are the requests to path, in order.
func (s *Server) Seen(path string) (out []Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.Requests {
		if r.Path == path {
			out = append(out, r)
		}
	}
	return out
}

func answer(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func refuse(w http.ResponseWriter, status int, code string) {
	answer(w, status, map[string]string{"code": code, "message": "stand-in: " + code})
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return
	}
	auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	s.mu.Lock()
	if r.URL.Path != "/standin" {
		s.Requests = append(s.Requests, Request{r.URL.Path, auth, body})
	}
	o, session := s.o, s.session
	s.mu.Unlock()
	keyOK := auth != "" && auth != "switchboard" && (o.Key == "" || auth == o.Key)
	switch r.URL.Path {
	case "/standin":
		s.mu.Lock()
		defer s.mu.Unlock()
		turns := s.o.Turns
		s.o.Turns = nil // (else the new ones are decoded over the old)
		if err := json.Unmarshal(body, &s.o); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
		}
		if s.o.Turns == nil {
			s.o.Turns = turns
		}
	case "/v1/me":
		if !keyOK {
			refuse(w, http.StatusUnauthorized, "unauthenticated")
			return
		}
		account := o.Account
		if account == "" {
			account = "sam@example.com"
		}
		me := map[string]string{"apiKeyName": "Switchboard"}
		if !o.NoEmail {
			me["userEmail"] = account
		}
		answer(w, 200, me)
	case "/v1/models":
		if !keyOK {
			refuse(w, http.StatusUnauthorized, "unauthenticated")
			return
		}
		models := o.Models
		if models == "" {
			models = defaultModels
		}
		answer(w, 200, map[string]json.RawMessage{"items": json.RawMessage(models)})
	case pathSignIn:
		if !keyOK || o.NoSDK {
			refuse(w, http.StatusForbidden, "permission_denied")
			return
		}
		s.mu.Lock()
		s.n++
		s.session = fmt.Sprintf("session-%d", s.n)
		t := s.session
		s.mu.Unlock()
		answer(w, 200, map[string]string{"accessToken": t, "refreshToken": "refresh-" + t})
	default:
		if session == "" || auth != session {
			refuse(w, http.StatusUnauthorized, "unauthenticated")
			return
		}
		switch r.URL.Path {
		case pathRun:
			s.run(w, r, o, body)
		case pathAppend:
			if o.FailAppend != 0 {
				refuse(w, o.FailAppend, codes[o.FailAppend])
				return
			}
			s.append(w, body)
		default:
			answer(w, 200, map[string]any{})
		}
	}
}

func (s *Server) append(w http.ResponseWriter, body []byte) {
	var m struct{ ID, Result string }
	if json.Unmarshal(body, &m) == nil {
		s.mu.Lock()
		c := s.results[m.ID]
		delete(s.results, m.ID)
		s.mu.Unlock()
		if c != nil {
			c <- m.Result
		}
	}
	answer(w, 200, map[string]any{})
}

func (s *Server) run(w http.ResponseWriter, r *http.Request, o Options, body []byte) {
	if o.Fail != 0 {
		refuse(w, o.Fail, codes[o.Fail])
		return
	}
	var m struct {
		Text  string
		Tools []string
	}
	if json.Unmarshal(body, &m) != nil { // (the real SDK: recorded, and no further)
		refuse(w, http.StatusNotImplemented, "unimplemented")
		return
	}
	turn := Turn{Text: "Hello from the stand-in for Grok."}
	s.mu.Lock()
	if len(s.o.Turns) > 0 {
		turn, s.o.Turns = s.o.Turns[0], s.o.Turns[1:]
	}
	s.mu.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	rc := http.NewResponseController(w)
	send := func(v any) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "data: %s\n\n", b)
		_ = rc.Flush()
	}
	say := func(kind, text string) {
		for _, word := range strings.SplitAfter(text, " ") {
			if word != "" {
				send(map[string]string{"type": kind, "text": word})
			}
		}
	}
	say("thinking-delta", turn.Think)
	say("text-delta", turn.Text)
	var waiting []chan string
	for _, c := range turn.Calls {
		if !slices.Contains(m.Tools, c.Tool) {
			say("text-delta", "(no tool "+c.Tool+")")
			continue
		}
		s.mu.Lock()
		s.n++
		id, ch := fmt.Sprintf("tool-%d", s.n), make(chan string, 1)
		s.results[id] = ch
		s.mu.Unlock()
		waiting = append(waiting, ch)
		send(map[string]any{"type": "call", "id": id, "name": c.Tool, "args": c.Args})
	}
	for _, ch := range waiting {
		select {
		case <-ch:
		case <-r.Context().Done():
			return
		}
	}
	say("text-delta", turn.After)
	out := len(turn.Think+turn.Text+turn.After)/4 + 1
	send(map[string]any{"type": "end", "usage": map[string]int{"inputTokens": len(m.Text)/4 + 1, "outputTokens": out, "cacheReadTokens": 1200 * len(turn.Calls), "cacheWriteTokens": 0}})
}
