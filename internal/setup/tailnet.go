package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/ui"
)

// Tailnet Lock, as this computer sees it: under the lock a new computer waits until one of
// the tailnet's signing devices signs it. The script names its keys (@sign); when this
// computer is a signing device and sees that device held back, it can sign it from here,
// after checking again (still held back, still the same device) just before.

type lockStatus struct {
	Enabled     bool
	PublicKey   string
	TrustedKeys []struct{ Public string }
	VisiblePeers,
	FilteredPeers []lockPeerJSON
}

type lockPeerJSON struct {
	NodeKey      string
	DNSName      string
	Name         string
	TailscaleIPs []string
}

// IsSigningDevice reports whether `tailscale lock status --json` (this computer's) says it is
// a signing device: Tailnet Lock on, and its own key among the trusted ones.
func IsSigningDevice(lockStatusJSON []byte) bool {
	var st lockStatus
	if json.Unmarshal(lockStatusJSON, &st) != nil || !st.Enabled || st.PublicKey == "" {
		return false
	}
	for _, k := range st.TrustedKeys {
		if k.Public == st.PublicKey {
			return true
		}
	}
	return false
}

// LockPeer is what this computer knows of nodeKey: state "locked" (a peer held back for want
// of a signature), "signed" or ""; name "box-3 (100.64.0.7)" (its name and first address).
func LockPeer(lockStatusJSON []byte, nodeKey string) (state, name string) {
	var st lockStatus
	if json.Unmarshal(lockStatusJSON, &st) != nil || nodeKey == "" {
		return "", ""
	}
	for _, list := range []struct {
		state string
		peers []lockPeerJSON
	}{{"locked", st.FilteredPeers}, {"signed", st.VisiblePeers}} {
		for _, p := range list.peers {
			if p.NodeKey != nodeKey {
				continue
			}
			name, _, _ := strings.Cut(p.DNSName, ".")
			ip := ""
			if len(p.TailscaleIPs) > 0 {
				ip = p.TailscaleIPs[0]
			}
			if name == "" {
				name = p.Name
			}
			switch {
			case name == "" && ip == "":
				name = nodeKey[:min(16, len(nodeKey))] + "…"
			case name == "":
				name = ip
			case ip != "":
				name += " (" + ip + ")"
			}
			return list.state, name
		}
	}
	return "", ""
}

// tailscaleHere runs tailscale on this computer with args, killed after timeout. result: 0
// ok, 1 failed (a non-zero exit, a crash, killed), 2 not installed.
func tailscaleHere(ctx context.Context, env []string, timeout time.Duration, args ...string) (result int, stdout, stderr []byte) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := command(ctx, env, "tailscale", args...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return 2, nil, nil
	case err != nil:
		return 1, out.Bytes(), errb.Bytes()
	}
	return 0, out.Bytes(), errb.Bytes()
}

// signer follows one sign request (gen) while the script waits for a signature. Everything
// it learns comes back to the engine's loop on results, tagged with the request it was for,
// so an answer about an earlier request is dropped.
type signer struct {
	env     []string
	every   time.Duration
	results chan signResult

	gen       int
	args      []string // nodekey:… [tlpub:…]
	state     Sign
	querying  bool
	polling   bool
	asked     string // the peer the sign-here question was asked for
	declined  bool
	autoSign  bool // --sign-here
	reqCtx    context.Context
	cancelReq context.CancelFunc
}

// Sign is the engine's copy of ui.Sign.
type Sign struct {
	NodeKey, TLPub, Peer string
	CanSignHere, Signing bool
	Error                string
}

type signResult struct {
	gen    int
	kind   string // "status", "check" (just before signing), "sign"
	result int
	out    []byte
	err    []byte
	shown  string // check: the peer shown when asked
}

func newSigner(env []string, every time.Duration, autoSign bool) *signer {
	return &signer{env: env, every: every, autoSign: autoSign, results: make(chan signResult, 8)}
}

// clear forgets the request: what is still on its way about it is stale.
func (s *signer) clear() {
	s.gen++
	if s.cancelReq != nil {
		s.cancelReq()
		s.cancelReq = nil
	}
	s.args = nil
	s.state = Sign{}
	s.querying, s.polling = false, false
	s.asked, s.declined = "", false
}

func (s *signer) active() bool { return len(s.args) > 0 }

// start follows a new request (the script's @sign line); false when it's the same as now.
func (s *signer) start(ctx context.Context, nodeKey, tlpub string) bool {
	args := []string{nodeKey}
	if tlpub != "" {
		args = append(args, tlpub)
	}
	if strings.Join(args, " ") == strings.Join(s.args, " ") {
		return false
	}
	s.clear()
	s.args = args
	s.state = Sign{NodeKey: nodeKey, TLPub: tlpub}
	s.reqCtx, s.cancelReq = context.WithCancel(ctx)
	s.polling = true
	s.query()
	go s.poll(s.reqCtx, s.gen)
	return true
}

// poll asks again every few seconds while the request is current (the results say when to
// stop: not a signing device, or signed).
func (s *signer) poll(ctx context.Context, gen int) {
	defer ui.Recover()
	t := time.NewTicker(s.every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			select {
			case s.results <- signResult{gen: gen, kind: "tick"}:
			case <-ctx.Done():
				return
			}
		}
	}
}

// run runs tailscale for the current request; a cleared request kills it.
func (s *signer) run(kind, shown string, timeout time.Duration, args ...string) {
	gen, ctx := s.gen, s.reqCtx
	go func() {
		defer ui.Recover()
		r, out, errb := tailscaleHere(ctx, s.env, timeout, args...)
		select {
		case s.results <- signResult{gen: gen, kind: kind, result: r, out: out, err: errb, shown: shown}:
		case <-ctx.Done():
		}
	}()
}

func (s *signer) query() {
	if s.querying || !s.active() {
		return
	}
	s.querying = true
	s.run("status", "", 10*time.Second, "lock", "status", "--json")
}

// signHere signs from this computer: checked again first, since the key came from the other
// computer. false when it can't now.
func (s *signer) signHere() bool {
	if !s.active() || !s.state.CanSignHere || s.state.Peer == "" || s.state.Signing {
		return false
	}
	s.state.Signing = true
	s.state.Error = ""
	s.run("check", s.state.Peer, 10*time.Second, "lock", "status", "--json")
	return true
}

// handle takes one result in; it reports whether the state changed and whether to ask the
// user (this computer can sign, sees the device, and hasn't been asked about it).
func (s *signer) handle(r signResult) (changed, ask bool) {
	if r.gen != s.gen || !s.active() {
		return false, false
	}
	before := s.state
	switch r.kind {
	case "tick":
		if s.polling {
			s.query()
		}
		return false, false
	case "status":
		s.querying = false
		if r.result == 2 { // no Tailscale here: nothing to sign with
			s.polling = false
			break
		}
		if r.result != 0 { // (asked again on the next look)
			break
		}
		s.state.CanSignHere = IsSigningDevice(r.out)
		st, name := LockPeer(r.out, s.args[0])
		if st == "locked" {
			s.state.Peer = name
		} else {
			s.state.Peer = ""
		}
		if !s.state.CanSignHere || st == "signed" {
			s.polling = false // (not a signing device; or signed: the setup goes on by itself)
		}
	case "check":
		st, name := "", ""
		if r.result == 0 {
			st, name = LockPeer(r.out, s.args[0])
		}
		if st == "locked" && name == r.shown {
			s.run("sign", "", 30*time.Second, append([]string{"lock", "sign"}, s.args...)...)
			return false, false
		}
		s.state.Signing = false
		if st != "signed" { // (signed: the setup notices by itself)
			if r.result == 2 {
				s.state.Error = "Tailscale's command isn't installed on this computer."
			} else {
				s.state.Error = "This computer no longer sees " + r.shown + " waiting to be signed."
			}
			s.state.Peer = ""
		}
	case "sign":
		s.state.Signing = false
		if r.result == 2 {
			s.state.Error = "Tailscale's command isn't installed on this computer."
		} else if r.result != 0 { // (signed: the script notices and goes on by itself)
			said := strings.TrimSpace(string(append(r.err, r.out...)))
			low := strings.ToLower(said)
			switch {
			case strings.Contains(low, "access denied") || strings.Contains(low, "permission"):
				s.state.Error = "This computer's Tailscale needs administrator rights to sign: run the command in a terminal with sudo."
			case said == "":
				s.state.Error = "Signing failed: Tailscale didn't answer."
			default:
				s.state.Error = said[:min(300, len(said))]
			}
		}
		s.query() // (shown signed soon after)
	}
	changed = s.state != before
	if s.state.CanSignHere && s.state.Peer != "" && !s.state.Signing && s.asked != s.state.Peer && !s.declined {
		if s.autoSign {
			s.asked = s.state.Peer
			s.signHere()
			changed = true
		} else {
			s.asked = s.state.Peer
			ask = true
		}
	}
	return changed, ask
}
