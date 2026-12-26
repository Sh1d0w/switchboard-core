package jsonui

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"sort"

	"github.com/Sh1d0w/switchboard-core/internal/ui"
)

// Decode reads a stream this view wrote back into events: for replaying the protocol's golden
// transcripts through the other views (and, in the app, through its own reader). Unknown types
// are skipped, as every reader must.
func Decode(r io.Reader) ([]ui.Event, error) {
	var out []ui.Event
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for n := 1; sc.Scan(); n++ {
		ev, ok, err := decodeLine(sc.Bytes())
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", n, err)
		}
		if ok {
			out = append(out, ev)
		}
	}
	return out, sc.Err()
}

func decodeLine(b []byte) (ui.Event, bool, error) {
	var l struct {
		Type     string            `json:"type"`
		Schema   int               `json:"schema"`
		Swbctl   string            `json:"swbctl"`
		Command  string            `json:"command"`
		Steps    []planStep        `json:"steps"`
		ID       string            `json:"id"`
		State    string            `json:"state"`
		Text     string            `json:"text"`
		Warnings []string          `json:"warnings"`
		What     string            `json:"what"`
		Flag     string            `json:"flag"`
		Kind     string            `json:"kind"`
		Title    string            `json:"title"`
		Help     string            `json:"help"`
		Options  []option          `json:"options"`
		Default  string            `json:"default"`
		Optional bool              `json:"optional"`
		URL      string            `json:"url"`
		NodeKey  string            `json:"nodekey"`
		TLPub    string            `json:"tlpub"`
		Peer     string            `json:"peer"`
		CanSign  bool              `json:"can_sign_here"`
		Signing  bool              `json:"signing"`
		Error    string            `json:"error"`
		Done     int64             `json:"done"`
		Total    int64             `json:"total"`
		Next     []nextStep        `json:"next"`
		Message  string            `json:"message"`
		Step     string            `json:"step"`
		Resume   bool              `json:"resumable"`
		Code     int               `json:"code"`
		Extra    map[string]any    `json:"-"`
		Values   map[string]string `json:"-"`
	}
	if err := json.Unmarshal(b, &l); err != nil {
		return ui.Event{}, false, err
	}
	ev := ui.Event{Type: l.Type}
	switch l.Type {
	case ui.EventHello:
		ev.Hello = &ui.Hello{Schema: l.Schema, Version: l.Swbctl, Command: l.Command}
	case ui.EventPlan:
		for _, s := range l.Steps {
			ev.Plan = append(ev.Plan, ui.PlanStep{ID: s.ID, Title: s.Title, Network: s.Network})
		}
	case ui.EventStep:
		ev.Step = &ui.Step{ID: l.ID, State: l.State, Text: l.Text, Warnings: l.Warnings}
	case ui.EventNeed:
		kinds := map[string]ui.PromptKind{"select": ui.KindSelect, "text": ui.KindText, "secret": ui.KindSecret, "confirm": ui.KindConfirm}
		p := ui.Prompt{ID: l.What, Flag: l.Flag, Kind: kinds[l.Kind], Title: l.Title, Help: l.Help, Default: l.Default, Optional: l.Optional}
		for _, o := range l.Options {
			p.Options = append(p.Options, ui.Option{Value: o.Value, Label: o.Label, Help: o.Help})
		}
		ev.Need = &p
	case ui.EventAuth:
		ev.Auth = &ui.Auth{URL: l.URL}
	case ui.EventSign:
		ev.Sign = &ui.Sign{NodeKey: l.NodeKey, TLPub: l.TLPub, Peer: l.Peer, CanSignHere: l.CanSign, Signing: l.Signing, Error: l.Error}
	case ui.EventProgress:
		ev.Progress = &ui.Progress{ID: l.ID, Done: l.Done, Total: l.Total}
	case ui.EventNotice:
		ev.Notice = &ui.Notice{Text: l.Text}
	case ui.EventResult:
		var all map[string]any
		_ = json.Unmarshal(b, &all)
		vals := map[string]string{}
		keys := make([]string, 0, len(all))
		for k := range all {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if s, ok := all[k].(string); ok && k != "type" {
				vals[k] = s
			}
		}
		r := &ui.Result{Values: vals}
		for _, n := range l.Next {
			r.Next = append(r.Next, ui.NextStep{Title: n.Title, Command: n.Command})
		}
		ev.Result = r
	case ui.EventDone:
	case ui.EventError:
		ev.Err = &ui.Failure{Message: l.Message, Step: l.Step, Resumable: l.Resume, Command: l.Command, Code: l.Code}
	default:
		return ui.Event{}, false, nil
	}
	return ev, true, nil
}
