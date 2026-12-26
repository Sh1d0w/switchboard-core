// Package jsonui is the --json view: the setup's events as NDJSON on stdout
// (docs/site/reference/setup-protocol.md), and answers as NDJSON on stdin. It never prompts: a need it can't answer from stdin
// fails naming its flag. What the desktop app reads.
package jsonui

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"sort"
	"strconv"
	"sync"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/internal/ui"
)

// Renderer writes events to Out and reads answers from In.
type Renderer struct {
	Out io.Writer
	In  io.Reader // nil: no answers (stdin closed)
	// Cancel stops the setup when Out can't be written to any more (whoever ran it is gone):
	// it ends as a cancelled setup does, and a machine --name made is removed again
	Cancel func()

	stream *Stream
}

// stdin's state: what arrived, and whether it ended.
type inbox struct {
	mu      sync.Mutex
	changed chan struct{} // closed and replaced on every change
	eof     bool
	secrets *secrets
	sudo    [][]byte
	signed  chan struct{}
}

type secrets struct {
	token   []byte
	server  string
	plainOK bool
}

func (b *inbox) notify() {
	close(b.changed)
	b.changed = make(chan struct{})
}

// Run writes every event as one line, until the stream ends.
func (r *Renderer) Run(ctx context.Context, events <-chan ui.Event, answers chan<- ui.Answer) error {
	box := &inbox{changed: make(chan struct{}), signed: make(chan struct{}, 4)}
	if r.In != nil {
		go r.read(box)
	} else {
		box.eof = true
	}
	send := func(a ui.Answer) {
		select {
		case answers <- a:
		case <-ctx.Done():
			ui.Zero(a.Secret)
		}
	}
	// a sign line on stdin: "sign it from this computer", whenever it comes
	go func() {
		defer ui.Recover()
		for {
			select {
			case <-box.signed:
				send(ui.Answer{ID: "sign", Value: "yes"})
			case <-ctx.Done():
				return
			}
		}
	}()
	var werr error
	for ev := range events {
		if werr == nil {
			if werr = r.write(ev); werr != nil && r.Cancel != nil {
				r.Cancel()
			}
		}
		if ev.Type == ui.EventNeed && ev.Need.ID != "sign" { // (sign: optional, see above)
			go func(p ui.Prompt) { defer ui.Recover(); send(answer(ctx, box, p)) }(*ev.Need)
		}
	}
	box.mu.Lock()
	if box.secrets != nil {
		ui.Zero(box.secrets.token)
	}
	for _, s := range box.sudo {
		ui.Zero(s)
	}
	box.mu.Unlock()
	return werr
}

// answer is a need's answer from stdin: sudo from a sudo line, the token and the server from
// the secrets line (waiting for them until stdin ends), sign from a sign line (optional: no
// answer needed), anything else none (pass its flag).
func answer(ctx context.Context, box *inbox, p ui.Prompt) ui.Answer {
	none := ui.Answer{ID: p.ID, None: true}
	switch p.ID {
	case "sudo", "token", "server":
	default:
		return none
	}
	for {
		box.mu.Lock()
		ch := box.changed
		switch {
		case p.ID == "sudo" && len(box.sudo) > 0:
			pw := box.sudo[0]
			box.sudo = box.sudo[1:]
			box.mu.Unlock()
			return ui.Answer{ID: p.ID, Secret: pw}
		case p.ID == "token" && box.secrets != nil && len(box.secrets.token) > 0:
			t := box.secrets.token
			box.secrets.token = nil
			box.mu.Unlock()
			return ui.Answer{ID: p.ID, Secret: t}
		case p.ID == "server" && box.secrets != nil && box.secrets.server != "":
			s, plain := box.secrets.server, box.secrets.plainOK
			box.mu.Unlock()
			return ui.Answer{ID: p.ID, Value: s, PlainOK: plain}
		case box.eof || (p.ID != "sudo" && box.secrets != nil):
			box.mu.Unlock()
			return none
		}
		box.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return none
		}
	}
}

// MaxLine is the longest stdin line taken (a longer one is skipped, its bytes overwritten).
const MaxLine = 64 << 10

// read takes stdin's lines in: {"type":"secrets",…}, {"type":"sudo","password":…},
// {"type":"sign"}. Unknown types are ignored. Secrets are decoded straight into bytes (never a
// Go string), and the line they came in is overwritten (in the reader's own buffer: no copy).
func (r *Renderer) read(box *inbox) {
	defer ui.Recover()
	br := bufio.NewReaderSize(r.In, MaxLine)
	for {
		line, err := br.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) { // too long: skipped to its end
			for errors.Is(err, bufio.ErrBufferFull) {
				ui.Zero(line)
				line, err = br.ReadSlice('\n')
			}
			ui.Zero(line)
			line = nil
		}
		if len(bytes.TrimSpace(line)) > 0 {
			r.take(box, line)
		}
		ui.Zero(line)
		if err != nil {
			box.mu.Lock()
			box.eof = true
			box.notify()
			box.mu.Unlock()
			return
		}
	}
}

func (r *Renderer) take(box *inbox, line []byte) {
	var head struct {
		Type     string          `json:"type"`
		Password json.RawMessage `json:"password"`
		Token    json.RawMessage `json:"machine_token"`
		Server   string          `json:"server_url"`
		PlainOK  bool            `json:"plain_ok"`
	}
	if json.Unmarshal(line, &head) != nil {
		return
	}
	box.mu.Lock()
	defer box.mu.Unlock()
	defer box.notify()
	switch head.Type {
	case "sudo":
		pw, ok := unquote(head.Password)
		ui.Zero(head.Password)
		if ok {
			box.sudo = append(box.sudo, pw)
		}
	case "secrets":
		tok, _ := unquote(head.Token)
		ui.Zero(head.Token)
		box.secrets = &secrets{token: tok, server: head.Server, plainOK: head.PlainOK}
	case "sign":
		select {
		case box.signed <- struct{}{}:
		default:
		}
	}
}

// unquote decodes a JSON string into bytes.
func unquote(raw []byte) ([]byte, bool) {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return nil, false
	}
	s := raw[1 : len(raw)-1]
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != '\\' {
			out = append(out, c)
			continue
		}
		i++
		if i >= len(s) {
			return nil, false
		}
		switch s[i] {
		case '"', '\\', '/':
			out = append(out, s[i])
		case 'b':
			out = append(out, '\b')
		case 'f':
			out = append(out, '\f')
		case 'n':
			out = append(out, '\n')
		case 'r':
			out = append(out, '\r')
		case 't':
			out = append(out, '\t')
		case 'u':
			if i+4 >= len(s) {
				return nil, false
			}
			n, err := strconv.ParseUint(string(s[i+1:i+5]), 16, 32)
			if err != nil {
				return nil, false
			}
			i += 4
			r := rune(n)
			if r >= 0xD800 && r < 0xDC00 && i+6 < len(s) && s[i+1] == '\\' && s[i+2] == 'u' { // a surrogate pair
				if lo, err := strconv.ParseUint(string(s[i+3:i+7]), 16, 32); err == nil && lo >= 0xDC00 && lo < 0xE000 {
					r = (r-0xD800)<<10 + (rune(lo) - 0xDC00) + 0x10000
					i += 6
				}
			}
			out = utf8.AppendRune(out, r)
		default:
			return nil, false
		}
	}
	return out, true
}

// ---- the lines ----

// Stream writes events as NDJSON lines, one whole line per Write, from any number of
// goroutines: the one writer of the --json protocol. The setup's Renderer writes through it,
// and so do the other --json commands (release fetch, server update), which have no engine:
// they say hello, report progress and end with a result and done, or an error.
type Stream struct {
	mu  sync.Mutex
	out io.Writer
}

// NewStream writes to out.
func NewStream(out io.Writer) *Stream { return &Stream{out: out} }

// Event writes {"type":typ, k: v, …} with the fields in the order given (name, value, name,
// value…; stable for goldens and diffs). A value that can't be encoded is written as null.
// Nothing is HTML-escaped (a URL's & stays &).
func (s *Stream) Event(typ string, kvs ...any) error {
	f := make([]kv, 0, len(kvs)/2)
	for i := 0; i+1 < len(kvs); i += 2 {
		k, _ := kvs[i].(string)
		f = append(f, kv{k, kvs[i+1]})
	}
	return s.line(typ, f...)
}

// Hello is the first line of every stream.
func (s *Stream) Hello(schema int, version, command string) error {
	return s.line("hello", kv{"schema", schema}, kv{"swbctl", version}, kv{"command", command})
}

// Progress reports bytes of id (download, upload).
func (s *Stream) Progress(id string, done, total int64) error {
	return s.line("progress", kv{"id", id}, kv{"done", done}, kv{"total", total})
}

// Fail is the error line that ends a stream that didn't finish: the message and the exit code.
func (s *Stream) Fail(message string, code int) error {
	return s.line("error", kv{"message", message}, kv{"code", code})
}

type kv struct {
	k string
	v any
}

// line writes {"type":…, k: v, …} with keys in the order given (stable goldens).
func (s *Stream) line(typ string, fields ...kv) error {
	var b bytes.Buffer
	b.WriteString(`{"type":`)
	t, _ := marshal(typ)
	b.Write(t)
	for _, f := range fields {
		k, _ := marshal(f.k)
		v, err := marshal(f.v)
		if err != nil {
			v = []byte("null")
		}
		b.WriteByte(',')
		b.Write(k)
		b.WriteByte(':')
		b.Write(v)
	}
	b.WriteString("}\n")
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.out.Write(b.Bytes())
	return err
}

func marshal(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(b.Bytes(), "\n"), nil
}

type planStep struct {
	ID      string `json:"id"`
	Title   string `json:"title,omitempty"`
	Network string `json:"network,omitempty"`
}

type option struct {
	Value string `json:"value"`
	Label string `json:"label"`
	Help  string `json:"help,omitempty"`
}

type nextStep struct {
	Title   string `json:"title"`
	Command string `json:"command,omitempty"`
}

func (r *Renderer) write(ev ui.Event) error {
	if r.stream == nil {
		r.stream = NewStream(r.Out)
	}
	w := r.stream
	switch ev.Type {
	case ui.EventHello:
		h := ev.Hello
		return w.Hello(h.Schema, h.Version, h.Command)
	case ui.EventPlan:
		steps := make([]planStep, len(ev.Plan))
		for i, s := range ev.Plan {
			steps[i] = planStep{s.ID, s.Title, s.Network}
		}
		return w.line("plan", kv{"steps", steps})
	case ui.EventStep:
		s := ev.Step
		f := []kv{{"id", s.ID}, {"state", s.State}, {"text", s.Text}}
		if len(s.Warnings) > 0 {
			f = append(f, kv{"warnings", s.Warnings})
		}
		return w.line("step", f...)
	case ui.EventNeed:
		p := ev.Need
		f := []kv{{"what", p.ID}, {"flag", p.Flag}, {"kind", p.Kind.String()}, {"title", p.Title}}
		if p.Help != "" {
			f = append(f, kv{"help", p.Help})
		}
		if len(p.Options) > 0 {
			opts := make([]option, len(p.Options))
			for i, o := range p.Options {
				opts[i] = option{o.Value, o.Label, o.Help}
			}
			f = append(f, kv{"options", opts})
		}
		if p.Default != "" {
			f = append(f, kv{"default", p.Default})
		}
		if p.Optional {
			f = append(f, kv{"optional", true})
		}
		return w.line("need", f...)
	case ui.EventAuth:
		return w.line("auth", kv{"url", ev.Auth.URL})
	case ui.EventSign:
		s := ev.Sign
		return w.line("sign", kv{"nodekey", s.NodeKey}, kv{"tlpub", s.TLPub}, kv{"peer", s.Peer},
			kv{"can_sign_here", s.CanSignHere}, kv{"signing", s.Signing}, kv{"error", s.Error})
	case ui.EventProgress:
		p := ev.Progress
		return w.Progress(p.ID, p.Done, p.Total)
	case ui.EventNotice:
		return w.line("notice", kv{"text", ev.Notice.Text})
	case ui.EventResult:
		var f []kv
		keys := make([]string, 0, len(ev.Result.Values))
		for k := range ev.Result.Values {
			if k != "type" && k != "next" {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			f = append(f, kv{k, ev.Result.Values[k]})
		}
		if len(ev.Result.Next) > 0 {
			n := make([]nextStep, len(ev.Result.Next))
			for i, s := range ev.Result.Next {
				n[i] = nextStep{s.Title, s.Command}
			}
			f = append(f, kv{"next", n})
		}
		return w.line("result", f...)
	case ui.EventDone:
		return w.line("done")
	case ui.EventError:
		e := ev.Err
		f := []kv{{"message", e.Message}}
		if e.Step != "" {
			f = append(f, kv{"step", e.Step})
		}
		if e.Resumable {
			f = append(f, kv{"resumable", true}, kv{"command", e.Command})
		}
		f = append(f, kv{"code", e.Code})
		return w.line("error", f...)
	}
	return errors.New("jsonui: unknown event " + ev.Type)
}
