package glimmer

import (
	"errors"
	"fmt"
	"html"
	"regexp"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/trajectory"
)

var (
	reMessage   = regexp.MustCompile(`(?s)^<\|start\|>([^|]*?)<\|message\|>(.*?)(<\|eom\|>|<\|eot\|>)`)
	reCall      = regexp.MustCompile(`(?s)^<atem:function_calls>\n<atem:invoke name="([^"]*)">\n(.*)</atem:invoke>\n</atem:function_calls>$`)
	reParameter = regexp.MustCompile(`(?s)^<atem:parameter name="([^"]*)">(.*?)</atem:parameter>\n`)
)

// written is one message the model writes, as read back from the text.
type written struct{ to, body, end string }

// Check reads a rendered row back, as an engine would, and compares it with the trajectory: every
// call, reasoning and answer is there, whole, in order and trained on, and nothing else is.
func Check(t *trajectory.Trajectory, r *Rendered) error {
	trained := make([]bool, len([]rune(r.Text)))
	for _, s := range r.Spans {
		if s[0] < 0 || s[1] > len(trained) || s[0] >= s[1] {
			return fmt.Errorf("span %v is outside the text", s)
		}
		for i := s[0]; i < s[1]; i++ {
			trained[i] = true
		}
	}
	const bos = "<|begin_of_text|>"
	rest, ok := strings.CutPrefix(r.Text, bos)
	if !ok {
		return errors.New("the text doesn't begin with its first token")
	}
	at := len([]rune(bos))
	for i := range at {
		if trained[i] {
			return errors.New("the first token is trained on")
		}
	}
	var got []written
	for rest != "" {
		m := reMessage.FindStringSubmatch(rest)
		if m == nil {
			return fmt.Errorf("no message at character %d", at)
		}
		to, own := strings.CutPrefix(m[1], "assistant to=")
		n := len([]rune(m[0]))
		for i := at; i < at+n; i++ {
			if trained[i] != own {
				return fmt.Errorf("the loss mask is wrong at character %d, in a message of %s", i, m[1])
			}
		}
		if own {
			got = append(got, written{to, m[2], m[3]})
		}
		at, rest = at+n, rest[len(m[0]):]
	}

	msgs, _, _ := usable(t)
	next := func(to string) (written, error) {
		if len(got) == 0 {
			return written{}, fmt.Errorf("a message to %s is missing", to)
		}
		w := got[0]
		got = got[1:]
		if w.to != to {
			return w, fmt.Errorf("a message to %s where one to %s belongs", w.to, to)
		}
		return w, nil
	}
	text := func(to, want string) error {
		w, err := next(to)
		if err == nil && w.body != esc(want) {
			err = fmt.Errorf("the message to %s isn't the trajectory's", to)
		}
		if err == nil && (w.end == "<|eot|>") != (to == "user") {
			err = fmt.Errorf("the message to %s ends with %s", to, w.end)
		}
		return err
	}
	for _, m := range msgs {
		if m.Role != "assistant" {
			continue
		}
		if m.Reasoning != "" {
			if err := text("self", m.Reasoning); err != nil {
				return err
			}
		}
		if len(m.ToolCalls) == 0 {
			if err := text("user", m.Content); err != nil {
				return err
			}
			continue
		}
		if m.Content != "" {
			if err := text("commentary", m.Content); err != nil {
				return err
			}
		}
		for _, c := range m.ToolCalls {
			w, err := next(escHeader(c.Name))
			if err == nil {
				err = checkCall(c, w.body)
			}
			if err != nil {
				return fmt.Errorf("call %s: %w", c.ID, err)
			}
		}
	}
	if len(got) > 0 {
		return fmt.Errorf("a message to %s that the trajectory doesn't have", got[0].to)
	}
	return nil
}

func checkCall(c trajectory.ToolCall, body string) error {
	m := reCall.FindStringSubmatch(body)
	if m == nil {
		return errors.New("it doesn't read back as a call")
	}
	if html.UnescapeString(m[1]) != escHeader(c.Name) {
		return fmt.Errorf("it reads back as a call of %s", m[1])
	}
	args, err := trajectory.ParseObject(c.Arguments)
	if err != nil {
		return err
	}
	rest := m[2]
	for i, key := range args.Keys {
		p := reParameter.FindStringSubmatch(rest)
		if p == nil {
			return fmt.Errorf("argument %s is missing", key)
		}
		want, err := argument(args.Values[i])
		if err != nil {
			return err
		}
		if html.UnescapeString(p[1]) != escHeader(key) || p[2] != want {
			return fmt.Errorf("argument %s doesn't read back as it was", key)
		}
		rest = rest[len(p[0]):]
	}
	if rest != "" {
		return errors.New("it reads back with more arguments")
	}
	return nil
}
