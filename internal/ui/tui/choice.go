package tui

import (
	"strconv"

	"github.com/Sh1d0w/switchboard-core/internal/ui"
)

// choiceList is a select with one line of help under each choice (who can reach it…):
// ↑/↓ (or k/j) move, a number picks, enter chooses.
type choiceList struct {
	options []ui.Option
	cursor  int
}

func newChoice(options []ui.Option, def string) *choiceList {
	c := &choiceList{options: options}
	for i, o := range options {
		if o.Value == def {
			c.cursor = i
		}
	}
	return c
}

// key moves or chooses; ok when it chose.
func (c *choiceList) key(k string) (string, bool) {
	switch k {
	case "up", "k", "shift+tab":
		c.cursor = (c.cursor - 1 + len(c.options)) % len(c.options)
	case "down", "j", "tab":
		c.cursor = (c.cursor + 1) % len(c.options)
	case "home":
		c.cursor = 0
	case "end":
		c.cursor = len(c.options) - 1
	case "enter", "space":
		return c.options[c.cursor].Value, true
	default:
		if n, err := strconv.Atoi(k); err == nil && n >= 1 && n <= len(c.options) {
			c.cursor = n - 1
			return c.options[c.cursor].Value, true
		}
	}
	return "", false
}
