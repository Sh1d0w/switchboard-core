// swbctl drives a local Switchboard from the terminal: providers, projects, chats,
// and a live view of agent activity. SB_ADDR is the server (default this computer's).
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
)

var base = envOr("SB_ADDR", "http://127.0.0.1:7777")

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

const usage = `swbctl — Switchboard from the terminal

  swbctl machine add <name> [--label L]... [--capacity N]   another computer to run chats on
  swbctl machine list | drain <id> | resume <id> | rm <id> [--now]  (drain pauses it; rm drains, then uninstalls it from the machine; --now doesn't wait)
  swbctl automation add <project> --name N (--cron "0 9 * * 1-5" | --once "2026-12-01 09:00") "instructions"
                     [--tz Z] [--repo R]... [--model ID] [--mode helper|chat] [--notify never|attention|always]
                     [--after archive|keep] [--allow-push] [--allow-pr] [--paused]   an agent on a timetable
  swbctl automation list [project] | set <id> [flags] | pause|resume|run|rm|runs <id>
  swbctl automation preview (--cron C | --once T) [--tz Z]       next runs of a timetable
  swbctl schedule add|list|run|rm …                   (older form of automation)
  swbctl provider add <name> <base-url> [--key KEY]   add an OpenAI-compatible endpoint
  swbctl provider add <name> --kind anthropic|openai|google|openrouter --key KEY   add a vendor's API
  swbctl provider enable <id> <model>...               the OpenRouter models to offer (others stay in its catalog)
  swbctl provider list | rm <id>
  swbctl advisor [set <model-id> | off]                the server's default advisor (projects may choose their own)
  swbctl models [--test <model-id>] [--resolve NAME]   list models / run the capability test / resolve a name
  swbctl project create <name> [project flags]
  swbctl project set <id> [project flags]             change only the settings you name
      project flags: [--repo name=url]... [--model ID] [--bootstrap-file F] [--start-hook-file F]
                     [--env K=V]... [--network open|restricted|none] [--allow host,*.host,@npm]
                     [--machine-label L]... [--fallback-model ID] [--advisor ID|off|default]
                     [--agent-model ID|""]
                     (--fallback-model: switch to it when the provider keeps rate limiting;
                      --agent-model: the model agents start on unless one is named; "" the
                      model of the chat that starts them;
                      --advisor: the model its agents and plain chats consult, none, or the server's)
  swbctl project list | show <id>
  swbctl project secret <id> <NAME> <value> [--scope chat|start|build]
  swbctl project build <id> [--force]
  swbctl project cache-clear <id>                     empty the project's shared package caches on this server (Go, npm, pip…)
  swbctl chat new <project-id> [--orchestrator] [--model ID] [--title T] [--wait] [--allow push,pr] [message]
  swbctl send <chat-id> <message> [--wait] [--allow push,pr] [--mention MODEL-ID]...
                                                     --wait: follow until it and its agents finish
                                                       (chat new: only with a message)
                                                     --allow: your message permits pushing (push),
                                                       opening a PR (pr), or both (push,pr)
                                                     --mention: @mention that model (repeatable): the
                                                       coordinator runs the work on it, any other chat
                                                       asks it as a consult agent; the server adds the @token
  swbctl chats <project-id>                           tree of chats and agents
  swbctl log <chat-id>                                transcript
  swbctl watch <project-id>                           live activity of the whole project
  swbctl stop <chat-id> [--tree]
  swbctl end-consult <chat-id>                        end a consult agent: everything of it freed, its
                                                       chat kept read only
  swbctl compact <chat-id>                            summarise the chat's context now (after its turn)
  swbctl clear <chat-id>                              clear the chat's context: its agent's next turn
                                                       starts afresh (the transcript stays)
  swbctl rm <chat-id>                                 delete a chat and its agents, with all they made
  swbctl project rm <id>                              delete a project with everything in it
  swbctl model <chat-id> <model-id>                   switch a chat to another model
  swbctl effort <chat-id> <level|default>             a chat's reasoning effort (low, medium, high,
                                                       xhigh, max… as its model takes; default: none)
  swbctl memory <project-id> [path]
  swbctl memory tidy <project-id> [--wait]            tidy memory now: merge duplicates, drop stale facts
  swbctl memory revert <project-id> <commit>...       undo memory commits (newest first) with a new one
  swbctl skills <project-id> [name]                   list a project's skills (as /name), or show one
  swbctl skill save <project-id> <name> <file.md>      add or replace a project skill (frontmatter + text)
  swbctl skill rm <project-id> <name>                 (a skill name may start with / or not)
  swbctl skill import <project-id> <github-url> [--yes]  fetch a skill's folder from GitHub, show it, install it
  swbctl skill file <project-id> <name> <path>        print one of a skill's files
  swbctl artifacts <project-id> [words]               list (or search) a project's artifacts
  swbctl artifact <id> | artifact rm <id>...          show one, or delete some for good
  swbctl inbox | answer <inbox-id> <text> | approve <inbox-id> [--always] | deny <inbox-id>
                                                     --always: a connected tool's call, and allow that tool from now on
  swbctl mcp list | catalog | add <name> <url> (--oauth | --key KEY | --none) | connect <id>
  swbctl mcp disconnect <id> | rm <id> | tools <id>   connected tools (remote MCP servers)
  swbctl project mcp list|attach|detach|policy|calls <project> …   a project's connected tools
`

func main() {
	if len(os.Args) < 2 || os.Args[1] == "-h" || os.Args[1] == "--help" || os.Args[1] == "help" {
		fmt.Print(usage)
		return
	}
	if err := run(os.Args[1], os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// multi is a repeatable string flag.
type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

// parse lets flags appear anywhere among positional args.
func parse(fs *flag.FlagSet, args []string) []string {
	var pos []string
	for len(args) > 0 {
		_ = fs.Parse(args)
		args = fs.Args()
		if len(args) > 0 {
			pos = append(pos, args[0])
			args = args[1:]
		}
	}
	return pos
}

// grantOf reads --allow: a comma-separated list of exactly "push" and "pr".
func grantOf(allow string) (map[string]bool, error) {
	g := map[string]bool{"push": false, "pr": false}
	for _, a := range strings.Split(allow, ",") {
		a = strings.ToLower(strings.TrimSpace(a))
		if a == "" {
			continue
		}
		if _, ok := g[a]; !ok {
			return nil, fmt.Errorf("--allow takes push, pr or push,pr, not %q", a)
		}
		g[a] = true
	}
	return g, nil
}

// skillName is a skill's name as the API takes it: the "/" it's run with is optional.
func skillName(s string) string { return url.PathEscape(strings.TrimPrefix(s, "/")) }

func need(pos []string, n int, what string) error {
	if len(pos) < n {
		return fmt.Errorf("usage: swbctl %s", what)
	}
	return nil
}

func run(cmd string, args []string) error {
	switch cmd {
	case "provider":
		return providerCmd(args)
	case "machine":
		return machineCmd(args)
	case "schedule":
		return scheduleCmd(args)
	case "automation", "automations":
		return automationCmd(args)
	case "mcp":
		return mcpCmd(args)
	case "advisor":
		return advisorCmd(args)
	case "models":
		fs := flag.NewFlagSet("models", flag.ExitOnError)
		test := fs.String("test", "", "model id to test")
		resolve := fs.String("resolve", "", "a model name, resolved as spawn_agent does")
		parse(fs, args)
		if *resolve != "" {
			var m map[string]any
			if err := call("GET", "/models/resolve?q="+url.QueryEscape(*resolve), nil, &m); err != nil {
				return err
			}
			fmt.Println(m["id"])
			return nil
		}
		if *test != "" {
			fmt.Println("testing", *test, "(tool calls ×3, vision with a known-answer image)…")
			var m map[string]any
			if err := call("POST", "/models/test", map[string]string{"id": *test}, &m); err != nil {
				return err
			}
			printJSON(m)
			return nil
		}
		var ms []map[string]any
		if err := call("GET", "/models", nil, &ms); err != nil {
			return err
		}
		for _, m := range ms {
			c, _ := json.Marshal(m["caps"])
			state := ""
			if m["testing"] == true {
				state = "  (testing)"
			} else if m["untested"] == true {
				state = "  (untested: text-only until tested)"
			}
			fmt.Printf("%-40v %s%s\n", m["id"], c, state)
		}
		return nil
	case "project":
		return projectCmd(args)
	case "chat":
		if len(args) == 0 || args[0] != "new" {
			return fmt.Errorf("usage: swbctl chat new <project-id> [--orchestrator] [--model ID] [--title T] [--wait] [--allow push,pr] [message]")
		}
		fs := flag.NewFlagSet("chat", flag.ExitOnError)
		orch := fs.Bool("orchestrator", false, "")
		model := fs.String("model", "", "")
		title := fs.String("title", "", "")
		wait := fs.Bool("wait", false, "")
		var allow multi // (repeatable: --allow push --allow pr)
		fs.Var(&allow, "allow", "")
		pos := parse(fs, args[1:])
		if err := need(pos, 1, "chat new <project-id> [--orchestrator] [--model ID] [--title T] [--wait] [--allow push,pr] [message]"); err != nil {
			return err
		}
		grant, err := grantOf(allow.String())
		if err != nil {
			return err
		}
		kind := "chat"
		if *orch {
			kind = "orchestrator"
		}
		var t map[string]any
		since := lastEventID(pos[0])
		body := map[string]any{"kind": kind, "model_id": *model, "title": *title, "text": strings.Join(pos[1:], " "), "grant": grant}
		if err := call("POST", "/projects/"+pos[0]+"/threads", body, &t); err != nil {
			return err
		}
		fmt.Println(t["id"])
		if *wait && len(pos) > 1 {
			return follow(pos[0], t["id"].(string), since, true)
		}
		return nil
	case "send":
		fs := flag.NewFlagSet("send", flag.ExitOnError)
		wait := fs.Bool("wait", false, "")
		var allow multi
		fs.Var(&allow, "allow", "")
		var mention multi
		fs.Var(&mention, "mention", "")
		pos := parse(fs, args)
		if err := need(pos, 2, "send <chat-id> <message> [--wait] [--allow push,pr] [--mention MODEL-ID]..."); err != nil {
			return err
		}
		grant, err := grantOf(allow.String())
		if err != nil {
			return err
		}
		t, err := getThread(pos[0])
		if err != nil {
			return err
		}
		pid := t["project_id"].(string)
		since := lastEventID(pid)
		// a mention without its token: the server writes "@<label>" and appends it
		mentions := []map[string]string{}
		for _, id := range mention {
			mentions = append(mentions, map[string]string{"model_id": id})
		}
		if err := call("POST", "/threads/"+pos[0]+"/messages", map[string]any{"text": strings.Join(pos[1:], " "), "grant": grant, "mentions": mentions}, nil); err != nil {
			return err
		}
		if *wait {
			return follow(pid, pos[0], since, true)
		}
		return nil
	case "chats":
		if err := need(args, 1, "chats <project-id>"); err != nil {
			return err
		}
		var ts []map[string]any
		if err := call("GET", "/projects/"+args[0]+"/threads", nil, &ts); err != nil {
			return err
		}
		printTree(ts, "", 0)
		var pend []map[string]any // spawns refused at the agent limit, still pending
		if err := call("GET", "/projects/"+args[0]+"/pending-spawns", nil, &pend); err == nil && len(pend) > 0 {
			fmt.Println("\npending spawns (refused at the agent limit, not started):")
			for _, p := range pend {
				task := strings.Join(strings.Fields(fmt.Sprint(p["task"])), " ")
				if r := []rune(task); len(r) > 80 {
					task = string(r[:79]) + "…"
				}
				fmt.Printf("  %v  %-14v for %v  %v\n", p["id"], p["role"], p["thread_id"], task)
			}
		}
		return nil
	case "log":
		if err := need(args, 1, "log <chat-id>"); err != nil {
			return err
		}
		var evs []event
		if err := call("GET", "/threads/"+args[0]+"/events", nil, &evs); err != nil {
			return err
		}
		for _, e := range evs {
			render(e, false)
		}
		return nil
	case "watch":
		if err := need(args, 1, "watch <project-id>"); err != nil {
			return err
		}
		return follow(args[0], "", lastEventID(args[0]), false)
	case "rm":
		if err := need(args, 1, "rm <chat-id>   (deletes it and its agents, with all they made)"); err != nil {
			return err
		}
		return call("DELETE", "/threads/"+args[0], nil, nil)
	case "stop":
		fs := flag.NewFlagSet("stop", flag.ExitOnError)
		tree := fs.Bool("tree", false, "")
		pos := parse(fs, args)
		if err := need(pos, 1, "stop <chat-id> [--tree]"); err != nil {
			return err
		}
		q := ""
		if *tree {
			q = "?tree=1"
		}
		return call("POST", "/threads/"+pos[0]+"/stop"+q, nil, nil)
	case "end-consult": // a consult agent (consult.go): the apps' End
		if err := need(args, 1, "end-consult <chat-id>"); err != nil {
			return err
		}
		return call("POST", "/threads/"+args[0]+"/end-consult", nil, nil)
	case "compact", "clear": // the composer's /compact and /clear
		if err := need(args, 1, cmd+" <chat-id>"); err != nil {
			return err
		}
		var res struct {
			AfterTurn bool `json:"after_turn"`
		}
		if err := call("POST", "/threads/"+args[0]+"/"+cmd, nil, &res); err != nil {
			return err
		}
		what := map[string]string{"compact": "compacted", "clear": "cleared"}[cmd]
		if res.AfterTurn {
			fmt.Printf("the context is %s when the chat's current turn ends\n", what)
		} else if cmd == "compact" {
			fmt.Println("compacting the context")
		} else {
			fmt.Println("context cleared: the agent's next turn starts afresh")
		}
		return nil
	case "model":
		if err := need(args, 2, "model <chat-id> <model-id>"); err != nil {
			return err
		}
		return call("PATCH", "/threads/"+args[0], map[string]string{"model_id": args[1]}, nil)
	case "effort":
		if err := need(args, 2, "effort <chat-id> <level|default>"); err != nil {
			return err
		}
		level := args[1]
		if level == "default" {
			level = ""
		}
		return call("PATCH", "/threads/"+args[0], map[string]string{"effort": level}, nil)
	case "memory":
		if err := need(args, 1, "memory <project-id> [path]"); err != nil {
			return err
		}
		if args[0] == "tidy" || args[0] == "revert" {
			return memoryCommand(args[0], args[1:])
		}
		if len(args) == 1 {
			var files []string
			if err := call("GET", "/projects/"+args[0]+"/memory", nil, &files); err != nil {
				return err
			}
			fmt.Println(strings.Join(files, "\n"))
			return nil
		}
		var m map[string]string
		if err := call("GET", "/projects/"+args[0]+"/memory/"+args[1], nil, &m); err != nil {
			return err
		}
		fmt.Print(m["content"])
		return nil
	case "skills":
		if err := need(args, 1, "skills <project-id> [name]"); err != nil {
			return err
		}
		if len(args) == 1 {
			var xs []map[string]any
			if err := call("GET", "/projects/"+args[0]+"/skills", nil, &xs); err != nil {
				return err
			}
			for _, x := range xs {
				note := ""
				if x["shadowed"] == true {
					note = " (replaced by the project's)"
				}
				fmt.Printf("/%-24v %-8v %v%s\n", x["name"], x["source"], x["description"], note)
			}
			return nil
		}
		var x map[string]any
		if err := call("GET", "/projects/"+args[0]+"/skills/"+skillName(args[1]), nil, &x); err != nil {
			return err
		}
		fmt.Printf("/%v (%v): %v\n", x["name"], x["source"], x["description"])
		if a, _ := x["arguments"].(string); a != "" {
			fmt.Printf("arguments: %s\n", a)
		}
		if o, _ := x["origin"].(string); o != "" {
			fmt.Printf("from: %s\n", o)
		}
		printSkillFiles(x["files"])
		fmt.Printf("\n%v", x["body"])
		return nil
	case "skill":
		if len(args) == 3 && args[0] == "rm" {
			return call("DELETE", "/projects/"+args[1]+"/skills/"+skillName(args[2]), nil, nil)
		}
		if len(args) == 4 && args[0] == "file" {
			return skillFile(args[1], args[2], args[3])
		}
		if (len(args) == 3 || len(args) == 4 && args[3] == "--yes") && args[0] == "import" {
			return skillImport(args[1], args[2], len(args) == 4)
		}
		if len(args) != 4 || args[0] != "save" {
			return fmt.Errorf("usage: swbctl skill save <project-id> <name> <file.md> | skill rm <project-id> <name> | skill import <project-id> <github-url> [--yes] | skill file <project-id> <name> <path>")
		}
		b, err := os.ReadFile(args[3])
		if err != nil {
			return err
		}
		// the server reads the frontmatter (and checks it names this skill)
		return call("PUT", "/projects/"+args[1]+"/skills/"+skillName(args[2]), map[string]string{"content": string(b)}, nil)
	case "artifacts":
		if err := need(args, 1, "artifacts <project-id> [words]"); err != nil {
			return err
		}
		path := "/projects/" + args[0] + "/artifacts"
		if len(args) > 1 {
			path += "?q=" + url.QueryEscape(strings.Join(args[1:], " "))
		}
		var as []map[string]any
		if err := call("GET", path, nil, &as); err != nil {
			return err
		}
		for _, a := range as {
			snip, _ := a["snippet"].(string)
			fmt.Printf("%v  v%v  [%v]  %v  %s\n", a["id"], a["version"], a["kind"], a["title"], snip)
		}
		return nil
	case "artifact":
		if err := need(args, 1, "artifact <id>"); err != nil {
			return err
		}
		if args[0] == "rm" {
			if err := need(args, 2, "artifact rm <id>..."); err != nil {
				return err
			}
			for _, id := range args[1:] {
				if err := call("DELETE", "/artifacts/"+id, nil, nil); err != nil {
					return fmt.Errorf("%s: %w", id, err)
				}
				fmt.Println("deleted", id)
			}
			return nil
		}
		var a map[string]any
		if err := call("GET", "/artifacts/"+args[0], nil, &a); err != nil {
			return err
		}
		fmt.Printf("# %v (v%v, %v, by %v)\n\n%v\n", a["title"], a["version"], a["kind"], a["author"], a["content"])
		return nil
	case "inbox":
		var items []map[string]any
		if err := call("GET", "/inbox", nil, &items); err != nil {
			return err
		}
		for _, it := range items {
			fmt.Printf("%v  [%v] %v: %v\n", it["id"], it["kind"], it["thread_id"], it["body"])
			ask, _ := it["ask"].(map[string]any)
			opts, _ := ask["options"].([]any)
			for _, o := range opts { // answer with a label (several: one per line)
				om, _ := o.(map[string]any)
				rec := ""
				if r, _ := om["recommended"].(bool); r {
					rec = " (recommended)"
				}
				if d, _ := om["description"].(string); d != "" {
					fmt.Printf("      - %v%s: %s\n", om["label"], rec, d)
				} else {
					fmt.Printf("      - %v%s\n", om["label"], rec)
				}
			}
			if ask["kind"] == "confirm" {
				fmt.Println("      - Yes / No")
			}
		}
		return nil
	case "approve", "deny":
		fs := flag.NewFlagSet(cmd, flag.ExitOnError)
		always := fs.Bool("always", false, "a connected tool's call: also always allow that tool in the project")
		pos := parse(fs, args)
		if err := need(pos, 1, cmd+" <inbox-id> [--always]"); err != nil {
			return err
		}
		return call("POST", "/inbox/"+pos[0]+"/answer", map[string]any{"text": cmd, "always": *always && cmd == "approve"}, nil)
	case "answer":
		if err := need(args, 2, "answer <inbox-id> <text>"); err != nil {
			return err
		}
		return call("POST", "/inbox/"+args[0]+"/answer", map[string]string{"text": strings.Join(args[1:], " ")}, nil)
	}
	return fmt.Errorf("unknown command %q (swbctl help)", cmd)
}

func scheduleCmd(args []string) error {
	usage := fmt.Errorf(`usage: swbctl schedule add <project> --name N --cron "0 3 * * *" "task" | list <project> | run <id> | rm <id>`)
	if len(args) < 2 {
		return usage
	}
	switch args[0] {
	case "add":
		fs := flag.NewFlagSet("schedule", flag.ExitOnError)
		name := fs.String("name", "", "schedule name")
		cron := fs.String("cron", "", "minute hour day month weekday, e.g. \"0 3 * * *\"")
		pos := parse(fs, args[1:])
		if err := need(pos, 2, `schedule add <project> --name N --cron "0 3 * * *" "task"`); err != nil {
			return err
		}
		var x map[string]any
		if err := call("POST", "/projects/"+pos[0]+"/schedules", map[string]any{"name": *name, "cron": *cron, "task": strings.Join(pos[1:], " "), "enabled": true}, &x); err != nil {
			return err
		}
		fmt.Printf("schedule %v added\n", x["id"])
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
			fmt.Printf("%-14v %-24v %-14v %s\n", x["id"], x["name"], x["cron"], next)
			if e, _ := x["last_error"].(string); e != "" {
				fmt.Printf("%14s last run failed: %s\n", "", e)
			}
		}
		return nil
	case "run":
		var t map[string]any
		if err := call("POST", "/schedules/"+args[1]+"/run", nil, &t); err != nil {
			return err
		}
		fmt.Printf("started agent %v\n", t["id"])
		return nil
	case "rm":
		return call("DELETE", "/schedules/"+args[1], nil, nil)
	}
	return usage
}

func providerCmd(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: swbctl provider add|list|rm")
	}
	switch args[0] {
	case "add":
		fs := flag.NewFlagSet("provider", flag.ExitOnError)
		key := fs.String("key", "", "")
		kind := fs.String("kind", "", "openai-compatible (default), anthropic, openai, google or openrouter")
		pos := parse(fs, args[1:])
		if err := need(pos, 1, "provider add <name> [<base-url>] [--kind KIND] [--key KEY]"); err != nil {
			return err
		}
		base := ""
		if len(pos) > 1 {
			base = pos[1]
		}
		var r map[string]any
		if err := call("POST", "/providers", map[string]string{"name": pos[0], "kind": *kind, "base_url": base, "api_key": *key}, &r); err != nil {
			return err
		}
		p := r["provider"].(map[string]any)
		fmt.Printf("provider %v added\n", p["id"])
		if w, ok := r["warning"]; ok {
			fmt.Println("warning:", w)
		}
		for _, m := range r["models"].([]any) {
			fmt.Printf("  model %v\n", m.(map[string]any)["id"])
		}
		return nil
	case "list":
		var ps []map[string]any
		if err := call("GET", "/providers", nil, &ps); err != nil {
			return err
		}
		for _, p := range ps {
			fmt.Printf("%v  %v  %v  key=%v\n", p["id"], p["name"], p["base_url"], p["has_key"])
		}
		return nil
	case "rm":
		if err := need(args, 2, "provider rm <id>"); err != nil {
			return err
		}
		return call("DELETE", "/providers/"+args[1], nil, nil)
	case "enable": // the catalog models an OpenRouter provider offers as models
		if err := need(args, 2, "provider enable <id> <model>..."); err != nil {
			return err
		}
		var ms []map[string]any
		if err := call("PUT", "/providers/"+args[1]+"/models", map[string]any{"enabled": args[2:]}, &ms); err != nil {
			return err
		}
		for _, m := range ms {
			fmt.Printf("  model %v\n", m["id"])
		}
		return nil
	}
	return fmt.Errorf("unknown provider command %q", args[0])
}

func projectFlags(fs *flag.FlagSet) (bootstrap, hook, model, network, allow *string, env, repos *multi) {
	bootstrap = fs.String("bootstrap-file", "", "")
	hook = fs.String("start-hook-file", "", "")
	model = fs.String("model", "", "")
	network = fs.String("network", "", "")
	allow = fs.String("allow", "", "")
	env, repos = &multi{}, &multi{}
	fs.Var(env, "env", "")
	fs.Var(repos, "repo", "")
	fs.Var(&multi{}, "machine-label", "")
	fs.String("fallback-model", "", "")
	fs.String("agent-model", "", "")
	fs.String("advisor", "", "")
	return
}

func projectBody(fs *flag.FlagSet, bootstrap, hook, model, network, allow *string, env, repos *multi) (map[string]any, error) {
	body := map[string]any{}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	readFile := func(p string) (string, error) {
		b, err := os.ReadFile(p)
		return string(b), err
	}
	if set["bootstrap-file"] {
		s, err := readFile(*bootstrap)
		if err != nil {
			return nil, err
		}
		body["bootstrap"] = s
	}
	if set["start-hook-file"] {
		s, err := readFile(*hook)
		if err != nil {
			return nil, err
		}
		body["start_hook"] = s
	}
	if set["model"] {
		body["default_model"] = *model
	}
	if set["network"] {
		body["network"] = *network
	}
	if set["fallback-model"] {
		body["fallback_model"] = fs.Lookup("fallback-model").Value.String()
	}
	if set["agent-model"] {
		body["default_agent_model"] = fs.Lookup("agent-model").Value.String()
	}
	if set["advisor"] { // a model id, off, or default (the server's)
		v := fs.Lookup("advisor").Value.String()
		if v == "default" {
			v = ""
		}
		body["advisor"] = v
	}
	if set["machine-label"] {
		body["machine_labels"] = []string(*fs.Lookup("machine-label").Value.(*multi))
	}
	if set["allow"] {
		var list []string
		for _, a := range strings.Split(*allow, ",") {
			if a = strings.TrimSpace(a); a != "" {
				list = append(list, a)
			}
		}
		body["allow"] = list
	}
	if len(*env) > 0 {
		m := map[string]string{}
		for _, kv := range *env {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				return nil, fmt.Errorf("--env wants K=V, got %q", kv)
			}
			m[k] = v
		}
		body["env"] = m
	}
	if len(*repos) > 0 {
		var list []map[string]string
		for _, r := range *repos {
			name, url, ok := strings.Cut(r, "=")
			if !ok {
				name, url = strings.TrimSuffix(filepath.Base(r), ".git"), r
			}
			list = append(list, map[string]string{"name": name, "url": url})
		}
		body["repos"] = list
	}
	return body, nil
}

func projectCmd(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: swbctl project create|list|show|set|secret|build|rm")
	}
	sub, args := args[0], args[1:]
	switch sub {
	case "mcp":
		return projectMcpCmd(args)
	case "rm":
		if err := need(args, 1, "project rm <id>   (deletes it with everything in it)"); err != nil {
			return err
		}
		return call("DELETE", "/projects/"+args[0], nil, nil)
	case "create", "set":
		fs := flag.NewFlagSet("project", flag.ExitOnError)
		b, h, m, n, a, env, repos := projectFlags(fs)
		pos := parse(fs, args)
		if err := need(pos, 1, "project "+sub+" <name|id> [flags]"); err != nil {
			return err
		}
		body, err := projectBody(fs, b, h, m, n, a, env, repos)
		if err != nil {
			return err
		}
		var p map[string]any
		if sub == "create" {
			body["name"] = strings.Join(pos, " ")
			if err := call("POST", "/projects", body, &p); err != nil {
				return err
			}
			fmt.Println(p["id"])
			return nil
		}
		if err := call("PATCH", "/projects/"+pos[0], body, &p); err != nil {
			return err
		}
		fmt.Println("updated", p["id"])
		return nil
	case "list":
		var ps []map[string]any
		if err := call("GET", "/projects", nil, &ps); err != nil {
			return err
		}
		for _, p := range ps {
			fmt.Printf("%v  %-24v  model=%v  network=%v  image=%v\n", p["id"], p["name"], p["default_model"], p["network"], p["build_status"])
		}
		return nil
	case "show":
		if err := need(args, 1, "project show <id>"); err != nil {
			return err
		}
		var r map[string]any
		if err := call("GET", "/projects/"+args[0], nil, &r); err != nil {
			return err
		}
		printJSON(r)
		return nil
	case "secret":
		fs := flag.NewFlagSet("secret", flag.ExitOnError)
		scope := fs.String("scope", "chat", "")
		pos := parse(fs, args)
		if err := need(pos, 3, "project secret <id> <NAME> <value> [--scope chat|start|build]"); err != nil {
			return err
		}
		return call("PUT", "/projects/"+pos[0]+"/secrets/"+pos[1], map[string]string{"value": pos[2], "scope": *scope}, nil)
	case "cache-clear":
		if err := need(args, 1, "project cache-clear <id>"); err != nil {
			return err
		}
		if err := call("DELETE", "/projects/"+args[0]+"/cache", nil, nil); err != nil {
			return err
		}
		fmt.Println("package caches emptied")
		return nil
	case "build":
		fs := flag.NewFlagSet("build", flag.ExitOnError)
		force := fs.Bool("force", false, "")
		pos := parse(fs, args)
		if err := need(pos, 1, "project build <id>"); err != nil {
			return err
		}
		q := ""
		if *force {
			q = "?force=1"
		}
		since := lastEventID(pos[0])
		var r map[string]string
		if err := call("POST", "/projects/"+pos[0]+"/build"+q, nil, &r); err != nil {
			return err
		}
		if r["status"] == "ready" {
			fmt.Println("image ready (up to date, nothing to build)")
			return nil
		}
		return followBuild(pos[0], since)
	}
	return fmt.Errorf("unknown project command %q", sub)
}

// ---------- events ----------

type event struct {
	ID        int64           `json:"id"`
	ProjectID string          `json:"project_id"`
	ThreadID  string          `json:"thread_id"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
	TS        int64           `json:"ts"`
	Ephemeral bool            `json:"ephemeral"`
}

const (
	dim   = "\033[2m"
	bold  = "\033[1m"
	cyan  = "\033[36m"
	amber = "\033[33m"
	red   = "\033[31m"
	green = "\033[32m"
	reset = "\033[0m"
)

var lastDeltaThread string

func render(e event, live bool) {
	var p map[string]any
	_ = json.Unmarshal(e.Payload, &p)
	s := func(k string) string { v, _ := p[k].(string); return v }
	who := dim + e.ThreadID + reset
	if e.Ephemeral {
		if e.Type == "assistant_delta" && live {
			if lastDeltaThread != e.ThreadID {
				fmt.Printf("\n%s %s", who, bold)
				lastDeltaThread = e.ThreadID
			}
			fmt.Print(s("text"))
		}
		if e.Type == "build_log" {
			fmt.Println(dim + s("text") + reset)
		}
		return
	}
	if lastDeltaThread != "" {
		fmt.Print(reset + "\n")
		lastDeltaThread = ""
	}
	switch e.Type {
	case "user_message":
		if rv, ok := p["review"].(map[string]any); ok { // a code review: its comments
			cs, _ := rv["comments"].([]any)
			fmt.Printf("%s %syou (review, %d comments):%s %s\n", who, bold, len(cs), reset, s("text"))
			for _, c := range cs {
				m, _ := c.(map[string]any)
				fmt.Printf("%s   %s✎ %v:%v (%v) [%v]%s %s\n", who, amber, m["path"], m["line_start"], m["side"], m["id"], reset, oneLine(fmt.Sprint(m["body"]), 200))
			}
			break
		}
		if to, ok := p["reply_to"].(map[string]any); ok {
			fmt.Printf("%s %syou (on %v:%v [%v]):%s %s\n", who, bold, to["path"], to["line_start"], to["comment"], reset, s("text"))
			break
		}
		fmt.Printf("%s %syou:%s %s\n", who, bold, reset, s("text"))
		if s("skill") != "" {
			fmt.Printf("%s   %s(skill %s)%s\n", who, dim, s("skill"), reset)
		}
	case "review_reply":
		state := "open"
		if p["resolved"] == true {
			state = "resolved"
		}
		fmt.Printf("%s   %s↩ replied on %s:%v [%s, %s]: %s%s\n", who, cyan, s("path"), p["line_start"], s("comment"), state, oneLine(s("text"), 200), reset)
	case "skill_saved":
		fmt.Printf("%s   %s✎ skill %s %s by %s%s\n", who, amber, s("name"), s("action"), s("by"), reset)
	case "skill_deleted":
		fmt.Printf("%s   %s✎ skill %s deleted by %s%s\n", who, amber, s("name"), s("by"), reset)
	case "assistant_text":
		if !live {
			fmt.Printf("%s %s\n", who, s("text"))
		}
	case "reasoning":
		fmt.Printf("%s %s… %s%s\n", who, dim, oneLine(s("text"), 140), reset)
	case "tool_call":
		mark := green + "✓" + reset
		if s("status") == "failed" {
			mark = red + "✗" + reset
		}
		fmt.Printf("%s   %s %s%s%s\n", who, mark, cyan, oneLine(s("title"), 120), reset)
		if out := s("output"); out != "" && !live {
			fmt.Printf("%s     %s%s%s\n", who, dim, oneLine(out, 160), reset)
		}
	case "todo_update":
		items, _ := p["items"].([]any)
		var parts []string
		for _, it := range items {
			m, _ := it.(map[string]any)
			box := "☐"
			switch m["status"] {
			case "completed":
				box = "☑"
			case "in_progress":
				box = "▶"
			}
			parts = append(parts, fmt.Sprintf("%s %v", box, m["content"]))
		}
		fmt.Printf("%s   %stodos: %s%s\n", who, amber, strings.Join(parts, " · "), reset)
	case "agent_message":
		fmt.Printf("%s   %s⇄ %s → %s [%s]: %s%s\n", who, cyan, s("from"), s("to"), s("kind"), oneLine(s("text"), 200), reset)
		if rl := s("run_line"); rl != "" { // (a report's: Switchboard's record of what the agent ran)
			fmt.Printf("%s     %sran: %s%s\n", who, dim, oneLine(rl, 300), reset)
		}
	case "subagent_started":
		fmt.Printf("%s   %s+ spawned %s%s on %s%s\n", who, amber, s("child"), roleTag(s("role")), s("model"), reset)
	case "subagent_finished":
		fmt.Printf("%s   %s✓ agent %s%s reported%s\n", who, green, s("child"), roleTag(s("role")), reset)
	case "pending_spawn": // a spawn refused at the agent limit, tracked until started or dropped
		switch s("action") {
		case "added":
			fmt.Printf("%s   %s… agent%s not started (agent limit): pending as %s%s\n", who, amber, roleTag(s("role")), s("id"), reset)
		case "started":
			fmt.Printf("%s   %s▶ pending %s%s started as agent %s%s\n", who, dim, s("id"), roleTag(s("role")), s("child"), reset)
		case "dropped":
			by, why := "", ""
			if s("by") == "user" { // (from an app: the reason is optional)
				by = " by the user"
			}
			if s("reason") != "" {
				why = ": " + s("reason")
			}
			fmt.Printf("%s   %s✗ pending %s%s dropped%s%s%s\n", who, dim, s("id"), roleTag(s("role")), by, why, reset)
		}
	case "memory_tidied":
		rules := ""
		if p["rules_changed"] == true {
			rules = ", RULES CHANGED"
		}
		fmt.Printf("%s   %s✓ memory tidied by %s: %v line(s) removed, %v added, notes +%v -%v ~%v, %v question(s)%s%s\n",
			who, green, s("child"), p["removed"], p["added"], p["notes_added"], p["notes_removed"], p["notes_changed"], p["questions"], rules, reset)
	case "memory_reverted":
		fmt.Printf("%s   %smemory changes reverted (%s)%s\n", who, amber, s("commit"), reset)
	case "status":
		fmt.Printf("%s   %sstatus → %s%s\n", who, dim, s("status"), reset)
	case "memory_write":
		fmt.Printf("%s   %s✎ memory %s — %s%s\n", who, amber, s("path"), s("reason"), reset)
	case "artifact":
		fmt.Printf("%s   %s▤ artifact %v %v v%v (%v)%s\n", who, amber, p["action"], p["title"], p["version"], p["id"], reset)
	case "artifacts_deleted":
		fmt.Printf("%s   %s▤ deleted %v artifact(s): %v — %s%s\n", who, amber, p["count"], p["titles"], s("reason"), reset)
	case "media":
		by := "" // a helper's file, shown in the main chat too
		if s("from") != "" {
			by = " by " + s("from")
			if s("role") != "" {
				by += " (" + s("role") + ")"
			}
		}
		fmt.Printf("%s   %s▣ attached %s (%s, %v bytes)%s%s\n", who, amber, s("name"), s("mime"), p["size"], by, reset)
	case "approval":
		if s("action") == "tool" {
			fmt.Printf("%s   %s? wants to run: %s — swbctl approve %s (or deny)%s\n", who, amber, s("detail"), s("id"), reset)
			break
		}
		if a := s("action"); a == "skill_save" || a == "skill_import" || a == "skill_delete" {
			verb := map[string]string{"skill_save": "save the skill", "skill_import": "install from GitHub the skill", "skill_delete": "delete the skill"}[a]
			fmt.Printf("%s   %s? wants to %s /%s (%s) — read it, then swbctl approve %s (or deny)%s\n", who, amber, verb, visible(s("name")), visible(s("description")), s("id"), reset)
			if s("origin") != "" {
				fmt.Printf("%s     %sfrom %s%s\n", who, dim, visible(s("origin")), reset)
			}
			if p["scripts"] == true {
				fmt.Printf("%s     %sit has scripts: agents can run them in their containers%s\n", who, amber, reset)
			}
			if r := s("review"); r != "" {
				fmt.Printf("%s     %sthe agent's review (its own words): %s%s\n", who, dim, visible(r), reset)
			}
			if fs, ok := p["findings"].([]any); ok {
				more, _ := p["findings_more"].(float64)
				for _, l := range findingLines(fs, int(more)) {
					fmt.Printf("%s     %s%s%s\n", who, amber, l, reset)
				}
			}
			if fs, ok := p["files"].([]any); ok {
				for _, f := range fs {
					m, _ := f.(map[string]any)
					path, _ := m["path"].(string)
					note := ""
					if m["exec"] == true {
						note = " (script)"
					}
					if m["removed"] == true {
						note = " (removed)"
					}
					if ch, _ := p["changed"].([]any); slices.Contains(ch, any(path)) {
						note += " (changed by the agent)"
					}
					size, _ := m["size"].(float64)
					fmt.Printf("%s     %s+ %s %.0f B%s%s\n", who, dim, visible(path), size, note, reset)
				}
			}
			if rm, ok := p["removed"].([]any); ok {
				for _, r := range rm {
					path, _ := r.(string)
					fmt.Printf("%s     %s- %s (left out by the agent)%s\n", who, dim, visible(path), reset)
				}
			}
			for _, l := range strings.Split(strings.TrimRight(visible(s("body")), "\n"), "\n") {
				if l != "" {
					fmt.Printf("%s     %s│ %s%s\n", who, dim, l, reset)
				}
			}
			break
		}
		if s("action") == "automation_save" {
			prop, _ := p["proposal"].(map[string]any)
			str := func(k string) string { v, _ := prop[k].(string); return visible(v) }
			verb := map[string]string{"create": "create", "edit": "change"}[s("op")]
			fmt.Printf("%s   %s? wants to %s the automation %q: %s — read it, then swbctl approve %s (or deny)%s\n", who, amber, verb, str("name"), str("describe"), s("id"), reset)
			for _, l := range strings.Split(strings.TrimRight(str("task"), "\n"), "\n") {
				fmt.Printf("%s     %s│ %s%s\n", who, dim, l, reset)
			}
			break
		}
		if s("action") == "bootstrap_save" { // an agent's bootstrap script: the diff against the current one
			verb := map[string]string{"create": "set", "edit": "change", "clear": "remove"}[s("op")]
			fmt.Printf("%s   %s? wants to %s the bootstrap script (%s) — read it, then swbctl approve %s (or deny)%s\n", who, amber, verb, visible(s("reason")), s("id"), reset)
			if names, _ := p["build_secrets"].([]any); len(names) > 0 {
				fmt.Printf("%s     %sit runs as root and can read the build secrets: %v%s\n", who, dim, names, reset)
			}
			for _, l := range strings.Split(strings.TrimRight(visible(s("diff")), "\n"), "\n") {
				fmt.Printf("%s     %s│ %s%s\n", who, dim, l, reset)
			}
			break
		}
		if s("action") == "mcp_call" { // a connected tool's call: its exact arguments, one line
			args, _ := json.Marshal(p["args"])
			line := visible(string(args))
			if r := []rune(line); len(r) > 300 {
				line = string(r[:299]) + "…"
			}
			fmt.Printf("%s   %s? wants to call %s %s with %s — swbctl approve %s [--always] (or deny)%s\n", who, amber, visible(s("server_name")), visible(s("tool")), line, s("id"), reset)
			break
		}
		what := map[string]string{"push_branch": "push", "open_pull_request": "open a PR for"}[s("action")]
		fmt.Printf("%s   %s? wants to %s %s — swbctl approve %s (or deny)%s\n", who, amber, what, s("repo"), s("id"), reset)
	case "approval_resolved":
		outcome := ""
		if o, _ := p["outcome"].(string); o != "" && o != "declined" { // (a connected tool's call: how it ended)
			outcome = " · " + visible(o)
		}
		if p["approved"] == true {
			fmt.Printf("%s   %s✓ approved%s%s\n", who, green, outcome, reset)
		} else {
			fmt.Printf("%s   %s✗ declined%s\n", who, red, reset)
		}
	case "mcp_call": // a connected tool's call: no arguments, no result
		line := fmt.Sprintf("%s · %s · %v ms", visible(s("server_name")), visible(s("tool")), p["ms"])
		if o := s("outcome"); o != "ok" {
			line += " · " + visible(o)
		}
		if s("policy") == "automation" {
			line += " · ran without asking: this automation may"
		}
		fmt.Printf("%s   %s⌁ %s%s\n", who, dim, line, reset)
	case "pushed":
		fmt.Printf("%s   %s⇡ pushed %s to %s %s%s\n", who, green, s("branch"), s("repo"), s("url"), reset)
	case "pull_request":
		fmt.Printf("%s   %s⇡ %s #%v: %s%s\n", who, green, strings.ReplaceAll(s("kind"), "_", " "), p["number"], s("url"), reset)
	case "warning":
		if e.ThreadID == "" {
			who = dim + "project" + reset
		}
		fmt.Printf("%s   %swarning: %s%s\n", who, amber, s("message"), reset)
	case "question":
		fmt.Printf("%s   %s? asks you (%s): %s%s\n", who, amber, s("id"), s("text"), reset)
	case "error":
		fmt.Printf("%s   %serror: %s%s\n", who, red, s("message"), reset)
	case "egress_blocked":
		fmt.Printf("%s   %snetwork blocked: %s — %s%s\n", who, red, s("host"), s("reason"), reset)
	case "build":
		fmt.Printf("%s   image build: %s %s %s\n", dim+"project"+reset, s("status"), s("hash"), s("error"))
	case "run_finished":
		fmt.Printf("%s   %sturn finished (%v)%s\n", who, dim, p["stop_reason"], reset)
	case "start_hook":
		fmt.Printf("%s   %sstart hook ok=%v%s\n", who, dim, p["ok"], reset)
	case "handoff":
		fmt.Printf("%s   %s⇆ model %s → %s%s\n", who, amber, s("from"), s("to"), reset)
	}
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// roleTag is " (role)" after an agent's id, or "" for the default role ("agent", "helper"
// in older chats), so nothing reads "agent … (agent)".
func roleTag(role string) string {
	if role == "" || role == "agent" || role == "helper" {
		return ""
	}
	return " (" + role + ")"
}

// visible drops what a terminal wouldn't show as it is (escape sequences, other controls,
// bidi and zero-width characters, Unicode tags), so a preview to approve is what's there.
func visible(s string) string {
	return strings.Map(func(r rune) rune {
		if (unicode.IsControl(r) && r != '\n' && r != '\t') || unicode.Is(unicode.Cf, r) ||
			(r >= 0xE0000 && r <= 0xE007F) || r == ' ' || r == ' ' {
			return -1
		}
		return r
	}, s)
}

// follow streams project events. With root set and untilDone, it returns once root and
// all its descendants are no longer working.
func follow(projectID, root string, since int64, untilDone bool) error {
	req, _ := http.NewRequest("GET", fmt.Sprintf("%s/api/v1/stream?project=%s&since=%d", base, projectID, since), nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	tree := map[string]bool{root: true}
	status := map[string]string{}
	sawWork := false
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	lastCheck := time.Now()
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var e event
		if json.Unmarshal([]byte(line[6:]), &e) != nil || e.Type == "" {
			continue
		}
		if root != "" {
			var p map[string]any
			_ = json.Unmarshal(e.Payload, &p)
			if e.Type == "thread" && tree[fmt.Sprint(p["parent_id"])] {
				tree[e.ThreadID] = true
			}
			if !tree[e.ThreadID] {
				continue
			}
			if e.Type == "status" {
				status[e.ThreadID] = fmt.Sprint(p["status"])
				if status[e.ThreadID] == "running" || status[e.ThreadID] == "starting" {
					sawWork = true
				}
			}
		}
		render(e, true)
		if untilDone && sawWork && (e.Type == "status" || time.Since(lastCheck) > 5*time.Second) {
			lastCheck = time.Now()
			if treeIdle(projectID, root) {
				fmt.Println(reset + "— done")
				return nil
			}
		}
	}
	return sc.Err()
}

// treeIdle asks the server whether root and every descendant are at rest with no mail.
func treeIdle(projectID, root string) bool {
	var ts []map[string]any
	if err := call("GET", "/projects/"+projectID+"/threads", nil, &ts); err != nil {
		return false
	}
	in := map[string]bool{root: true}
	for changed := true; changed; {
		changed = false
		for _, t := range ts {
			if in[fmt.Sprint(t["parent_id"])] && !in[fmt.Sprint(t["id"])] {
				in[fmt.Sprint(t["id"])] = true
				changed = true
			}
		}
	}
	for _, t := range ts {
		if !in[fmt.Sprint(t["id"])] {
			continue
		}
		if n, _ := t["pending"].(float64); n > 0 {
			return false // a message (e.g. a helper's report) is about to start a turn
		}
		if t["status"] == "running" || t["status"] == "starting" {
			return false
		}
	}
	return true
}

func followBuild(projectID string, since int64) error {
	req, _ := http.NewRequest("GET", fmt.Sprintf("%s/api/v1/stream?project=%s&since=%d", base, projectID, since), nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	deadline := time.Now().Add(2 * time.Second)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data: ") {
			if time.Now().After(deadline) && strings.HasPrefix(line, ": ping") {
				var r map[string]any
				if call("GET", "/projects/"+projectID, nil, &r) == nil {
					if p, _ := r["project"].(map[string]any); p["build_status"] == "ready" {
						fmt.Println("image ready:", p["image"])
						return nil
					}
				}
			}
			continue
		}
		var e event
		if json.Unmarshal([]byte(line[6:]), &e) != nil {
			continue
		}
		render(e, true)
		if e.Type == "build" {
			var p map[string]any
			_ = json.Unmarshal(e.Payload, &p)
			if p["status"] == "ready" || p["status"] == "failed" {
				return nil
			}
		}
	}
	return sc.Err()
}

func lastEventID(projectID string) int64 {
	var r map[string]int64
	if call("GET", "/projects/"+projectID+"/last_event", nil, &r) != nil {
		return 0
	}
	return r["id"]
}

func printTree(ts []map[string]any, parent string, depth int) {
	sort.SliceStable(ts, func(i, j int) bool { return fmt.Sprint(ts[i]["created"]) < fmt.Sprint(ts[j]["created"]) })
	for _, t := range ts {
		if fmt.Sprint(t["parent_id"]) != parent {
			continue
		}
		label := t["title"]
		if t["kind"] == "sub" {
			label = t["role"]
		}
		fmt.Printf("%s%v  %-14v %-10v %v\n", strings.Repeat("  ", depth), t["id"], label, t["status"], t["model_id"])
		printTree(ts, fmt.Sprint(t["id"]), depth+1)
	}
}

func getThread(id string) (map[string]any, error) {
	var r map[string]any
	if err := call("GET", "/threads/"+id, nil, &r); err != nil {
		return nil, err
	}
	t, _ := r["thread"].(map[string]any)
	return t, nil
}

func call(method, path string, body, out any) error {
	b, err := callBytes(method, path, body)
	if err != nil {
		return err
	}
	if out != nil && len(b) > 0 {
		return json.Unmarshal(b, out)
	}
	return nil
}

// callRaw is call for an answer that isn't JSON (a skill's file): its bytes.
func callRaw(method, path string) ([]byte, error) { return callBytes(method, path, nil) }

func callBytes(method, path string, body any) ([]byte, error) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, base+"/api/v1"+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 10 * time.Minute}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("cannot reach switchboardd at %s: %v", base, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		var e map[string]string
		if json.Unmarshal(b, &e) == nil && e["error"] != "" {
			return nil, fmt.Errorf("%s", e["error"])
		}
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return b, nil
}

func printJSON(v any) {
	b, _ := json.MarshalIndent(v, "", "  ")
	fmt.Println(string(b))
}

const machineUsage = "usage: swbctl machine add <name> [--label L]... [--capacity N] | list | drain <id> | resume <id> | rm <id> [--now]"

func machineCmd(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf(machineUsage)
	}
	switch args[0] {
	case "add":
		fs := flag.NewFlagSet("machine add", flag.ExitOnError)
		var labels multi
		fs.Var(&labels, "label", "a label projects can ask for (repeatable)")
		capacity := fs.Int("capacity", 4, "how many chats it runs at once")
		pos := parse(fs, args[1:])
		if err := need(pos, 1, "machine add <name>"); err != nil {
			return err
		}
		var r struct {
			Machine map[string]any `json:"machine"`
			Token   string         `json:"token"`
			Install string         `json:"install"`
		}
		if err := call("POST", "/machines", map[string]any{"name": strings.Join(pos, " "), "labels": []string(labels), "capacity": *capacity}, &r); err != nil {
			return err
		}
		fmt.Printf("machine %v added. On it (Linux with Docker), run:\n\n  %s\n\nand give it this token when asked (shown only now):\n\n  %s\n", r.Machine["id"], r.Install, r.Token)
		if strings.Contains(r.Install, "127.0.0.1") || strings.Contains(r.Install, "localhost") {
			fmt.Println("\nNote: that address only works on this computer. Make the server reachable on your mesh\n(setup-host.sh server, or -public-url / -listen-iface: see the docs, Networks) for the right one,\nor forward the port to the machine over SSH (ssh -N -L 7777:127.0.0.1:7777 <server>).")
		}
		return nil
	case "list":
		var ms []map[string]any
		if err := call("GET", "/machines", nil, &ms); err != nil {
			return err
		}
		for _, m := range ms {
			status := "offline"
			if on, _ := m["online"].(bool); on {
				status = "online"
			}
			labels := []string{}
			if ls, ok := m["labels"].([]any); ok {
				for _, l := range ls {
					labels = append(labels, fmt.Sprint(l))
				}
			}
			fmt.Printf("%-16v %-20v %-8s %-9v %v/%v chats  %s\n", m["id"], m["name"], status, m["state"], m["running"], m["capacity"], strings.Join(labels, ","))
		}
		return nil
	case "drain", "resume":
		if err := need(args[1:], 1, "machine "+args[0]+" <id>"); err != nil {
			return err
		}
		state := map[string]string{"drain": "draining", "resume": "active"}[args[0]]
		return call("PATCH", "/machines/"+args[1], map[string]string{"state": state}, nil)
	case "rm":
		fs := flag.NewFlagSet("machine rm", flag.ExitOnError)
		nowFlag := fs.Bool("now", false, "stop its chats instead of waiting for them")
		pos := parse(fs, args[1:]) // (--now before or after the id)
		if err := need(pos, 1, "machine rm <id> [--now]"); err != nil {
			return err
		}
		now := *nowFlag
		path := "/machines/" + url.PathEscape(pos[0])
		if now {
			path += "?force=1"
		}
		var r struct {
			Removed bool `json:"removed"`
		}
		if err := call("DELETE", path, nil, &r); err != nil {
			return err
		}
		if r.Removed {
			fmt.Println("removed: its chats stopped; it uninstalls itself when it next connects (Docker and the network stay)")
		} else if now {
			fmt.Println("its chats are stopping; it leaves the pool in a moment")
		} else {
			fmt.Println("draining: it takes no new chats; once its running ones finish it is removed and uninstalls itself")
		}
		return nil
	}
	return fmt.Errorf(machineUsage)
}

// memoryCommand is `swbctl memory tidy <project> [--wait]` and
// `swbctl memory revert <project> <commit>...`.
func memoryCommand(sub string, args []string) error {
	wait := false
	var pos []string
	for _, a := range args {
		if a == "--wait" {
			wait = true
		} else {
			pos = append(pos, a)
		}
	}
	if sub == "revert" {
		if err := need(pos, 2, "memory revert <project-id> <commit>..."); err != nil {
			return err
		}
		var r map[string]string
		if err := call("POST", "/projects/"+pos[0]+"/memory/revert", map[string]any{"commits": pos[1:]}, &r); err != nil {
			return err
		}
		fmt.Println("reverted in", r["commit"])
		return nil
	}
	if err := need(pos, 1, "memory tidy <project-id> [--wait]"); err != nil {
		return err
	}
	since := lastEventID(pos[0])
	var t map[string]any
	if err := call("POST", "/projects/"+pos[0]+"/memory-tidy", nil, &t); err != nil {
		return err
	}
	child := fmt.Sprint(t["id"])
	fmt.Println(child)
	if !wait {
		return nil
	}
	// the helper's work, until its memory_tidied line reaches the main chat
	req, _ := http.NewRequest("GET", fmt.Sprintf("%s/api/v1/stream?project=%s&since=%d", base, pos[0], since), nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		line := sc.Text()
		var e event
		if !strings.HasPrefix(line, "data: ") || json.Unmarshal([]byte(line[6:]), &e) != nil {
			continue
		}
		var p map[string]any
		_ = json.Unmarshal(e.Payload, &p)
		if e.ThreadID == child {
			render(e, true)
			if st := fmt.Sprint(p["status"]); e.Type == "status" && (st == "error" || st == "stopped") {
				return fmt.Errorf("the memory tidy %s: %s (see swbctl log %s)", child, st, child)
			}
		}
		if e.Type == "memory_tidied" && fmt.Sprint(p["child"]) == child {
			render(e, false)
			if p["diff"] != nil {
				fmt.Println(p["diff"])
			}
			return nil
		}
	}
	return sc.Err()
}

// advisorCmd shows or sets the server's default advisor model.
func advisorCmd(args []string) error {
	var out map[string]string
	switch {
	case len(args) == 0:
		if err := call("GET", "/settings/advisor", nil, &out); err != nil {
			return err
		}
	case args[0] == "off":
		if err := call("PUT", "/settings/advisor", map[string]string{"model": ""}, &out); err != nil {
			return err
		}
	case args[0] == "set" && len(args) == 2:
		if err := call("PUT", "/settings/advisor", map[string]string{"model": args[1]}, &out); err != nil {
			return err
		}
	default:
		return fmt.Errorf("usage: swbctl advisor [set <model-id> | off]")
	}
	if out["model"] == "" {
		fmt.Println("advisor: none (projects can still choose one)")
	} else {
		fmt.Println("advisor:", out["model"])
	}
	return nil
}

// printSkillFiles lists a skill's (or an import's) files: path, size, scripts marked.
func printSkillFiles(v any) {
	fs, _ := v.([]any)
	if len(fs) == 0 {
		return
	}
	fmt.Printf("files:\n")
	for _, f := range fs {
		m, _ := f.(map[string]any)
		note := ""
		if m["exec"] == true {
			note = "  (script)"
		} else if m["text"] != true {
			note = "  (data)"
		}
		path, _ := m["path"].(string)
		size, _ := m["size"].(float64)
		fmt.Printf("  %-48s %9.0f B%s\n", visible(path), size, note)
	}
}

// skillFile prints one of a skill's files as it is.
func skillFile(pid, name, rel string) error {
	parts := strings.Split(rel, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	body, err := callRaw("GET", "/projects/"+pid+"/skills/"+skillName(name)+"/files/"+strings.Join(parts, "/"))
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(body)
	return err
}

// findingLines: what the automatic checks found in a skill from elsewhere, one line each.
func findingLines(fs []any, more int) []string {
	if len(fs) == 0 {
		return []string{"automatic checks: nothing matched (known patterns only: read it anyway)"}
	}
	out := []string{fmt.Sprintf("automatic checks found %d things to look at (patterns: a match can be harmless):", len(fs)+more)}
	for _, f := range fs {
		m, _ := f.(map[string]any)
		str := func(k string) string { v, _ := m[k].(string); return visible(v) }
		at := str("file")
		if l, _ := m["line"].(float64); l > 0 {
			at += fmt.Sprintf(":%.0f", l)
		}
		out = append(out, fmt.Sprintf("  ! %s %s: %s", at, str("why"), str("text")))
	}
	if more > 0 {
		out = append(out, fmt.Sprintf("  …and %d more, not listed", more))
	}
	return out
}

// skillImport fetches a skill's folder from GitHub, shows what came, and installs it when
// the user says so (or with --yes).
func skillImport(pid, link string, yes bool) error {
	var imp map[string]any
	if err := call("POST", "/projects/"+pid+"/skill-imports", map[string]string{"url": link}, &imp); err != nil {
		return err
	}
	str := func(k string) string { v, _ := imp[k].(string); return visible(v) }
	fmt.Printf("/%s: %s\nfrom: %s\n", str("name"), str("description"), str("origin"))
	if imp["exists"] == true {
		fmt.Printf("replaces the project's skill /%s\n", str("name"))
	}
	printSkillFiles(imp["files"])
	if fs, ok := imp["findings"].([]any); ok {
		more, _ := imp["findings_more"].(float64)
		for _, l := range findingLines(fs, int(more)) {
			fmt.Println(l)
		}
	}
	if sk, _ := imp["skipped"].([]any); len(sk) > 0 {
		fmt.Printf("left out (hidden files): %v\n", sk)
	}
	if imp["scripts"] == true {
		fmt.Printf("It has scripts: agents can run them in their containers when the skill says to. Read them first (swbctl skill file after installing, or on GitHub).\n")
	}
	id := str("id")
	if !yes {
		fmt.Printf("Install it? [y/N] ")
		var ans string
		_, _ = fmt.Scanln(&ans)
		if a := strings.ToLower(strings.TrimSpace(ans)); a != "y" && a != "yes" {
			_ = call("DELETE", "/projects/"+pid+"/skill-imports/"+id, nil, nil)
			fmt.Println("Not installed.")
			return nil
		}
	}
	var out map[string]any
	if err := call("POST", "/projects/"+pid+"/skill-imports/"+id+"/install", nil, &out); err != nil {
		return err
	}
	fmt.Printf("Installed /%v.\n", out["name"])
	return nil
}
