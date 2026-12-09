package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/ui"
)

// `swbctl` with no arguments on a terminal (docs/site/reference/swbctl.md, "swbctl alone"): with no server known here (no
// SB_ADDR, and nothing answering on 127.0.0.1:7777), the first-run wizard; otherwise the home
// menu, under a line about the server. Without a terminal it prints the usage, as it always has.

// homeWanted says whether `swbctl` alone gets the wizard or the menu: stdin and stdout are a
// terminal, and nothing (CI, TERM=dumb) asks for plain output.
func homeWanted(env *Env) bool {
	w, h := ui.TermSize(env.Stdout)
	v := ui.ChooseView(ui.Conditions{StdinTTY: ui.IsTerminal(env.Stdin), StdoutTTY: ui.IsTerminal(env.Stdout), Getenv: env.Getenv, Width: w, Height: h})
	return v == ui.ViewTUI || v == ui.ViewPlainPrompts
}

// homeHealth asks the server at SB_ADDR (or 127.0.0.1:7777) for its version, briefly (tests
// replace it, so none depends on what runs on this computer).
var homeHealth = func(ctx context.Context) (version string, up bool) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/health", nil)
	if err != nil {
		return "", false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	var h struct {
		Version string `json:"version"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&h) != nil {
		return "", false
	}
	return h.Version, true
}

// homeMachines counts the server's machines, and those online (ok false: it couldn't say).
var homeMachines = func() (online, total int, ok bool) {
	var ms []struct {
		Online bool `json:"online"`
	}
	if err := call("GET", "/machines", nil, &ms); err != nil {
		return 0, 0, false
	}
	for _, m := range ms {
		if m.Online {
			online++
		}
	}
	return online, len(ms), true
}

// homeAsk shows one question in the terminal's view and returns the chosen value ("" when
// nobody chose: Ctrl+C, or stdin ended). Tests replace it.
var homeAsk = func(ctx context.Context, env *Env, p ui.Prompt) string {
	w, h := ui.TermSize(env.Stdout)
	view := ui.ChooseView(ui.Conditions{StdinTTY: ui.IsTerminal(env.Stdin), StdoutTTY: ui.IsTerminal(env.Stdout), Getenv: env.Getenv, Width: w, Height: h})
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	r := setupView(env, view, ui.NoColor(false, env.Getenv), true, w, h, cancel)
	events := make(chan ui.Event, 1)
	answers := make(chan ui.Answer, 1)
	events <- ui.Event{Type: ui.EventNeed, Need: &p}
	got := make(chan string, 1)
	go func() {
		defer close(events) // (the stream ends: the view leaves)
		select {
		case a := <-answers:
			if a.None {
				got <- ""
				return
			}
			got <- a.Value
		case <-ctx.Done():
			got <- ""
		}
	}()
	if err := r.Run(ctx, events, answers); err != nil {
		cancel()
	}
	return <-got
}

func homeEntry(ctx context.Context, env *Env) error {
	version, up := homeHealth(ctx)
	if env.Getenv("SB_ADDR") == "" && !up { // nothing here yet: set it up
		return setupEntry(ctx, env, nil)
	}
	p := ui.NewPrompt(ui.PromptHome, "a command (swbctl help lists them)", ui.KindSelect, "Switchboard at "+base)
	if up {
		p.Help = "Running " + version
		if on, all, ok := homeMachines(); ok {
			p.Help += fmt.Sprintf(" · %d of %d machines online", on, all)
		}
	} else {
		p.Help = "It doesn't answer: is it running? (on its computer: systemctl --user status switchboard)"
	}
	p.Options = []ui.Option{
		{Value: "chats", Label: "Chats", Help: "Your projects; then swbctl chats <project-id> and swbctl log <chat-id>"},
		{Value: "server", Label: "Set up a server", Help: "On this computer, or on another over SSH"},
		{Value: "machine", Label: "Add a machine", Help: "Another computer that runs agents' chats for this server"},
		{Value: "update", Label: "Update the server", Help: "Put this swbctl's release on it, signed, and restart it"},
		{Value: "help", Label: "Help", Help: "Every command"},
	}
	p.Default = "chats"
	switch homeAsk(ctx, env, p) {
	case "chats":
		if err := projectCmd([]string{"list"}); err != nil {
			return err
		}
		fmt.Fprintln(env.Stdout, "\nswbctl chats <project-id> lists a project's chats, swbctl watch <project-id> follows it live.")
	case "server":
		return setupEntry(ctx, env, []string{"server"})
	case "machine":
		return setupEntry(ctx, env, []string{"machine"})
	case "update":
		return serverUpdate(ctx, env, nil)
	case "help":
		_, err := io.WriteString(env.Stdout, Usage())
		return err
	}
	return &ExitError{Code: ExitInterrupted} // (nothing chosen: Ctrl+C, or stdin ended)
}
