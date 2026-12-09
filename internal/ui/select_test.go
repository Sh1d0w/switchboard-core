package ui

import (
	"fmt"
	"testing"
)

// ChooseView's table (docs/site/reference/swbctl.md, "Setting up"), every combination.
func TestChooseViewMatrix(t *testing.T) {
	n := 0
	for _, tty := range []bool{true, false} {
		for _, flags := range []string{"", "json", "no-input", "yes", "plain"} {
			for _, env := range []string{"", "CI", "TERM=dumb", "NO_COLOR", "SWBCTL_ACCESSIBLE"} {
				for _, size := range [][2]int{{80, 24}, {39, 24}, {80, 9}, {0, 0}} {
					c := Conditions{StdinTTY: tty, StdoutTTY: tty, Width: size[0], Height: size[1],
						JSON: flags == "json", NoInput: flags == "no-input", Yes: flags == "yes", Plain: flags == "plain",
						Getenv: func(k string) string {
							switch {
							case env == "CI" && k == "CI":
								return "true"
							case env == "TERM=dumb" && k == "TERM":
								return "dumb"
							case env == "NO_COLOR" && k == "NO_COLOR":
								return "1"
							case env == "SWBCTL_ACCESSIBLE" && k == "SWBCTL_ACCESSIBLE":
								return "1"
							}
							return ""
						}}
					var want View
					small := size[0] > 0 && (size[0] < 40 || size[1] < 10)
					switch {
					case flags == "json":
						want = ViewJSON
					case !tty || flags == "no-input" || flags == "yes" || env == "CI" || env == "TERM=dumb":
						want = ViewPlain
					case env == "SWBCTL_ACCESSIBLE" || flags == "plain" || small:
						want = ViewPlainPrompts
					default:
						want = ViewTUI
					}
					if got := ChooseView(c); got != want {
						t.Errorf("tty=%v flags=%q env=%q size=%v: %s, want %s", tty, flags, env, size, got, want)
					}
					n++
				}
			}
		}
	}
	// one stdin or stdout alone not a terminal is enough for plain
	if v := ChooseView(Conditions{StdinTTY: true, StdoutTTY: false}); v != ViewPlain {
		t.Errorf("stdout piped: %s", v)
	}
	if v := ChooseView(Conditions{StdinTTY: false, StdoutTTY: true}); v != ViewPlain {
		t.Errorf("stdin piped: %s", v)
	}
	if !NoColor(false, func(k string) string { return map[string]string{"NO_COLOR": "x"}[k] }) || !NoColor(true, nil) || NoColor(false, nil) {
		t.Error("NoColor")
	}
	_ = fmt.Sprint(n)
}

func TestPromptNeedsAFlag(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("a prompt without a flag was made")
		}
	}()
	NewPrompt("network", " ", KindSelect, "?")
}

func TestCode(t *testing.T) {
	if Code(nil) != 0 || Code(Exit(10, nil)) != 10 || Code(ErrInterrupted) != 130 || Code(fmt.Errorf("x")) != 1 {
		t.Fatal("codes")
	}
}
