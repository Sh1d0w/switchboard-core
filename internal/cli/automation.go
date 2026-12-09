package cli

import (
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/tzname"
)

const automationUsage = `usage:
  swbctl automation list [project]
  swbctl automation add <project> --name N (--cron "0 9 * * 1-5" | --once "2026-12-01 09:00") [options] "instructions"
  swbctl automation set <id> [--name N] [--cron C | --once T] [--task "instructions"] [options]
  swbctl automation pause|resume|run|rm <id>
  swbctl automation runs <id>
  swbctl automation preview (--cron C | --once T) [--tz Z]
options: --tz Europe/Berlin  --repo NAME (repeat; default all)  --model ID  --mode agent|chat
         --notify never|attention|always  --after archive|keep  --allow-push  --allow-pr  --paused (add)
         --allow-mcp-ask  (its runs may use connected tools set to Ask without asking, while running)`

// automationFlags are the flags add and set share; set sends only the ones given.
type automationFlags struct {
	fs                                                     *flag.FlagSet
	name, cron, once, tz, model, mode, notify, after, task *string
	repos                                                  multi
	push, pr, paused, mcpAsk                               *bool
}

func newAutomationFlags(name string) *automationFlags {
	f := &automationFlags{fs: flag.NewFlagSet(name, flag.ContinueOnError)}
	f.name = f.fs.String("name", "", "name")
	f.cron = f.fs.String("cron", "", "minute hour day month weekday, in its time zone")
	f.once = f.fs.String("once", "", "a one-off: \"YYYY-MM-DD HH:MM\" in its time zone")
	f.tz = f.fs.String("tz", "", "IANA time zone (default this computer's)")
	f.model = f.fs.String("model", "", "model id (default the project's)")
	f.mode = f.fs.String("mode", "", "agent (default: an agent under the project's main chat) or chat (its own)")
	f.notify = f.fs.String("notify", "", "never, attention (default) or always")
	f.after = f.fs.String("after", "", "archive (default) or keep")
	f.task = f.fs.String("task", "", "instructions (set)")
	f.fs.Var(&f.repos, "repo", "a repository it checks out (repeat; default all)")
	f.push = f.fs.Bool("allow-push", false, "its runs may push their own branch")
	f.pr = f.fs.Bool("allow-pr", false, "its runs may push and open a pull request")
	f.paused = f.fs.Bool("paused", false, "add it switched off")
	f.mcpAsk = f.fs.Bool("allow-mcp-ask", false, "its runs may use connected tools set to Ask without asking (only while running)")
	return f
}

// given says whether the flag was on the command line.
func (f *automationFlags) given(name string) bool {
	on := false
	f.fs.Visit(func(fl *flag.Flag) { on = on || fl.Name == name })
	return on
}

// body is the request: every given flag (all of them for add).
func (f *automationFlags) body(all bool) (map[string]any, error) {
	given := map[string]bool{}
	f.fs.Visit(func(fl *flag.Flag) { given[fl.Name] = true })
	b := map[string]any{}
	for k, v := range map[string]*string{"name": f.name, "tz": f.tz, "model": f.model, "mode": f.mode, "notify": f.notify, "after": f.after, "task": f.task} {
		if all || given[k] {
			b[k] = *v
		}
	}
	tz := *f.tz
	if all && tz == "" {
		tz = localZone()
		b["tz"] = tz
	}
	if given["cron"] {
		b["cron"], b["once_at"] = *f.cron, 0
	}
	if given["once"] {
		at, err := onceAt(*f.once, tz)
		if err != nil {
			return nil, err
		}
		b["once_at"], b["cron"] = at, ""
	}
	if all || given["repo"] {
		b["repos"] = append([]string{}, f.repos...)
	}
	if all || given["allow-push"] {
		b["allow_push"] = *f.push
	}
	if all || given["allow-pr"] {
		b["allow_pr"] = *f.pr
	}
	if all || given["allow-mcp-ask"] {
		b["allow_mcp_ask"] = *f.mcpAsk
	}
	if all {
		b["enabled"] = !*f.paused
	}
	return b, nil
}

// localZone is this computer's IANA zone, or "" (the server's) when it can't tell.
func localZone() string { return tzname.Local() }

func onceAt(s, tz string) (int64, error) {
	loc := time.Local
	if tz != "" {
		l, err := time.LoadLocation(tz)
		if err != nil {
			return 0, fmt.Errorf("unknown time zone %q", tz)
		}
		loc = l
	}
	for _, f := range []string{"2006-01-02 15:04", "2006-01-02T15:04"} {
		if t, err := time.ParseInLocation(f, s, loc); err == nil {
			return t.UnixMilli(), nil
		}
	}
	return 0, fmt.Errorf("--once %q: write it as \"YYYY-MM-DD HH:MM\"", s)
}

func automationCmd(args []string) error {
	if err := flaglessSub("automation", &args, "list", "pause", "resume", "rm", "run", "runs"); err != nil {
		return err
	}
	usage := usagef("%s", automationUsage)
	if len(args) == 0 {
		return usage
	}
	switch args[0] {
	case "list":
		path := "/automations"
		if len(args) > 1 {
			path += "?project=" + args[1]
		}
		var out struct {
			Automations []map[string]any `json:"automations"`
			ServerTZ    string           `json:"server_tz"`
		}
		if err := call("GET", path, nil, &out); err != nil {
			return err
		}
		if len(out.Automations) == 0 {
			fmt.Fprintln(cmdOut, "no automations")
		}
		for _, x := range out.Automations {
			state := "on"
			if x["enabled"] != true {
				state = "paused"
			}
			next := ""
			if ns, _ := x["next"].([]any); len(ns) > 0 {
				ms, _ := ns[0].(float64)
				next = "next " + time.UnixMilli(int64(ms)).Format("Mon 2 Jan 15:04")
			}
			fmt.Fprintf(cmdOut, "%-14v %-6s %-28v %s  %s\n", x["id"], state, x["name"], x["describe"], next)
			if last, _ := x["last"].(map[string]any); last != nil {
				started, _ := last["started"].(float64)
				line := fmt.Sprintf("last run %v %s", last["status"], time.UnixMilli(int64(started)).Format("2 Jan 15:04"))
				if e, _ := last["error"].(string); e != "" {
					line += ": " + e
				}
				fmt.Fprintf(cmdOut, "%22s%s\n", "", line)
			}
		}
		return nil
	case "add":
		f := newAutomationFlags("automation add")
		pos, err := parse(f.fs, args[1:])
		if err != nil {
			return err
		}
		if err := need(pos, 2, `automation add <project> --name N (--cron C | --once T) "instructions"`); err != nil {
			return err
		}
		if f.given("task") { // (it would be overwritten by the instructions after the project)
			return usagef(`automation add takes its instructions after the project, not --task`)
		}
		b, err := f.body(true)
		if err != nil {
			return err
		}
		b["project_id"], b["task"] = pos[0], strings.Join(pos[1:], " ")
		var x map[string]any
		if err := call("POST", "/automations", b, &x); err != nil {
			return err
		}
		fmt.Fprintf(cmdOut, "automation %v added: %v\n", x["id"], x["describe"])
		return nil
	case "set":
		f := newAutomationFlags("automation set")
		pos, err := parse(f.fs, args[1:])
		if err != nil {
			return err
		}
		if err := need(pos, 1, "automation set <id> [flags]"); err != nil {
			return err
		}
		if f.given("paused") { // (add's: set would drop it)
			return usagef("--paused is for automation add; pause one with swbctl automation pause <id>")
		}
		b, err := f.body(false)
		if err != nil {
			return err
		}
		var x map[string]any
		if err := call("PATCH", "/automations/"+pos[0], b, &x); err != nil {
			return err
		}
		fmt.Fprintf(cmdOut, "automation %v: %v (revision %v)\n", x["id"], x["describe"], x["rev"])
		return nil
	case "preview":
		f := newAutomationFlags("automation preview")
		if _, err := parse(f.fs, args[1:]); err != nil {
			return err
		}
		b, err := f.body(false)
		if err != nil {
			return err
		}
		var out map[string]any
		if err := call("POST", "/automations/preview", b, &out); err != nil {
			return err
		}
		if e, _ := out["error"].(string); e != "" {
			return fmt.Errorf("%s", e)
		}
		fmt.Fprintln(cmdOut, out["describe"])
		for _, n := range out["next"].([]any) {
			fmt.Fprintln(cmdOut, "  "+time.UnixMilli(int64(n.(float64))).Format("Mon 2 Jan 2006 15:04 MST"))
		}
		return nil
	}
	if len(args) < 2 {
		return usage
	}
	id := args[1]
	switch args[0] {
	case "pause", "resume":
		return call("PATCH", "/automations/"+id, map[string]any{"enabled": args[0] == "resume"}, nil)
	case "rm":
		return call("DELETE", "/automations/"+id, nil, nil)
	case "run":
		var out struct {
			Thread map[string]any `json:"thread"`
		}
		if err := call("POST", "/automations/"+id+"/run", nil, &out); err != nil {
			return err
		}
		fmt.Fprintf(cmdOut, "started chat %v (%v)\n", out.Thread["id"], out.Thread["title"])
		return nil
	case "runs":
		var runs []map[string]any
		if err := call("GET", "/automations/"+id+"/runs?limit=50", nil, &runs); err != nil {
			return err
		}
		for _, r := range runs {
			started, _ := r["started"].(float64)
			line := fmt.Sprintf("%s  %-8v %-12v %v", time.UnixMilli(int64(started)).Format("2006-01-02 15:04"), r["trigger"], r["status"], r["thread_id"])
			if e, _ := r["error"].(string); e != "" {
				line += "  " + e
			}
			fmt.Fprintln(cmdOut, line)
		}
		return nil
	}
	return usage
}

func scheduleCmd(args []string) error {
	if err := flaglessSub("schedule", &args, "list", "run", "rm"); err != nil {
		return err
	}
	usage := usagef(`usage: swbctl schedule add <project> --name N --cron "0 3 * * *" "task" | list <project> | run <id> | rm <id>`)
	if len(args) < 2 {
		return usage
	}
	switch args[0] {
	case "add":
		fs := flag.NewFlagSet("schedule", flag.ContinueOnError)
		name := fs.String("name", "", "schedule name")
		cron := fs.String("cron", "", "minute hour day month weekday, e.g. \"0 3 * * *\"")
		pos, err := parse(fs, args[1:])
		if err != nil {
			return err
		}
		if err := need(pos, 2, `schedule add <project> --name N --cron "0 3 * * *" "task"`); err != nil {
			return err
		}
		var x map[string]any
		if err := call("POST", "/projects/"+pos[0]+"/schedules", map[string]any{"name": *name, "cron": *cron, "task": strings.Join(pos[1:], " "), "enabled": true}, &x); err != nil {
			return err
		}
		fmt.Fprintf(cmdOut, "schedule %v added\n", x["id"])
		return nil
	case "list":
		var xs []map[string]any
		if err := call("GET", "/projects/"+args[1]+"/schedules", nil, &xs); err != nil {
			return err
		}
		for _, x := range xs {
			next := "off"
			if ms, _ := x["next"].(float64); ms > 0 {
				next = "next " + time.UnixMilli(int64(ms)).Format("2006-01-02 15:04")
			}
			fmt.Fprintf(cmdOut, "%-14v %-24v %-14v %s\n", x["id"], x["name"], x["cron"], next)
			if e, _ := x["last_error"].(string); e != "" {
				fmt.Fprintf(cmdOut, "%14s last run failed: %s\n", "", e)
			}
		}
		return nil
	case "run":
		var t map[string]any
		if err := call("POST", "/schedules/"+args[1]+"/run", nil, &t); err != nil {
			return err
		}
		fmt.Fprintf(cmdOut, "started agent %v\n", t["id"])
		return nil
	case "rm":
		return call("DELETE", "/schedules/"+args[1], nil, nil)
	}
	return usage
}
