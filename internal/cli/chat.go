package cli

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
)

func chatCmd(args []string) error {
	if len(args) == 0 || args[0] != "new" {
		return usagef("usage: swbctl chat new <project-id> [--coordinator] [--model ID] [--title T] [--wait] [--allow push,pr] [message]")
	}
	fs := flag.NewFlagSet("chat", flag.ContinueOnError)
	orch := fs.Bool("coordinator", false, "")
	fs.BoolVar(orch, "orchestrator", false, "") // (the older name, still taken)
	model := fs.String("model", "", "")
	title := fs.String("title", "", "")
	wait := fs.Bool("wait", false, "")
	var allow multi // (repeatable: --allow push --allow pr)
	fs.Var(&allow, "allow", "")
	pos, err := parse(fs, args[1:])
	if err != nil {
		return err
	}
	if err := need(pos, 1, "chat new <project-id> [--coordinator] [--model ID] [--title T] [--wait] [--allow push,pr] [message]"); err != nil {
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
	fmt.Fprintln(cmdOut, t["id"])
	if *wait && len(pos) > 1 {
		return follow(pos[0], t["id"].(string), since, true)
	}
	return nil
}

func sendCmd(args []string) error {
	fs := flag.NewFlagSet("send", flag.ContinueOnError)
	wait := fs.Bool("wait", false, "")
	var allow multi
	fs.Var(&allow, "allow", "")
	var mention multi
	fs.Var(&mention, "mention", "")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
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
}

func chatsCmd(args []string) error {
	if err := noFlagsIn("chats", &args); err != nil {
		return err
	}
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
		fmt.Fprintln(cmdOut, "\npending spawns (refused at the agent limit, not started):")
		for _, p := range pend {
			task := strings.Join(strings.Fields(fmt.Sprint(p["task"])), " ")
			if r := []rune(task); len(r) > 80 {
				task = string(r[:79]) + "…"
			}
			fmt.Fprintf(cmdOut, "  %v  %-14v for %v  %v\n", p["id"], p["role"], p["thread_id"], task)
		}
	}
	return nil
}

func logCmd(args []string) error {
	if err := noFlagsIn("log", &args); err != nil {
		return err
	}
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
}

func watchCmd(args []string) error {
	if err := noFlagsIn("watch", &args); err != nil {
		return err
	}
	if err := need(args, 1, "watch <project-id>"); err != nil {
		return err
	}
	return follow(args[0], "", lastEventID(args[0]), false)
}

func rmCmd(args []string) error {
	if err := noFlagsIn("rm", &args); err != nil {
		return err
	}
	if err := need(args, 1, "rm <chat-id>   (deletes it and its agents, with all they made)"); err != nil {
		return err
	}
	return call("DELETE", "/threads/"+args[0], nil, nil)
}

func stopCmd(args []string) error {
	fs := flag.NewFlagSet("stop", flag.ContinueOnError)
	tree := fs.Bool("tree", false, "")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if err := need(pos, 1, "stop <chat-id> [--tree]"); err != nil {
		return err
	}
	q := ""
	if *tree {
		q = "?tree=1"
	}
	return call("POST", "/threads/"+pos[0]+"/stop"+q, nil, nil)
}

// a consult agent (consult.go): the apps' End
func endConsultCmd(args []string) error {
	if err := noFlagsIn("end-consult", &args); err != nil {
		return err
	}
	if err := need(args, 1, "end-consult <chat-id>"); err != nil {
		return err
	}
	return call("POST", "/threads/"+args[0]+"/end-consult", nil, nil)
}

// the composer's /compact and /clear
func compactCmd(cmd string, args []string) error {
	if err := noFlagsIn(cmd, &args); err != nil {
		return err
	}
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
		fmt.Fprintf(cmdOut, "the context is %s when the chat's current turn ends\n", what)
	} else if cmd == "compact" {
		fmt.Fprintln(cmdOut, "compacting the context")
	} else {
		fmt.Fprintln(cmdOut, "context cleared: the agent's next turn starts afresh")
	}
	return nil
}

func modelCmd(args []string) error {
	if err := noFlagsIn("model", &args); err != nil {
		return err
	}
	if err := need(args, 2, "model <chat-id> <model-id>"); err != nil {
		return err
	}
	return call("PATCH", "/threads/"+args[0], map[string]string{"model_id": args[1]}, nil)
}

func effortCmd(args []string) error {
	if err := noFlagsIn("effort", &args); err != nil {
		return err
	}
	if err := need(args, 2, "effort <chat-id> <level|default>"); err != nil {
		return err
	}
	level := args[1]
	if level == "default" {
		level = ""
	}
	return call("PATCH", "/threads/"+args[0], map[string]string{"effort": level}, nil)
}

func inboxCmd(args []string) error {
	if err := noFlagsIn("inbox", &args); err != nil {
		return err
	}
	if len(args) > 0 { // (answer, approve and deny are commands of their own, not inbox's)
		return usagef("usage: swbctl inbox (then swbctl answer <inbox-id> <text>, approve <inbox-id> or deny <inbox-id>)")
	}
	var items []map[string]any
	if err := call("GET", "/inbox", nil, &items); err != nil {
		return err
	}
	for _, it := range items {
		fmt.Fprintf(cmdOut, "%v  [%v] %v: %v\n", it["id"], it["kind"], it["thread_id"], it["body"])
		ask, _ := it["ask"].(map[string]any)
		opts, _ := ask["options"].([]any)
		for _, o := range opts { // answer with a label (several: one per line)
			om, _ := o.(map[string]any)
			rec := ""
			if r, _ := om["recommended"].(bool); r {
				rec = " (recommended)"
			}
			if d, _ := om["description"].(string); d != "" {
				fmt.Fprintf(cmdOut, "      - %v%s: %s\n", om["label"], rec, d)
			} else {
				fmt.Fprintf(cmdOut, "      - %v%s\n", om["label"], rec)
			}
		}
		if ask["kind"] == "confirm" {
			fmt.Fprintln(cmdOut, "      - Yes / No")
		}
	}
	return nil
}

func approveCmd(cmd string, args []string) error {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	always := fs.Bool("always", false, "a connected tool's call: also always allow that tool in the project")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	usage := cmd + " <inbox-id>"
	if cmd == "approve" {
		usage += " [--always]"
	}
	if err := need(pos, 1, usage); err != nil {
		return err
	}
	if *always && cmd != "approve" {
		return usagef("--always is for approve (a connected tool's call, and that tool from now on)")
	}
	return call("POST", "/inbox/"+pos[0]+"/answer", map[string]any{"text": cmd, "always": *always && cmd == "approve"}, nil)
}

func answerCmd(args []string) error {
	if err := noFlagsIn("answer", &args); err != nil {
		return err
	}
	if err := need(args, 2, "answer <inbox-id> <text>"); err != nil {
		return err
	}
	return call("POST", "/inbox/"+args[0]+"/answer", map[string]string{"text": strings.Join(args[1:], " ")}, nil)
}

type event struct {
	ID        int64           `json:"id"`
	ProjectID string          `json:"project_id"`
	ThreadID  string          `json:"thread_id"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
	TS        int64           `json:"ts"`
	Ephemeral bool            `json:"ephemeral"`
}

var lastDeltaThread string

func render(e event, live bool) {
	var p map[string]any
	_ = json.Unmarshal(e.Payload, &p)
	s := func(k string) string { v, _ := p[k].(string); return v }
	who := dim + e.ThreadID + reset
	if e.Ephemeral {
		if e.Type == "assistant_delta" && live {
			if lastDeltaThread != e.ThreadID {
				fmt.Fprintf(cmdOut, "\n%s %s", who, bold)
				lastDeltaThread = e.ThreadID
			}
			fmt.Fprint(cmdOut, s("text"))
		}
		if e.Type == "build_log" {
			fmt.Fprintln(cmdOut, dim+s("text")+reset)
		}
		return
	}
	if lastDeltaThread != "" {
		fmt.Fprint(cmdOut, reset+"\n")
		lastDeltaThread = ""
	}
	switch e.Type {
	case "user_message":
		if rv, ok := p["review"].(map[string]any); ok { // a code review: its comments
			cs, _ := rv["comments"].([]any)
			fmt.Fprintf(cmdOut, "%s %syou (review, %d comments):%s %s\n", who, bold, len(cs), reset, s("text"))
			for _, c := range cs {
				m, _ := c.(map[string]any)
				fmt.Fprintf(cmdOut, "%s   %s✎ %v:%v (%v) [%v]%s %s\n", who, amber, m["path"], m["line_start"], m["side"], m["id"], reset, oneLine(fmt.Sprint(m["body"]), 200))
			}
			break
		}
		if to, ok := p["reply_to"].(map[string]any); ok {
			fmt.Fprintf(cmdOut, "%s %syou (on %v:%v [%v]):%s %s\n", who, bold, to["path"], to["line_start"], to["comment"], reset, s("text"))
			break
		}
		fmt.Fprintf(cmdOut, "%s %syou:%s %s\n", who, bold, reset, s("text"))
		if s("skill") != "" {
			fmt.Fprintf(cmdOut, "%s   %s(skill %s)%s\n", who, dim, s("skill"), reset)
		}
	case "review_reply":
		state := "open"
		if p["resolved"] == true {
			state = "resolved"
		}
		fmt.Fprintf(cmdOut, "%s   %s↩ replied on %s:%v [%s, %s]: %s%s\n", who, cyan, s("path"), p["line_start"], s("comment"), state, oneLine(s("text"), 200), reset)
	case "skill_saved":
		fmt.Fprintf(cmdOut, "%s   %s✎ skill %s %s by %s%s\n", who, amber, s("name"), s("action"), s("by"), reset)
	case "skill_deleted":
		fmt.Fprintf(cmdOut, "%s   %s✎ skill %s deleted by %s%s\n", who, amber, s("name"), s("by"), reset)
	case "assistant_text":
		if !live {
			fmt.Fprintf(cmdOut, "%s %s\n", who, s("text"))
		}
	case "reasoning":
		fmt.Fprintf(cmdOut, "%s %s… %s%s\n", who, dim, oneLine(s("text"), 140), reset)
	case "tool_call":
		mark := green + "✓" + reset
		if s("status") == "failed" {
			mark = red + "✗" + reset
		}
		fmt.Fprintf(cmdOut, "%s   %s %s%s%s\n", who, mark, cyan, oneLine(s("title"), 120), reset)
		if out := s("output"); out != "" && !live {
			fmt.Fprintf(cmdOut, "%s     %s%s%s\n", who, dim, oneLine(out, 160), reset)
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
		fmt.Fprintf(cmdOut, "%s   %stodos: %s%s\n", who, amber, strings.Join(parts, " · "), reset)
	case "agent_message":
		fmt.Fprintf(cmdOut, "%s   %s⇄ %s → %s [%s]: %s%s\n", who, cyan, s("from"), s("to"), s("kind"), oneLine(s("text"), 200), reset)
		if rl := s("run_line"); rl != "" { // (a report's: Switchboard's record of what the agent ran)
			fmt.Fprintf(cmdOut, "%s     %sran: %s%s\n", who, dim, oneLine(rl, 300), reset)
		}
	case "subagent_started":
		fmt.Fprintf(cmdOut, "%s   %s+ spawned %s%s on %s%s\n", who, amber, s("child"), roleTag(s("role")), s("model"), reset)
	case "subagent_finished":
		fmt.Fprintf(cmdOut, "%s   %s✓ agent %s%s reported%s\n", who, green, s("child"), roleTag(s("role")), reset)
	case "pending_spawn": // a spawn refused at the agent limit, tracked until started or dropped
		switch s("action") {
		case "added":
			fmt.Fprintf(cmdOut, "%s   %s… agent%s not started (agent limit): pending as %s%s\n", who, amber, roleTag(s("role")), s("id"), reset)
		case "started":
			fmt.Fprintf(cmdOut, "%s   %s▶ pending %s%s started as agent %s%s\n", who, dim, s("id"), roleTag(s("role")), s("child"), reset)
		case "dropped":
			by, why := "", ""
			if s("by") == "user" { // (from an app: the reason is optional)
				by = " by the user"
			}
			if s("reason") != "" {
				why = ": " + s("reason")
			}
			fmt.Fprintf(cmdOut, "%s   %s✗ pending %s%s dropped%s%s%s\n", who, dim, s("id"), roleTag(s("role")), by, why, reset)
		}
	case "memory_tidied":
		rules := ""
		if p["rules_changed"] == true {
			rules = ", RULES CHANGED"
		}
		fmt.Fprintf(cmdOut, "%s   %s✓ memory tidied by %s: %v line(s) removed, %v added, notes +%v -%v ~%v, %v question(s)%s%s\n",
			who, green, s("child"), p["removed"], p["added"], p["notes_added"], p["notes_removed"], p["notes_changed"], p["questions"], rules, reset)
	case "memory_reverted":
		fmt.Fprintf(cmdOut, "%s   %smemory changes reverted (%s)%s\n", who, amber, s("commit"), reset)
	case "status":
		fmt.Fprintf(cmdOut, "%s   %sstatus → %s%s\n", who, dim, s("status"), reset)
	case "memory_write":
		fmt.Fprintf(cmdOut, "%s   %s✎ memory %s — %s%s\n", who, amber, s("path"), s("reason"), reset)
	case "artifact":
		fmt.Fprintf(cmdOut, "%s   %s▤ artifact %v %v v%v (%v)%s\n", who, amber, p["action"], p["title"], p["version"], p["id"], reset)
	case "artifacts_deleted":
		fmt.Fprintf(cmdOut, "%s   %s▤ deleted %v artifact(s): %v — %s%s\n", who, amber, p["count"], p["titles"], s("reason"), reset)
	case "media":
		by := "" // a helper's file, shown in the main chat too
		if s("from") != "" {
			by = " by " + s("from")
			if s("role") != "" {
				by += " (" + s("role") + ")"
			}
		}
		fmt.Fprintf(cmdOut, "%s   %s▣ attached %s (%s, %v bytes)%s%s\n", who, amber, s("name"), s("mime"), p["size"], by, reset)
	case "approval":
		if s("action") == "tool" {
			fmt.Fprintf(cmdOut, "%s   %s? wants to run: %s — swbctl approve %s (or deny)%s\n", who, amber, s("detail"), s("id"), reset)
			break
		}
		if a := s("action"); a == "skill_save" || a == "skill_import" || a == "skill_delete" {
			verb := map[string]string{"skill_save": "save the skill", "skill_import": "install from GitHub the skill", "skill_delete": "delete the skill"}[a]
			fmt.Fprintf(cmdOut, "%s   %s? wants to %s /%s (%s) — read it, then swbctl approve %s (or deny)%s\n", who, amber, verb, visible(s("name")), visible(s("description")), s("id"), reset)
			if s("origin") != "" {
				fmt.Fprintf(cmdOut, "%s     %sfrom %s%s\n", who, dim, visible(s("origin")), reset)
			}
			if p["scripts"] == true {
				fmt.Fprintf(cmdOut, "%s     %sit has scripts: agents can run them in their containers%s\n", who, amber, reset)
			}
			if r := s("review"); r != "" {
				fmt.Fprintf(cmdOut, "%s     %sthe agent's review (its own words): %s%s\n", who, dim, visible(r), reset)
			}
			if fs, ok := p["findings"].([]any); ok {
				more, _ := p["findings_more"].(float64)
				for _, l := range findingLines(fs, int(more)) {
					fmt.Fprintf(cmdOut, "%s     %s%s%s\n", who, amber, l, reset)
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
					fmt.Fprintf(cmdOut, "%s     %s+ %s %.0f B%s%s\n", who, dim, visible(path), size, note, reset)
				}
			}
			if rm, ok := p["removed"].([]any); ok {
				for _, r := range rm {
					path, _ := r.(string)
					fmt.Fprintf(cmdOut, "%s     %s- %s (left out by the agent)%s\n", who, dim, visible(path), reset)
				}
			}
			for _, l := range strings.Split(strings.TrimRight(visible(s("body")), "\n"), "\n") {
				if l != "" {
					fmt.Fprintf(cmdOut, "%s     %s│ %s%s\n", who, dim, l, reset)
				}
			}
			break
		}
		if s("action") == "automation_save" {
			prop, _ := p["proposal"].(map[string]any)
			str := func(k string) string { v, _ := prop[k].(string); return visible(v) }
			verb := map[string]string{"create": "create", "edit": "change"}[s("op")]
			fmt.Fprintf(cmdOut, "%s   %s? wants to %s the automation %q: %s — read it, then swbctl approve %s (or deny)%s\n", who, amber, verb, str("name"), str("describe"), s("id"), reset)
			for _, l := range strings.Split(strings.TrimRight(str("task"), "\n"), "\n") {
				fmt.Fprintf(cmdOut, "%s     %s│ %s%s\n", who, dim, l, reset)
			}
			break
		}
		if s("action") == "workflow_save" { // (a chat from server 1.14)
			fmt.Fprintf(cmdOut, "%s   %sproposed a workflow (removed feature)%s\n", who, dim, reset)
			break
		}
		if s("action") == "bootstrap_save" { // an agent's bootstrap script: the diff against the current one
			verb := map[string]string{"create": "set", "edit": "change", "clear": "remove"}[s("op")]
			fmt.Fprintf(cmdOut, "%s   %s? wants to %s the bootstrap script (%s) — read it, then swbctl approve %s (or deny)%s\n", who, amber, verb, visible(s("reason")), s("id"), reset)
			if names, _ := p["build_secrets"].([]any); len(names) > 0 {
				fmt.Fprintf(cmdOut, "%s     %sit runs as root and can read the build secrets: %v%s\n", who, dim, names, reset)
			}
			for _, l := range strings.Split(strings.TrimRight(visible(s("diff")), "\n"), "\n") {
				fmt.Fprintf(cmdOut, "%s     %s│ %s%s\n", who, dim, l, reset)
			}
			break
		}
		if s("action") == "mcp_call" { // a connected tool's call: its exact arguments, one line
			args, _ := json.Marshal(p["args"])
			line := visible(string(args))
			if r := []rune(line); len(r) > 300 {
				line = string(r[:299]) + "…"
			}
			fmt.Fprintf(cmdOut, "%s   %s? wants to call %s %s with %s — swbctl approve %s [--always] (or deny)%s\n", who, amber, visible(s("server_name")), visible(s("tool")), line, s("id"), reset)
			break
		}
		what := map[string]string{"push_branch": "push", "open_pull_request": "open a PR for"}[s("action")]
		fmt.Fprintf(cmdOut, "%s   %s? wants to %s %s — swbctl approve %s (or deny)%s\n", who, amber, what, s("repo"), s("id"), reset)
	case "approval_resolved":
		outcome := ""
		if o, _ := p["outcome"].(string); o != "" && o != "declined" { // (a connected tool's call: how it ended)
			outcome = " · " + visible(o)
		}
		if p["approved"] == true {
			fmt.Fprintf(cmdOut, "%s   %s✓ approved%s%s\n", who, green, outcome, reset)
		} else {
			fmt.Fprintf(cmdOut, "%s   %s✗ declined%s\n", who, red, reset)
		}
	case "mcp_call": // a connected tool's call: no arguments, no result
		line := fmt.Sprintf("%s · %s · %v ms", visible(s("server_name")), visible(s("tool")), p["ms"])
		if o := s("outcome"); o != "ok" {
			line += " · " + visible(o)
		}
		if s("policy") == "automation" {
			line += " · ran without asking: this automation may"
		}
		fmt.Fprintf(cmdOut, "%s   %s⌁ %s%s\n", who, dim, line, reset)
	case "pushed":
		fmt.Fprintf(cmdOut, "%s   %s⇡ pushed %s to %s %s%s\n", who, green, s("branch"), s("repo"), s("url"), reset)
	case "pull_request":
		fmt.Fprintf(cmdOut, "%s   %s⇡ %s #%v: %s%s\n", who, green, strings.ReplaceAll(s("kind"), "_", " "), p["number"], s("url"), reset)
	case "warning":
		if e.ThreadID == "" {
			who = dim + "project" + reset
		}
		fmt.Fprintf(cmdOut, "%s   %swarning: %s%s\n", who, amber, s("message"), reset)
	case "question":
		fmt.Fprintf(cmdOut, "%s   %s? asks you (%s): %s%s\n", who, amber, s("id"), s("text"), reset)
	case "question_closed":
		why := map[string]string{"agent": "withdrawn by the agent", "coordinator": "closed by its coordinator", "stopped": "the chat was stopped",
			"done": "the chat was marked done", "ended": "the agent ended"}[s("by")]
		if s("reason") != "" {
			why += ": " + s("reason")
		}
		fmt.Fprintf(cmdOut, "%s   %s? question %s closed without an answer (%s)%s\n", who, dim, s("id"), why, reset)
	case "error":
		fmt.Fprintf(cmdOut, "%s   %serror: %s%s\n", who, red, s("message"), reset)
	case "egress_blocked":
		fmt.Fprintf(cmdOut, "%s   %snetwork blocked: %s — %s%s\n", who, red, s("host"), s("reason"), reset)
	case "build":
		fmt.Fprintf(cmdOut, "%s   image build: %s %s %s\n", dim+"project"+reset, s("status"), s("hash"), s("error"))
	case "run_finished":
		fmt.Fprintf(cmdOut, "%s   %sturn finished (%v)%s\n", who, dim, p["stop_reason"], reset)
	case "start_hook":
		fmt.Fprintf(cmdOut, "%s   %sstart hook ok=%v%s\n", who, dim, p["ok"], reset)
	case "handoff":
		fmt.Fprintf(cmdOut, "%s   %s⇆ model %s → %s%s\n", who, amber, s("from"), s("to"), reset)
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
	resp, err := stream(projectID, since)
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
				fmt.Fprintln(cmdOut, reset+"— done")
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

func lastEventID(projectID string) int64 {
	var r map[string]int64
	if call("GET", "/projects/"+projectID+"/last_event", nil, &r) != nil {
		return 0
	}
	return r["id"]
}

// printTree prints the chats under parent as a tree: id, title (an agent's role), status and
// model. The title column is as wide as the longest title, so a long one never runs into the
// status.
func printTree(ts []map[string]any, parent string, depth int) {
	sort.SliceStable(ts, func(i, j int) bool { return fmt.Sprint(ts[i]["created"]) < fmt.Sprint(ts[j]["created"]) })
	printTreeRows(ts, parent, depth, colWidth(14, ts, treeLabel))
}

func printTreeRows(ts []map[string]any, parent string, depth, w int) {
	for _, t := range ts {
		if fmt.Sprint(t["parent_id"]) != parent {
			continue
		}
		fmt.Fprintf(cmdOut, "%s%v  %-*v %-10v %v\n", strings.Repeat("  ", depth), t["id"], w, treeLabel(t), t["status"], t["model_id"])
		printTreeRows(ts, fmt.Sprint(t["id"]), depth+1, w)
	}
}

// colWidth is a list column's width: at least min, and as wide as its longest cell, so a long
// value never pushes the rest of its line out of line.
func colWidth[T any](min int, rows []T, cell func(T) any) int {
	for _, r := range rows {
		min = max(min, len([]rune(fmt.Sprint(cell(r)))))
	}
	return min
}

// treeLabel is what a chat is called in the tree: its title, or an agent's role.
func treeLabel(t map[string]any) any {
	if t["kind"] == "sub" {
		return t["role"]
	}
	return t["title"]
}

func getThread(id string) (map[string]any, error) {
	var r map[string]any
	if err := call("GET", "/threads/"+id, nil, &r); err != nil {
		return nil, err
	}
	t, _ := r["thread"].(map[string]any)
	return t, nil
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
