package cli

import (
	"context"
	"flag"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// auditCmd prints a chat's activity log: the commands its agent ran, or the hosts it reached.
func auditCmd(args []string) error {
	fs := flag.NewFlagSet("audit", flag.ContinueOnError)
	network := fs.Bool("network", false, "")
	failed := fs.Bool("failed", false, "")
	find := fs.String("find", "", "")
	asJSON := fs.Bool("json", false, "")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if err := need(pos, 1, "audit <chat-id> [--network] [--failed] [--find TEXT] [--json]"); err != nil {
		return err
	}
	q := url.Values{"limit": {"500"}}
	if *failed {
		q.Set("failed", "1")
	}
	if *find != "" {
		q.Set("q", *find)
	}
	path := "/threads/" + url.PathEscape(pos[0]) + "/audit/commands?"
	if *network {
		path = "/threads/" + url.PathEscape(pos[0]) + "/audit/network?"
	}
	if *asJSON {
		q.Set("format", "jsonl")
		b, err := callBytes(context.Background(), "GET", path+q.Encode(), nil)
		if err == nil {
			_, err = cmdOut.Write(b)
		}
		return err
	}
	if *network {
		return auditNetwork(path, q)
	}
	total := 0
	for {
		var p core.AuditCommands
		if err := call("GET", path+q.Encode(), nil, &p); err != nil {
			return err
		}
		if total += p.Total; total == 0 {
			fmt.Fprintln(cmdOut, "no commands")
			return nil
		}
		for _, c := range p.Commands {
			took := "-"
			if c.MS != nil {
				took = auditTook(*c.MS)
			}
			res := strings.ReplaceAll(c.Result, "_", " ")
			if c.ExitCode != nil && *c.ExitCode != 0 {
				res = fmt.Sprintf("exit %d", *c.ExitCode)
			}
			fmt.Fprintf(cmdOut, "%s  %8s  %-9s  %s\n", auditTime(c.Started), took, res, plainLines(c.Command))
		}
		if !p.More || len(p.Commands) == 0 {
			return nil
		}
		q.Set("before", fmt.Sprint(p.Commands[len(p.Commands)-1].ID))
	}
}

func auditNetwork(path string, q url.Values) error {
	for seen := 0; ; {
		var p core.AuditNetwork
		q.Set("offset", fmt.Sprint(seen))
		if err := call("GET", path+q.Encode(), nil, &p); err != nil {
			return err
		}
		if seen == 0 {
			if p.LoggedWith != "" {
				fmt.Fprintf(cmdOut, "a consult agent: its connections are logged with %s, whose container it works in\n", p.LoggedWith)
			}
			fmt.Fprintf(cmdOut, "%d host%s, %d connection%s, %s received, %s sent\n", p.Total, plural(p.Total), p.Connections, plural(int(p.Connections)), byteSize(p.Received), byteSize(p.Sent))
		}
		for _, h := range p.Hosts {
			name := "(more hosts)"
			if h.Host != "" {
				name = fmt.Sprintf("%s:%d", h.Host, h.Port)
			}
			out := h.Outcome
			if h.Failed > 0 {
				out = fmt.Sprintf("%s, %d of %d: %s", h.Outcome, h.Failed, h.Connections, h.Why)
			}
			fmt.Fprintf(cmdOut, "%s  %-9s  %-40s  %5d  %9s in  %9s out  %s\n", auditTime(h.Last), h.Via, plainLines(name), h.Connections, byteSize(h.Received), byteSize(h.Sent), out)
		}
		seen += len(p.Hosts)
		if !p.More || len(p.Hosts) == 0 {
			return nil
		}
	}
}

func auditTime(ms int64) string { return time.UnixMilli(ms).Format("2006-01-02 15:04:05") }

func auditTook(ms int64) string {
	d := time.Duration(ms) * time.Millisecond
	if d >= time.Minute {
		return d.Round(time.Second).String()
	}
	return fmt.Sprintf("%.1fs", d.Seconds())
}

// plainLines is agent-made text for a terminal: its later lines indented, control characters
// (escape sequences) dropped.
func plainLines(s string) string {
	s = strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && (r < 0x20 || r >= 0x7f && r < 0xa0) {
			return -1
		}
		return r
	}, s)
	return strings.ReplaceAll(s, "\n", "\n    ")
}
