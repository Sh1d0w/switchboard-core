package antigravitystandin

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Options say how it behaves; POST /standin changes them while it runs.
type Options struct {
	Account    string  `json:"account"`     // the email address that signs in
	Tier       string  `json:"tier"`        // the plan's name
	FiveHour   float64 `json:"five_hour"`   // the share left of the 5-hour window, 0..1
	Weekly     float64 `json:"weekly"`      // …of the week
	TokenLife  int     `json:"token_life"`  // seconds
	Rotate     bool    `json:"rotate"`      // a renewal ends the refresh token it used
	RefuseCode int     `json:"refuse_code"` // the next code exchanges refused (invalid_grant)
	Revoked    bool    `json:"revoked"`     // every renewal refused (invalid_grant)
	// Fail refuses the model with a Google error: limit, suspended, refused, unavailable
	Fail  string `json:"fail"`
	Times int    `json:"times"` // …this many times (0: until changed)
	Pause int    `json:"pause"` // milliseconds between a reply's words
	// Flags are the switches Google turns features on with: hooks, plugins and the like run only
	// when they're on, so a leak test needs them.
	Flags map[string]bool `json:"flags"`
}

// Call is a request to the model it took.
type Call struct {
	Model  string `json:"model"`
	Text   string `json:"text"` // the last thing said to it
	Access string `json:"access"`
}

type state struct {
	mu       sync.Mutex
	o        Options
	n        int
	refresh  map[string]bool
	access   map[string]time.Time
	Calls    []Call
	Renewals int
	Unplayed []string // Google paths asked for that it doesn't play
	LastBody []byte   // the last model request, whole
}

func (s *Server) reset() {
	s.refresh, s.access = map[string]bool{}, map[string]time.Time{}
	s.o = Options{Account: "sam@example.com", Tier: "Google AI Pro", FiveHour: 0.62, Weekly: 0.81, TokenLife: 3600, Pause: 5}
}

// Set changes how it behaves.
func (s *Server) Set(change func(*Options)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(&s.o)
}

// Look runs f with the server's records held still.
func (s *Server) Look(f func(*Server)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(s)
}

// control is what a test or a person asks it directly: GET /standin, POST /standin (Options).
func (s *Server) control(w http.ResponseWriter, r *http.Request) {
	switch r.Method + " " + r.URL.Path {
	case "GET /ca.pem":
		_, _ = w.Write(s.caPEM)
	case "GET /last":
		s.mu.Lock()
		defer s.mu.Unlock()
		_, _ = w.Write(s.LastBody)
	case "GET /standin":
		s.mu.Lock()
		defer s.mu.Unlock()
		reply(w, 200, map[string]any{"options": s.o, "calls": s.Calls, "renewals": s.Renewals, "unplayed": s.Unplayed})
	case "POST /standin":
		var err error
		s.Set(func(o *Options) { err = json.NewDecoder(r.Body).Decode(o) })
		if err != nil {
			http.Error(w, err.Error(), 400)
		}
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) google(w http.ResponseWriter, r *http.Request, host string) {
	body, _ := io.ReadAll(r.Body)
	path := r.URL.Path
	switch {
	case host == "oauth2.googleapis.com" && path == "/token":
		_ = r.ParseForm()
		s.token(w, body)
		return
	case host == "oauth2.googleapis.com" && path == "/revoke":
		reply(w, 200, map[string]any{})
		return
	case host == "play.googleapis.com": // (telemetry: taken, not looked at)
		w.WriteHeader(200)
		return
	}
	if !s.signedIn(r) {
		failure(w, 401, "UNAUTHENTICATED", "Request had invalid authentication credentials.", nil)
		return
	}
	s.mu.Lock()
	o := s.o
	s.mu.Unlock()
	tier := map[string]any{"id": "standard-tier", "name": o.Tier, "description": o.Tier, "isDefault": true}
	switch {
	case path == "/oauth2/v2/userinfo":
		reply(w, 200, map[string]any{"id": "100000000000000000001", "email": o.Account, "verified_email": true, "name": "Sam"})
	case strings.HasSuffix(path, ":loadCodeAssist"):
		reply(w, 200, map[string]any{"currentTier": tier, "allowedTiers": []any{tier}, "paidTier": map[string]any{"id": "g1-pro-tier", "name": o.Tier},
			"cloudaicompanionProject": "standin-project", "g1Tier": "g1-pro-tier"})
	case strings.HasSuffix(path, ":onboardUser"):
		reply(w, 200, map[string]any{"name": "operations/1", "done": true, "response": map[string]any{
			"@type": "type.googleapis.com/google.internal.cloud.code.v1internal.OnboardUserResponse", "cloudaicompanionProject": map[string]any{"id": "standin-project"}}})
	case strings.HasSuffix(path, ":fetchUserInfo"):
		reply(w, 200, map[string]any{"userSettings": map[string]any{"consumerTermsAccepted": true}, "regionCode": "DE"})
	case strings.HasSuffix(path, ":listExperiments"):
		flags := []any{}
		for name, on := range o.Flags {
			flags = append(flags, map[string]any{"name": name, "boolValue": on})
		}
		reply(w, 200, map[string]any{"flags": flags})
	case strings.HasSuffix(path, ":fetchAdminControls"), strings.HasSuffix(path, ":recordCodeAssistMetrics"),
		strings.HasSuffix(path, ":recordTrajectoryAnalytics"), strings.HasSuffix(path, ":recordClientEvent"):
		reply(w, 200, map[string]any{})
	case strings.HasSuffix(path, ":fetchAvailableModels"):
		reply(w, 200, models())
	case strings.HasSuffix(path, ":retrieveUserQuotaSummary"):
		reply(w, 200, quota(o))
	case strings.HasSuffix(path, ":streamGenerateContent"), strings.HasSuffix(path, ":generateContent"):
		s.generate(w, r, body, strings.Contains(path, "stream"))
	default:
		s.mu.Lock()
		if len(s.Unplayed) < 200 {
			s.Unplayed = append(s.Unplayed, r.Method+" "+host+path)
		}
		s.mu.Unlock()
		failure(w, 404, "NOT_FOUND", "the stand-in doesn't play "+path, nil)
	}
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// failure answers as Google's APIs do.
func failure(w http.ResponseWriter, code int, status, message string, details []any) {
	reply(w, code, map[string]any{"error": map[string]any{"code": code, "message": message, "status": status, "details": details}})
}

func (s *Server) next(what string) string { // (held)
	s.n++
	return fmt.Sprintf("%s-%d", what, s.n)
}
