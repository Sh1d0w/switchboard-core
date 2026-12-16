package chatweb

import (
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Refused hosts, without a flood or a bait (browser-sidecar plan §4.6). An agent's curl is
// refused one host at a time; a page asks for dozens (every tracker and font host on it). So
// what the chat's egress refuses for its browser is coalesced before it reaches the chat:
//
//   - Chrome's own background hosts are never reported (quietHosts);
//   - a host is reported once in 10 minutes, and at most 10 hosts a minute; past that, one
//     line at the minute's end says how many more there were;
//   - only a host the agent itself navigated to (its page's main frame, which the launcher
//     knows from CDP: Navigated) is askable, so a page can't line up a host for an "allow"
//     card. Nothing marks one yet: the launcher's CDP reader comes with the action log.

const (
	refusalEvery   = 10 * time.Minute // one report per host
	refusalWindow  = time.Minute
	refusalsPerWin = 10
	navigatedFor   = time.Minute // a navigation's mark lasts this long
	maxRefusalKeys = 1024
)

// quietHosts are Chrome's own requests with every flag and policy set (spike S2, fresh and
// kept profiles, 300 s and 120 s idle): CONNECT www.google.com:443 once a start and the
// network-time check at clients2.google.com once a fresh profile; and redirector.gvt1.com,
// Chrome's component downloads (seen once on a real unit, Chrome 159, a few seconds into its
// first page, --disable-component-update notwithstanding). Still
// decided by the chat's policy; only not reported, unless the agent navigated there itself.
var quietHosts = map[string]bool{"www.google.com": true, "clients2.google.com": true, "redirector.gvt1.com": true}

// Refusal is one line for the chat about its browser's refused hosts: a host (Host, Reason;
// Askable when the agent's own navigation was refused), or More hosts past the minute's cap.
type Refusal struct {
	Host, Reason string
	Askable      bool
	More         int
}

// Text is the refusal's line for the chat.
func (r Refusal) Text() string {
	if r.More > 0 {
		return fmt.Sprintf("The browser's pages asked for %d more hosts that this chat's network rules refuse.", r.More)
	}
	return fmt.Sprintf("The browser was refused %s: %s", r.Host, r.Reason)
}

// refusals coalesces one chat's.
type refusals struct {
	mu        sync.Mutex
	out       func(Refusal)
	now       func() time.Time
	after     func(time.Duration, func())
	reported  map[string]time.Time // host (+ "!" when askable) → last report
	navigated map[string]time.Time // host → the agent's navigation there
	winStart  time.Time
	inWin     int
	more      map[string]bool // the hosts past the minute's cap
	flushing  bool
}

func newRefusals(out func(Refusal)) *refusals {
	return &refusals{out: out, now: time.Now, after: func(d time.Duration, f func()) { time.AfterFunc(d, f) },
		reported: map[string]time.Time{}, navigated: map[string]time.Time{}, more: map[string]bool{}}
}

// markNavigated marks host as the agent's own navigation (its main frame), for a while.
func (r *refusals) markNavigated(host string) {
	host = normHost(host)
	if host == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	if len(r.navigated) >= maxRefusalKeys {
		prune(r.navigated, now, navigatedFor)
	}
	if len(r.navigated) < maxRefusalKeys {
		r.navigated[host] = now
	}
}

// refused takes one refusal of the chat's egress.
func (r *refusals) refused(host, reason string) {
	host = normHost(host)
	if host == "" {
		return
	}
	r.mu.Lock()
	now := r.now()
	nav, ok := r.navigated[host]
	askable := ok && now.Sub(nav) < navigatedFor
	if quietHosts[host] && !askable {
		r.mu.Unlock()
		return
	}
	key := host
	if askable {
		key += "!"
	}
	if last, ok := r.reported[key]; ok && now.Sub(last) < refusalEvery {
		r.mu.Unlock()
		return
	}
	if now.Sub(r.winStart) >= refusalWindow {
		r.winStart, r.inWin = now, 0
	}
	// (the agent's own navigation is always said: it isn't a page's flood)
	if !askable && r.inWin >= refusalsPerWin {
		// (hosts, not requests: a page asking for one host a hundred times is one more)
		if len(r.more) < maxRefusalKeys {
			r.more[host] = true
		}
		if !r.flushing {
			r.flushing = true
			r.after(r.winStart.Add(refusalWindow).Sub(now), r.flush)
		}
		r.mu.Unlock()
		return
	}
	if !askable {
		r.inWin++
	}
	if len(r.reported) >= maxRefusalKeys {
		prune(r.reported, now, refusalEvery)
	}
	if len(r.reported) < maxRefusalKeys {
		r.reported[key] = now
	}
	r.mu.Unlock()
	r.out(Refusal{Host: host, Reason: clip(reason, 300), Askable: askable})
}

// flush says how many hosts the minute's cap held back.
func (r *refusals) flush() {
	r.mu.Lock()
	n := len(r.more)
	r.more, r.flushing = map[string]bool{}, false
	r.mu.Unlock()
	if n > 0 {
		r.out(Refusal{More: n})
	}
}

func prune(m map[string]time.Time, now time.Time, keep time.Duration) {
	for k, t := range m {
		if now.Sub(t) >= keep {
			delete(m, k)
		}
	}
}

// normHost is a refused host as it is said to the chat: a host name or an address, nothing
// else ("": not said). What reports it is the chat's egress, which heard it from the browser's
// unit: a line of the chat's, which its agent reads, takes no other text from there.
func normHost(h string) string {
	h = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(h), "."))
	if a, err := netip.ParseAddr(strings.Trim(h, "[]")); err == nil && a.Zone() == "" {
		return a.String()
	}
	if !hostName(h) {
		return ""
	}
	return h
}

// NormHost is a refused host as it may be said to a chat (a host name or an address; "":
// neither): the control plane checks a machine's report of one with it.
func NormHost(h string) string { return normHost(h) }

// Refusals hooks a chat's browser's refused hosts to the chat: the control plane's egress for
// the browser (Config.Egress) reports each refusal here, and Config.Refused hears them
// coalesced.
func (m *Manager) Refusals(thread string) func(host, reason string) {
	return func(host, reason string) { m.refusalsOf(thread).refused(host, reason) }
}

// Navigated marks host as where the agent's own navigation went in a chat's browser: a
// refusal of it is askable (the launcher's CDP reader, with the action log, calls it).
func (m *Manager) Navigated(thread, host string) { m.refusalsOf(thread).markNavigated(host) }

func (m *Manager) refusalsOf(thread string) *refusals {
	if !validThread(thread) {
		return newRefusals(func(Refusal) {})
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.webLocked(thread)
	if d.refusals == nil {
		d.refusals = newRefusals(func(r Refusal) {
			if m.cfg.Refused != nil {
				m.cfg.Refused(thread, r)
			}
			go m.tellBlocked(thread, r)
		})
	}
	return d.refusals
}

// tellBlocked gives the browser's launcher a refusal's line for its action log (the viewers'
// only: the launcher has it from here, coalesced, as the chat does).
func (m *Manager) tellBlocked(thread string, r Refusal) {
	m.mu.Lock()
	d := m.webs[thread]
	running := d != nil && d.state == Running
	m.mu.Unlock()
	if !running {
		return
	}
	q := url.Values{}
	if r.More > 0 {
		q.Set("more", strconv.Itoa(r.More))
	} else {
		q.Set("host", r.Host)
		q.Set("reason", clip(r.Reason, 120))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://browser/blocked?"+q.Encode(), nil)
	if resp, err := m.ctlClient(thread).Do(req); err == nil {
		resp.Body.Close()
	}
}
