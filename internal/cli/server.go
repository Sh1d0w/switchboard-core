package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/daemon"
)

// serveEntry is `swbctl serve`: the control plane (internal/daemon).
func serveEntry(_ context.Context, _ *Env, args []string) error { return daemon.Serve(args) }

// networkEntry is `swbctl network` (how the server at SB_ADDR is reached, from its whoami) and
// `swbctl network check <flags>` (on the server's computer: would serve start with them).
func networkEntry(_ context.Context, env *Env, args []string) error {
	if len(args) > 0 && args[0] == "check" {
		return daemon.NetworkCheck(args[1:])
	}
	if len(args) > 0 {
		return usagef("usage: swbctl network | network check [serve's network flags]")
	}
	var w struct {
		URL     string         `json:"url"`
		Version string         `json:"version"`
		Network map[string]any `json:"network"`
	}
	if err := call("GET", "/whoami", nil, &w); err != nil {
		return err
	}
	fmt.Fprintf(env.Stdout, "server   %s (Switchboard %s)\n", w.URL, w.Version)
	fmt.Fprintf(env.Stdout, "network  %v\n", w.Network["kind"])
	if urls, ok := w.Network["urls"].([]any); ok {
		for _, u := range urls {
			fmt.Fprintf(env.Stdout, "address  %v\n", u)
		}
	}
	if ls, ok := w.Network["listeners"].([]any); ok {
		for _, l := range ls {
			m, _ := l.(map[string]any)
			var addrs []string
			if as, ok := m["addresses"].([]any); ok {
				for _, a := range as {
					addrs = append(addrs, fmt.Sprint(a))
				}
			}
			state := "up"
			if up, _ := m["up"].(bool); !up {
				state = "down"
				if e, _ := m["error"].(string); e != "" {
					state += ": " + e
				}
			}
			what := fmt.Sprint(m["kind"])
			if i, ok := m["interface"].(string); ok && i != "" {
				what = i
			}
			fmt.Fprintf(env.Stdout, "listens  %s %s (%s)\n", what, strings.Join(addrs, ", "), state)
		}
	}
	if on, _ := w.Network["machines"].(bool); !on {
		fmt.Fprintln(env.Stdout, "machines can't join on this address (it's this computer's own)")
	}
	return nil
}
