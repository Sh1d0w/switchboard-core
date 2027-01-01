// Package upstream is a machine's way to its control plane, and the token its calls carry.
package upstream

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Server is the control plane reached directly, with this machine's token: an
// http.RoundTripper that adds the token to what goes to the control plane, and only to that.
type Server struct {
	url    string
	origin *url.URL
	file   string // where a rotated token is kept ("": it doesn't survive a restart)
	rt     http.RoundTripper

	mu    sync.Mutex
	token string
	// lastGood is the token the control plane last took (a hello, a rotation; at the start,
	// the one the service started with): a refusal that tried the other tokens on this
	// machine goes back to it.
	lastGood string
	// tried: the tokens a refusal (a bare 401) tried since the last one taken, so each is
	// tried once before the 5-minute wait (no back-to-back hellos).
	tried map[string]bool
	// unsaved: a token this process carries but hasn't kept in file yet — one picked up
	// from the token or env file (kept once a hello takes it: one the control plane refuses
	// never overwrites the token that last worked), or a rotated one whose write failed
	// (tried again at the next hello).
	unsaved string
}

// New is the control plane at address, reached with token. plainOK (SB_PLAIN_OK=1): http to a
// private (mesh) IP address is fine.
func New(address, token, file string, plainOK bool) (*Server, error) {
	address = strings.TrimRight(address, "/")
	if address == "" || !core.ValidMachineToken(token) {
		return nil, errors.New("set SB_SERVER and SB_TOKEN (a machine token from Settings > Machines)")
	}
	if err := secureServer(address, plainOK); err != nil {
		return nil, err
	}
	origin, err := url.Parse(address)
	if err != nil {
		return nil, err
	}
	return &Server{url: address, origin: origin, file: file, rt: serverTransport(address), token: token, lastGood: token}, nil
}

// URL is the control plane's address.
func (s *Server) URL() string { return s.url }

// RoundTrip sends r with the machine's token when it goes to the control plane (a redirect
// elsewhere never carries it).
func (s *Server) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Del("Authorization")
	if r.URL.Scheme == s.origin.Scheme && r.URL.Host == s.origin.Host {
		r.Header.Set("Authorization", "Bearer "+s.current())
	}
	return s.rt.RoundTrip(r)
}

// Accepted: the control plane took this token at a hello. It is the one to go back to,
// the refusal's tried list starts over, and a token this process carries unsaved (picked up,
// or a rotation's whose write failed) is kept in the token file now.
func (s *Server) Accepted(context.Context) {
	s.mu.Lock()
	tok := s.token
	s.lastGood, s.tried = tok, nil
	save := s.unsaved != "" && s.unsaved == tok
	s.mu.Unlock()
	if !save || s.file == "" {
		return
	}
	if err := s.writeTokenFile(tok); err != nil {
		log.Printf("the token isn't kept in %s (%v): this process carries on with it, and tries again at its next hello", s.file, err)
		return
	}
	s.mu.Lock()
	if s.unsaved == tok {
		s.unsaved = ""
	}
	s.mu.Unlock()
}

func (s *Server) current() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.token
}

// Reload picks up a new token someone put on this machine (its Owner rotated and handed
// one over), after a refusal (a bare 401): the token file the service reads from, or the env
// file the service manager loaded — the operator's route ("put it in SB_TOKEN") — which is what
// makes that instruction take effect while the machine runs. Each candidate is tried once per
// refusal: it says whether there is one this refusal hasn't tried. Once they're all tried it
// goes back to the token the control plane last took (a refusal from something that isn't the
// control plane — a proxy's moment, another server at the address — mustn't leave the machine
// on a token that never worked) and returns false: the caller waits 5 minutes, and the next
// refusal tries them all again. A picked-up token isn't written anywhere here: a hello that
// takes it keeps it (Accepted), so one the control plane refuses never overwrites the
// token file's.
func (s *Server) Reload(context.Context) bool {
	var candidates []string
	fileTok := "" // (what the token file holds)
	if s.file != "" {
		if b, err := os.ReadFile(s.file); err == nil {
			if t := strings.TrimSpace(string(b)); core.ValidMachineToken(t) {
				fileTok = t
				candidates = append(candidates, t)
			}
		}
	}
	for _, p := range s.envFiles() {
		if t, ok := sbTokenIn(p); ok {
			candidates = append(candidates, t)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tried == nil {
		s.tried = map[string]bool{}
	}
	s.tried[s.token] = true // (refused just now)
	for _, t := range candidates {
		if !s.tried[t] {
			s.tried[t] = true
			s.token, s.unsaved = t, t
			return true
		}
	}
	s.tried, s.unsaved = nil, ""
	if s.lastGood != "" {
		s.token = s.lastGood
		if s.file != "" && fileTok != s.lastGood {
			s.unsaved = s.lastGood // (a rotated token whose write failed: kept at the next hello)
		}
	}
	return false
}

// envFiles are the env files a service manager may have loaded the token from: the one beside
// the token file (a new install keeps both in one folder), then the standard location.
func (s *Server) envFiles() []string {
	var out []string
	if s.file != "" {
		out = append(out, filepath.Join(filepath.Dir(s.file), "env"))
	}
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
		out = append(out, filepath.Join(x, "switchboard-machine", "env"))
	} else if h, err := os.UserHomeDir(); err == nil {
		out = append(out, filepath.Join(h, ".config", "switchboard-machine", "env"))
	}
	return out
}

// sbTokenIn reads SB_TOKEN from an env file (a KEY=VALUE line); ok says the file held one.
func sbTokenIn(path string) (string, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(l), "SB_TOKEN="); ok {
			if t := strings.TrimSpace(v); core.ValidMachineToken(t) {
				return t, true
			}
		}
	}
	return "", false
}

// Rotate asks the control plane for a new machine token (it said to: hello flagged it, or
// a route answered the rotate header) and carries on with it. The order is what a crash is
// survived by: the token is kept where the service reads it from first (a few milliseconds:
// nothing has used it yet, so the control plane still answers this rotation's retry with it),
// then it becomes this process's — the one it replaces serves only hello and the rotation from
// now on, and the workers' requests need the new one — and the rotation id is forgotten last.
// A crash before the write restarts on the replaced token and the kept id, and the retry gets
// the same token; a crash after it restarts on the new token. (Used first and written second,
// the token's first use would end the retry, and a crash between the two would leave the
// machine with no token that works.) A write that fails is logged and tried again at the next
// hello: the token is in use either way. The rotation carries a rotation id the server binds
// the new token to: a retry — the answer was lost, or the agent restarted before it saved the
// token — gets the same token, until the new token's first use.
func (s *Server) Rotate(ctx context.Context, boot string) error {
	rid, err := s.rotationID()
	if err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]string{"rotation_id": rid, "boot": boot})
	req, err := http.NewRequestWithContext(ctx, "POST", s.url+"/machine/v1/token/rotate", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Transport: s}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("token rotate: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(b, &out); err != nil || !core.ValidMachineToken(out.Token) {
		return errors.New("the control plane sent no machine token")
	}
	var werr error
	if s.file != "" {
		werr = s.writeTokenFile(out.Token)
	}
	if rotateStep != nil {
		rotateStep("kept")
	}
	s.mu.Lock()
	s.token, s.lastGood, s.tried, s.unsaved = out.Token, out.Token, nil, ""
	if werr != nil {
		s.unsaved = out.Token // (kept at the next hello that takes it: Accepted)
	}
	s.mu.Unlock()
	s.forgetRotationID()
	switch {
	case s.file == "":
		log.Print("machine token rotated, but there's no token file to keep it in (SB_TOKEN_FILE): it won't survive a restart")
	case werr != nil:
		log.Printf("machine token rotated, but it isn't kept in %s (%v): this process carries on with it, and tries again at its next hello", s.file, werr)
	default:
		log.Printf("machine token rotated (kept in %s)", s.file)
	}
	return nil
}

// rotateStep is called at a rotation's steps (tests: "kept" — the token file is written, the
// token not yet in use, the rotation id still kept).
var rotateStep func(step string)

// rotationID is the id this machine's rotation carries (a random string, at most 64 letters,
// digits, - or _: core.ValidRotationID): the server binds the pending token to it, so a retry
// gets the same token instead of being refused ("a rotation is in flight"). It is kept beside
// the token file (a restart mid-rotation must retry with the same id) until the rotation's
// answer arrives; a hand-placed file that isn't an id's shape is ignored.
func (s *Server) rotationID() (string, error) {
	if s.file != "" {
		if b, err := os.ReadFile(s.file + ".rotating"); err == nil {
			if rid := strings.TrimSpace(string(b)); core.ValidRotationID(rid) {
				return rid, nil
			}
		}
	}
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	rid := hex.EncodeToString(b) // 48 chars of [0-9a-f]: a rotation id's alphabet
	if s.file != "" {
		if err := writeFile0600(s.file+".rotating", rid+"\n"); err != nil {
			return "", err
		}
	}
	return rid, nil
}

func (s *Server) forgetRotationID() {
	if s.file != "" {
		os.Remove(s.file + ".rotating")
	}
}

// writeFile0600 writes path durably: a fresh owner-only temp file in the same directory, its
// bytes synced, then renamed over path, then the directory synced (a crash must not leave a
// half-written token, or lose the rename itself).
func writeFile0600(path, content string) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // (a no-op once the rename lands)
	if _, err := tmp.WriteString(content); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	return store.FsyncDir(dir)
}

// writeTokenFile keeps the new token where the service reads it from (0600, durably), and the
// env file beside it in step (also durably: a crash mid-write must not leave SB_SERVER gone,
// or the service can't start). The step holds when the env file sits next to the token file —
// a new install does; a legacy install's env file elsewhere is picked up at a refused token
// instead (Reload).
func (s *Server) writeTokenFile(tok string) error {
	dir := filepath.Dir(s.file)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := writeFile0600(s.file, tok+"\n"); err != nil {
		return err
	}
	envPath := filepath.Join(dir, "env")
	b, err := os.ReadFile(envPath)
	if err != nil {
		return nil // no env file beside the token file (SB_TOKEN_FILE elsewhere): nothing to keep in step
	}
	lines := strings.Split(string(b), "\n")
	changed := false
	for i, l := range lines {
		if strings.HasPrefix(l, "SB_TOKEN=") {
			lines[i] = "SB_TOKEN=" + tok
			changed = true
		}
	}
	if !changed {
		return nil
	}
	if err := writeFile0600(envPath, strings.Join(lines, "\n")); err != nil {
		log.Printf("the token file is updated; the env file beside it isn't (%v)", err)
	}
	return nil
}
