package core

import (
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A chat's activity log: the shell commands its agent ran, as its harness reported them (its
// stored tool_call events), and the hosts it reached (netlog.go). Both lists, their totals
// and their filters are worked out here, so every client shows the same.

// AuditQuery picks a part of a chat's activity log.
type AuditQuery struct {
	Text   string // commands, or hosts, holding it (any case)
	Failed bool   // only what didn't end well
	Limit  int    // rows a page
	Before int64  // commands: those before this one (an id of the last page)
	Offset int    // hosts: how many to skip
	Loc    *time.Location
}

// AuditDay is one day's totals, in the query's time zone.
type AuditDay struct {
	Day         string `json:"day"` // 2027-01-02
	Commands    int    `json:"commands,omitempty"`
	Hosts       int    `json:"hosts,omitempty"`
	Connections int64  `json:"connections,omitempty"`
}

// AuditCommand is one shell command an agent ran.
type AuditCommand struct {
	ID       int64  `json:"id"`           // its event's
	Started  int64  `json:"started"`      // ms; when it was stored, where the runner didn't say
	MS       *int64 `json:"ms,omitempty"` // how long it took (unknown: left out)
	Command  string `json:"command"`
	Cut      bool   `json:"cut,omitempty"` // the record holds only its start
	Cwd      string `json:"cwd,omitempty"`
	Result   string `json:"result"` // ok | failed | timed_out | stopped
	ExitCode *int   `json:"exit,omitempty"`
	Output   string `json:"output,omitempty"`
}

// AuditCommands is a page of a chat's commands, newest first; the totals are of everything
// the filters keep, on the first page only.
type AuditCommands struct {
	Commands []AuditCommand `json:"commands"`
	More     bool           `json:"more"`
	Total    int            `json:"total"`
	First    int64          `json:"first,omitempty"` // the earliest start
	Last     int64          `json:"last,omitempty"`  // the latest
	Days     []AuditDay     `json:"days,omitempty"`
}

// AuditStretch is connections to a host less than a minute apart that ended the same way.
type AuditStretch struct {
	First       int64  `json:"first"` // the first one's start
	Last        int64  `json:"last"`  // the last one's end
	Connections int64  `json:"connections"`
	Sent        int64  `json:"sent"`
	Received    int64  `json:"received"`
	Outcome     string `json:"outcome"` // ok | refused | failed
	Reason      string `json:"reason,omitempty"`
	Why         string `json:"why,omitempty"` // the reason in words
}

// AuditHost is one host and port a chat reached, or tried to, from one place.
type AuditHost struct {
	Host        string         `json:"host"` // "": more hosts than the log keeps apart
	Port        int            `json:"port"`
	Via         string         `json:"via"`
	First       int64          `json:"first"`
	Last        int64          `json:"last"`
	OpenMS      int64          `json:"open_ms"` // its stretches' lengths added up; none got through: the time waited
	Connections int64          `json:"connections"`
	Failed      int64          `json:"failed"` // of them, refused or failed
	Sent        int64          `json:"sent"`
	Received    int64          `json:"received"`
	Outcome     string         `json:"outcome"` // ok | refused | failed | mixed (some of them)
	Reason      string         `json:"reason,omitempty"`
	Why         string         `json:"why,omitempty"`
	Stretches   []AuditStretch `json:"stretches"` // newest first, at most 50
	Count       int            `json:"stretch_count"`
}

// AuditNetwork is a page of a chat's hosts, the latest active first, with the totals of
// everything the filters keep.
type AuditNetwork struct {
	Hosts       []AuditHost `json:"hosts"`
	More        bool        `json:"more"`
	Total       int         `json:"total"`
	Connections int64       `json:"connections"`
	Sent        int64       `json:"sent"`
	Received    int64       `json:"received"`
	Days        []AuditDay  `json:"days,omitempty"`
	// LoggedWith: a consult agent shares the container of this chat, which has its connections.
	LoggedWith      string `json:"logged_with,omitempty"`
	LoggedWithTitle string `json:"logged_with_title,omitempty"`
}

const (
	auditPage      = 100
	auditPageMax   = 500
	auditStretches = 50
)

func (q *AuditQuery) norm() {
	q.Text = strings.ToLower(strings.TrimSpace(q.Text))
	if q.Limit <= 0 {
		q.Limit = auditPage
	}
	q.Limit = min(q.Limit, auditPageMax)
	q.Offset = max(q.Offset, 0)
	if q.Loc == nil {
		q.Loc = time.Local
	}
}

func (q *AuditQuery) day(ms int64) string { return time.UnixMilli(ms).In(q.Loc).Format("2006-01-02") }

// ---------- commands ----------

// shellCall is a stored shell command, with vals masked in what its input decodes to.
func shellCall(ev store.Event, vals []string) (AuditCommand, bool) {
	var p struct {
		Title    string `json:"title"`
		Kind     string `json:"kind"`
		Status   string `json:"status"`
		Input    string `json:"input"`
		Output   string `json:"output"`
		Exit     *int   `json:"exit"`
		TimedOut bool   `json:"timed_out"`
		Stopped  bool   `json:"stopped"`
		Started  int64  `json:"started"`
		MS       *int64 `json:"ms"`
	}
	if json.Unmarshal(ev.Payload, &p) != nil || p.Kind != "execute" {
		return AuditCommand{}, false
	}
	c := AuditCommand{ID: ev.ID, Started: ev.TS, Output: withoutNote(p.Output), ExitCode: p.Exit, Result: "ok"}
	if p.Started > 0 && p.MS != nil && *p.MS >= 0 {
		c.Started, c.MS = p.Started, p.MS
		if c.Started+*p.MS > ev.TS+maxNetSkew { // (a machine whose clock runs ahead)
			c.Started = ev.TS - *p.MS
		}
	}
	c.Command, c.Cwd, c.Cut = shellInput(p.Input)
	if c.Command == "" || c.Cut && len(p.Title) > len(c.Command) { // (the title is the command whole)
		c.Command, c.Cut = p.Title, false
	}
	c.Command, c.Cwd = maskString(c.Command, vals), maskString(c.Cwd, vals)
	switch {
	case p.TimedOut:
		c.Result = "timed_out"
	case p.Stopped:
		c.Result = "stopped"
	case p.Exit != nil && *p.Exit != 0, p.Exit == nil && p.Status == "failed":
		c.Result = "failed"
	}
	return c, true
}

// shellInput reads a shell call's recorded input: JSON, perhaps cut (cutMark).
func shellInput(in string) (command, cwd string, cut bool) {
	var v struct{ Command, Workdir, Cwd string }
	if json.Unmarshal([]byte(in), &v) == nil {
		return v.Command, cmp.Or(v.Workdir, v.Cwd), false
	}
	if at := cutMark.FindAllStringIndex(in, -1); len(at) > 0 {
		in = in[:at[len(at)-1][0]]
	}
	dec := json.NewDecoder(strings.NewReader(in))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return "", "", true
	}
	for {
		k, err := dec.Token()
		if err != nil {
			return command, cwd, true
		}
		from := dec.InputOffset()
		var val any
		if dec.Decode(&val) != nil {
			if k == "command" {
				command = startOfString(in[from:])
			}
			return command, cwd, true
		}
		s, _ := val.(string)
		switch k {
		case "command":
			command = s
		case "workdir", "cwd":
			cwd = s
		}
	}
}

// startOfString decodes a JSON string (after its colon) that breaks off.
func startOfString(in string) string {
	_, in, ok := strings.Cut(in, `"`)
	if !ok {
		return ""
	}
	for drop := 0; drop <= min(12, len(in)); drop++ { // (an escape, or a pair of them, cut in the middle)
		var s string
		if json.Unmarshal([]byte(`"`+in[:len(in)-drop]+`"`), &s) == nil {
			return s
		}
	}
	return ""
}

func (q *AuditQuery) keepsCommand(c *AuditCommand) bool {
	return (!q.Failed || c.Result != "ok") && (q.Text == "" || strings.Contains(strings.ToLower(c.Command), q.Text))
}

// AuditCommands is a page of the commands a chat's agent ran.
func (e *Engine) AuditCommands(threadID string, q AuditQuery) (*AuditCommands, error) {
	t, err := e.st.Thread(threadID)
	if err != nil {
		return nil, err
	}
	vals := e.secretValues(t.ProjectID)
	q.norm()
	out := &AuditCommands{Commands: []AuditCommand{}}
	days := map[string]int{}
	err = e.st.ShellCalls(threadID, q.Before, func(ev store.Event) bool {
		c, ok := shellCall(ev, vals)
		if !ok || !q.keepsCommand(&c) {
			return true
		}
		if len(out.Commands) < q.Limit {
			out.Commands = append(out.Commands, c)
		} else if out.More = true; q.Before > 0 {
			return false
		}
		if q.Before > 0 {
			return true
		}
		out.Total++
		if out.First == 0 || c.Started < out.First {
			out.First = c.Started
		}
		out.Last = max(out.Last, c.Started)
		days[q.day(c.Started)]++
		return true
	})
	if err != nil {
		return nil, err
	}
	for d, n := range days {
		out.Days = append(out.Days, AuditDay{Day: d, Commands: n})
	}
	sortDays(out.Days)
	return out, nil
}

func sortDays(ds []AuditDay) {
	slices.SortFunc(ds, func(a, b AuditDay) int { return strings.Compare(b.Day, a.Day) })
}

// ---------- network ----------

func stretchOf(l *store.NetLine) AuditStretch {
	return AuditStretch{First: l.TS, Last: l.Last, Connections: l.N, Sent: l.Up, Received: l.Down, Outcome: l.Outcome, Reason: l.Reason, Why: netWhy[l.Reason]}
}

// auditHosts groups a chat's stretches (the latest first) by place, host and port.
func auditHosts(lines []store.NetLine) []AuditHost {
	type key struct {
		via, host string
		port      int
	}
	at := map[key]int{}
	var out []AuditHost
	passed := map[key]bool{}
	for i := range lines {
		l := &lines[i]
		k := key{l.Via, l.Host, l.Port}
		j, ok := at[k]
		if !ok {
			j = len(out)
			at[k] = j
			out = append(out, AuditHost{Host: l.Host, Port: l.Port, Via: l.Via, First: l.TS, Last: l.Last})
		}
		h := &out[j]
		h.First, h.Last = min(h.First, l.TS), max(h.Last, l.Last)
		h.Connections += l.N
		h.Sent += l.Up
		h.Received += l.Down
		h.Count++
		if len(h.Stretches) < auditStretches {
			h.Stretches = append(h.Stretches, stretchOf(l))
		}
		switch {
		case l.Outcome != netOK:
			h.Failed += l.N
			if h.Reason == "" {
				h.Outcome, h.Reason, h.Why = l.Outcome, l.Reason, netWhy[l.Reason]
			}
		case l.N > 0:
			passed[k] = true
		}
	}
	for i := range out {
		h := &out[i]
		ok := passed[key{h.Via, h.Host, h.Port}]
		switch {
		case h.Failed == 0:
			h.Outcome = netOK
			if h.Connections == 0 {
				h.Why = "served from the machine's image cache"
			}
		case ok:
			h.Outcome = "mixed"
		}
	}
	for i := range lines { // (the time open; for a host nothing got through to, the time waited)
		l := &lines[i]
		k := key{l.Via, l.Host, l.Port}
		if l.N > 0 && (l.Outcome == netOK || l.Outcome == netFailed && !passed[k]) {
			out[at[k]].OpenMS += l.Last - l.TS
		}
	}
	return out
}

func (q *AuditQuery) keepsHost(h *AuditHost) bool {
	return (!q.Failed || h.Failed > 0) && (q.Text == "" || strings.Contains(h.Host, q.Text))
}

// AuditNetwork is a page of the hosts a chat reached.
func (e *Engine) AuditNetwork(threadID string, q AuditQuery) (*AuditNetwork, error) {
	t, err := e.st.Thread(threadID)
	if err != nil {
		return nil, err
	}
	q.norm()
	out := &AuditNetwork{Hosts: []AuditHost{}}
	if isConsult(t) {
		if host, err := e.hostOf(t); err == nil && host.ID != t.ID {
			out.LoggedWith, out.LoggedWithTitle = host.ID, host.Title
		}
	}
	e.flushNetChat(threadID)
	lines, err := e.st.NetLog(threadID)
	if err != nil {
		return nil, err
	}
	days := map[string]*AuditDay{}
	for _, h := range auditHosts(lines) {
		if !q.keepsHost(&h) {
			continue
		}
		if out.Total >= q.Offset && len(out.Hosts) < q.Limit {
			out.Hosts = append(out.Hosts, h)
		}
		out.Total++
		out.Connections += h.Connections
		out.Sent += h.Sent
		out.Received += h.Received
		d := q.day(h.Last)
		if days[d] == nil {
			days[d] = &AuditDay{Day: d}
		}
		days[d].Hosts++
		days[d].Connections += h.Connections
	}
	out.More = q.Offset+len(out.Hosts) < out.Total
	for _, d := range days {
		out.Days = append(out.Days, *d)
	}
	sortDays(out.Days)
	return out, nil
}

// ---------- JSON Lines ----------

var errAuditFull = errors.New("full")

// auditMore is the last line of JSON Lines that stop at maxBytes.
const auditMore = `{"more":true}` + "\n"

// AuditLines writes a chat's commands, or its stretches of connections, as JSON Lines, newest
// first: all the filters keep, up to maxBytes (0: no limit), whole lines only, auditMore after
// them when there was more.
func (e *Engine) AuditLines(w io.Writer, threadID string, network bool, q AuditQuery, maxBytes int64) error {
	t, err := e.st.Thread(threadID)
	if err != nil {
		return err
	}
	q.norm()
	size := int64(len(auditMore))
	write := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		if size += int64(len(b)) + 1; maxBytes > 0 && size > maxBytes {
			return errAuditFull
		}
		_, err = w.Write(append(b, '\n'))
		return err
	}
	if network {
		e.flushNetChat(threadID)
		var lines []store.NetLine
		if lines, err = e.st.NetLog(threadID); err != nil {
			return err
		}
		for i := range lines {
			l := &lines[i]
			if q.Failed && l.Outcome == netOK || q.Text != "" && !strings.Contains(l.Host, q.Text) {
				continue
			}
			if err = write(struct {
				Host string `json:"host"`
				Port int    `json:"port"`
				Via  string `json:"via"`
				AuditStretch
			}{l.Host, l.Port, l.Via, stretchOf(l)}); err != nil {
				break
			}
		}
	} else {
		vals := e.secretValues(t.ProjectID)
		serr := e.st.ShellCalls(threadID, 0, func(ev store.Event) bool {
			if c, ok := shellCall(ev, vals); ok && q.keepsCommand(&c) {
				err = write(c)
			}
			return err == nil
		})
		err = cmp.Or(err, serr)
	}
	if errors.Is(err, errAuditFull) {
		_, err = io.WriteString(w, auditMore)
	}
	return err
}
