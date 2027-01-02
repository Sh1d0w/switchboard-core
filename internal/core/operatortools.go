package core

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/docs/site"
	"github.com/Sh1d0w/switchboard-core/internal/core/llm"
	"github.com/Sh1d0w/switchboard-core/internal/logring"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// ---------- Operator's tools ----------

// Every tool reads the server through a view: a struct of the fields Operator may see, never a
// record as it's stored (no key, token, environment value or prompt). Records are read by id
// or by index (a page, an event id), never searched: Operator finds a chat from the lists, not
// by what was said in it. Every tool reads every project; a result names each project (and chat)
// it shows in its refs, so a delete reaches it. What a tool returns is masked and scrubbed, then
// framed as untrusted data, in opCall.

// opArgs are a call's arguments.
type opArgs map[string]any

func (a opArgs) str(k string) string {
	v, _ := a[k].(string)
	return strings.TrimSpace(v)
}

// num is an integer argument (def when it's missing or isn't a number), within lo..hi.
func (a opArgs) num(k string, def, lo, hi int) int {
	n := def
	switch v := a[k].(type) {
	case float64:
		n = int(v)
	case string:
		if _, err := fmt.Sscan(v, &n); err != nil {
			n = def
		}
	}
	return min(max(n, lo), hi)
}

func (a opArgs) flag(k string) bool {
	v, _ := a[k].(bool)
	return v
}

// opResult is what a tool gives back: its view (text, or a value written as JSON), the line
// the apps show for the call, the projects and chats it read (their deletes reach it), or why it
// failed.
type opResult struct {
	view  any
	title string
	refs  []store.OpRef
	err   error
	// images the result shows the model beside its view (read_file)
	images []llm.Image
}

func opFail(format string, args ...any) opResult { return opResult{err: fmt.Errorf(format, args...)} }

// opCallCtx is one call: its turn, its conversation.
type opCallCtx struct {
	ctx context.Context
	e   *Engine
	t   *opTurnState
	c   *store.OpConversation
}

type opTool struct {
	name, title, desc string
	params            map[string]any
	required          []string
	run               func(*opCallCtx, opArgs) opResult
}

const (
	opPage      = 12000 // a transcript's or a document's page, in characters
	opListPage  = 50    // rows a list gives at a time
	opTreeMax   = 100   // agents agent_tree shows
	opInboxBody = 300   // a question's text in waiting_on_you, in characters
)

func opInt(desc string) map[string]any { return map[string]any{"type": "integer", "description": desc} }

func opBool(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}

func opEnum(desc string, values ...string) map[string]any {
	return map[string]any{"type": "string", "enum": values, "description": desc}
}

// opProjectArg: the project argument a tool needs, opProjectFilter one that narrows a list.
var (
	opProjectArg    = str("The project's id (pj_…)")
	opProjectFilter = str("Only this project's (its id, pj_…); left out: every project's")
)

// opTools are every tool, in the order the model is given them. (A func, not a variable: a
// tool's run reaches back to the table through opProposalHelp's kinds.)
func opTools() []opTool {
	return []opTool{
		{name: "health_check", title: "Health check", desc: "Check the server's health: the server, machines, models, agents, automations and backups, each ok, warn or bad with a line on why. The user sees the result as a card. Start here when something seems wrong.",
			run: opHealthCheck},
		{name: "server_log", title: "Server log", desc: "Read the server's log, newest lines last (masked). Narrow it with grep (any case); page back with before (the first line's seq).",
			params: map[string]any{"lines": opInt("How many lines (default 100, at most 300)"), "grep": str("Only lines holding this text"), "before": opInt("Only lines older than this seq (the previous page's first)")},
			run:    opServerLog},
		{name: "list_chats", title: "List chats", desc: "List chats with their status, kind, model and when they last changed, newest first, a page at a time.",
			params: map[string]any{"project": opProjectFilter, "status": opEnum("Only chats in this state", "idle", "starting", "running", "done", "stopped", "error"),
				"archived": opBool("Include archived chats"), "page": opInt("The page, from 1")},
			run: opListChats},
		{name: "chat_info", title: "Chat", desc: "One chat's record: its state, model, effort, machine, where its start is, whether it waits for its model, its open questions and its agents.",
			params: map[string]any{"chat": str("The chat's id (t…)")}, required: []string{"chat"}, run: opChatInfo},
		{name: "read_transcript", title: "Read transcript", desc: "Read a chat's transcript, a page (about 12,000 characters) at a time: from the start (from 0), from an event id (the previous page's next), or its last page (last true). Tool output is clipped; reasoning is left out.",
			params: map[string]any{"chat": str("The chat's id (t…)"), "from": opInt("Events after this id (0: from the start)"), "last": opBool("The last page instead")}, required: []string{"chat"},
			run: opReadTranscript},
		{name: "chat_commands", title: "Chat commands", desc: "The shell commands a chat's agent ran, newest first, about 12,000 characters a page: when, how long, how each ended, the command. Reported from inside the chat's container. With before (the last line's #id): older ones.",
			params: map[string]any{"chat": str("The chat's id (t…)"), "find": str("Only commands holding this text"), "failed": opBool("Only those that failed"), "before": opInt("Only commands before this id")}, required: []string{"chat"},
			run: opChatCommands},
		{name: "chat_network", title: "Chat network", desc: "The hosts a chat reached or was refused, latest first: from where (its container, browser, Android device or Docker), when, connections, bytes, outcome. Recorded outside its container; hosts only, never pages. Model requests, connected tools, web search and pushes run on the server and aren't in it.",
			params: map[string]any{"chat": str("The chat's id (t…)"), "find": str("Only hosts holding this text"), "failed": opBool("Only hosts refused or failed"), "page": opInt("The page, from 1")}, required: []string{"chat"},
			run: opChatNetwork},
		{name: "chat_stats", title: "Chat stats", desc: "A chat's context use and speed: tokens in its context, its model's limit, tokens per second, time to first token, compactions.",
			params: map[string]any{"chat": str("The chat's id (t…)")}, required: []string{"chat"}, run: opChatStats},
		{name: "chat_build_log", title: "Build log", desc: "The image build of a chat's most recent start, or of a bootstrap script it proposed: how it ended, which step a failed build died at, the steps' times, its exit status, and the build's log (secrets masked), about 12,000 characters a page, oldest kept line first (page 1; a long log keeps only its end). A start that reused the project's image recorded no build.",
			params:   map[string]any{"chat": str("The chat's id (t…)"), "page": opInt("The page of the log, from 1 (oldest kept line first)")},
			required: []string{"chat"}, run: opChatBuildLog},
		{name: "agent_tree", title: "Agents", desc: "The agents a chat started, and theirs, with their state, role and model.",
			params: map[string]any{"chat": str("The chat's id (t…)")}, required: []string{"chat"}, run: opAgentTree},
		{name: "list_providers", title: "Providers", desc: "The providers models come from: kind, host, whether requests stay on this computer or network, and how many models each has. Keys are never shown.",
			run: opListProviders},
		{name: "list_models", title: "Models", desc: "The models: display name, provider, what they can do (tools, images, reasoning, efforts), context size, prices (USD per million tokens), whether a self-hosted one was tested.",
			params: map[string]any{"provider": str("Only this provider's (its id)")}, run: opListModels},
		{name: "test_model", title: "Test model", desc: "Test a model now (at most once a turn): a short request that checks it answers and calls tools. It costs a little.",
			params: map[string]any{"model": str("The model's id")}, required: []string{"model"}, run: opTestModel},
		{name: "list_projects", title: "Projects", desc: "The projects, with their default models and how many chats run.",
			run: opListProjects},
		{name: "project_settings", title: "Project settings", desc: "A project's settings: models, effort, stage agents (planner, advisor, tester, reviewer), network and allow list, permission mode, machine labels (its chats start only on a machine that carries ALL of them; none: any machine), Docker, Android and the browser for agents, repositories, and its variables' names (never their values).",
			params: map[string]any{"project": opProjectArg}, required: []string{"project"}, run: opProjectSettings},
		{name: "project_memory", title: "Project memory", desc: "A project's memory: its files (no file given), or one file, a page at a time.",
			params: map[string]any{"project": opProjectArg, "file": str("A file from the list"), "page": opInt("The page, from 1")}, required: []string{"project"}, run: opProjectMemory},
		{name: "project_bootstrap", title: "Bootstrap script", desc: "Read the project's bootstrap script (the image every chat starts from is built from it), the image's build state, the names of its build secrets and environment variables, and the end of its last build's log. The script is a page (about 12,000 characters) at a time. Changing it is a proposal only: project_bootstrap_save.",
			params: map[string]any{"project": opProjectArg, "part": opInt("The part of the script, from 1")}, required: []string{"project"}, run: opProjectBootstrap},
		{name: "project_bootstrap_save", title: "Propose bootstrap script", desc: "Propose a new bootstrap script for the project: the WHOLE script, which replaces the current one (read it first with project_bootstrap). Only when the user asks you to set, change or fix it. The user sees it as a diff, in a chat of the project (the one you name, else its most recently used), and approves or declines it there: the proposal lands only once the user approves it — then the image is built from it and, if that build succeeds, the script is saved (a failing script never replaces a working one), and the chat is told how it went. An empty script with clear=true removes it (chats then use the base image).",
			params: map[string]any{"project": opProjectArg,
				"script": str("The complete new script, as it goes in the settings: no shebang (Switchboard adds `#!/usr/bin/env bash` and `set -euo pipefail`), one command per line, no secrets"),
				"reason": str("One line: what the user asked for, or what this changes"),
				"notes":  str("Optional: what the user should add in Project settings themselves (build secrets, environment variables, a start hook)"),
				"clear":  map[string]any{"type": "boolean", "description": "true with an empty script: remove the bootstrap script"},
				"chat":   str("The chat the approval card shows in and hears the build's outcome from (t…); left out: the project's most recently used chat")},
			required: []string{"project", "script"}, run: opProjectBootstrapSave},
		{name: "list_machines", title: "Machines", desc: "The machines chats run on: online or not, draining, capacity, chats running (orchestrators apart: they take no capacity), labels, CPUs, memory, free disk, whether one is out of date. A project with machine labels starts its chats only on a machine that carries ALL of its labels: to let it use either of two machines, both need one label in common, and the project that label alone.",
			run: opListMachines},
		{name: "machine_usage", title: "Machine usage", desc: "A machine's CPU, memory, disks and Docker right now.",
			params: map[string]any{"machine": str("The machine's id")}, required: []string{"machine"}, run: opMachineUsage},
		{name: "machine_storage", title: "Machine storage", desc: "What takes a machine's disk: images, build cache, projects' workspaces, chats, and what can be reclaimed.",
			params: map[string]any{"machine": str("The machine's id")}, required: []string{"machine"}, run: opMachineStorage},
		{name: "list_automations", title: "Automations", desc: "Automations: when they run, on what model, whether they're on, and their last run.",
			params: map[string]any{"project": opProjectFilter}, run: opListAutomations},
		{name: "automation_runs", title: "Automation runs", desc: "An automation's recent runs, newest first: when, how it ended, its chat, its error.",
			params: map[string]any{"automation": str("The automation's id"), "limit": opInt("How many (default 10, at most 30)")}, required: []string{"automation"}, run: opAutomationRuns},
		{name: "usage_report", title: "Usage", desc: "Tokens and cost by project and model over the last days (Operator's own as its own row).",
			params: map[string]any{"days": opInt("Days back (default 7, at most 90)")}, run: opUsageReport},
		{name: "waiting_on_you", title: "Waiting on you", desc: "What waits for the user: agents' questions (with their text and options: the id answers one with propose) and approvals, and your own proposals not answered yet.",
			params: map[string]any{"project": opProjectFilter}, run: opWaitingOnYou},
		{name: "docs", title: "User guide", desc: "Switchboard's user guide: its pages (no page given), pages whose text holds find, or a page, 12,000 characters at a time. Answer how-to questions from it.",
			params: map[string]any{"page": str("A page's path, e.g. concepts/operator.md"), "find": str("A word or phrase to look for"), "part": opInt("The part, from 1")}, run: opDocs},
		{name: "backup_status", title: "Backups", desc: "Whether backups are set up and on, when they run, the last success and failure, and one under way.",
			run: opBackupStatus},
		{name: "network_mode", title: "Network", desc: "How the server is reached: local, Tailscale, a mesh network or a proxy, and its addresses.",
			run: opNetworkMode},
		{name: "list_feed", title: "Feed", desc: "A project's feed, newest first: titles, kinds and states (read an item with read_feed_item).",
			params: map[string]any{"project": opProjectArg, "unread": opBool("Only unread items")}, required: []string{"project"}, run: opListFeed},
		{name: "read_feed_item", title: "Read feed item", desc: "One feed item, whole.",
			params: map[string]any{"item": str("The item's id (fi_…)")}, required: []string{"item"}, run: opReadFeedItem},
		{name: "feed_post", title: "Post to feed", desc: fmt.Sprintf("Post one short item to a project's feed, as Operator (at most %d a turn): a note, a reminder, a list. Plain text only: no link, URL, domain name, email address or HTML of any kind. Posting with the same key replaces your earlier item.", opMaxPosts),
			params: map[string]any{"project": opProjectArg,
				"kind":     opEnum("note: one thing to know. list: a set of things. reminder: a due time. digest: what changed. alert: something needs a look.", "note", "list", "reminder", "digest", "alert"),
				"title":    str("One line of plain text, at most 120 characters"),
				"body":     str("Plain text or simple markdown (lists, tables, emphasis), at most 8 KB, no links"),
				"severity": opEnum("Alerts only", "info", "attention", "urgent"),
				"labels":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "At most 6 tags, each at most 24 characters"},
				"key":      str("Optional: a stable key (a-z, 0-9, . _ / -) so posting again replaces the item"),
				"due":      str("Reminders only: \"YYYY-MM-DD HH:MM\""),
				"tz":       str("Reminders only: the time zone name, e.g. Europe/Berlin (default: the server's)")}, required: []string{"project", "kind", "title"},
			run: opFeedPost},
		{name: "feed_dismiss", title: "Dismiss feed item", desc: "Dismiss one of your own feed items (by its id or the key you posted it with).",
			params: map[string]any{"project": opProjectArg, "item": str("The item's id (fi_…) or key")}, required: []string{"project", "item"}, run: opFeedDismiss},
		{name: "read_file", title: "Read file", desc: "Read a file the user attached to this conversation: the text of a text file, a PDF, a Word or a PowerPoint document, about 12,000 characters a page; an image is shown to you again, when you can see images. With no file: the list of the files attached so far. It reads nothing else: no file of the server, of a project or of a chat.",
			params: map[string]any{"file": str("The file's id (f_…) or its name"), "page": opInt("The page, from 1")}, run: opReadFile},
		{name: "propose", title: "Propose", desc: "Propose a change for the user to approve or deny: it shows as a card with the change as the server will apply it. Nothing changes until the user approves, and you can't approve it. At most " + strconv.Itoa(opMaxWaiting) + " of yours wait at a time. Kinds and their fields: " + opProposalHelp(),
			params: map[string]any{"kind": opEnum("The kind of change", opProposable()...),
				"target": str("What it changes: a model id, project id (pj_…), machine id, automation id, chat id (t…) or question id (from waiting_on_you), as the kind says"),
				"value":  str("The new value, as the kind says: text, a number, or an object or list written as JSON"),
				"note":   str("Why, in one line of plain text (at most 200 characters): shown on the card as yours")}, required: []string{"kind", "target", "note"},
			run: opPropose},
	}
}

// opToolByName is a tool.
func opToolByName(name string) (opTool, bool) {
	for _, t := range opTools() {
		if t.name == name {
			return t, true
		}
	}
	return opTool{}, false
}

// opToolTitle is the line for a call of a tool there isn't.
func opToolTitle(name string) string { return "Unknown tool · " + clip(oneLine(name, 200), 40) }

// opToolDefs are the tools as the model is given them.
func opToolDefs() []llm.Tool {
	var out []llm.Tool
	for _, t := range opTools() {
		params := t.params
		if params == nil {
			params = map[string]any{}
		}
		schema, _ := json.Marshal(obj(params, t.required...))
		out = append(out, llm.Tool{Name: t.name, Description: t.desc, Schema: schema})
	}
	return out
}

// opToolsTokens is about what the tools' definitions take of the context.
func opToolsTokens() int64 {
	var n int64
	for _, t := range opToolDefs() {
		n += estimateTokensText(t.Name+t.Description+string(t.Schema)) + 8
	}
	return n
}

// ---------- what a call is about ----------

// project is the project a call names.
func (c *opCallCtx) project(a opArgs) (*store.Project, error) {
	id := a.str("project")
	if id == "" {
		return nil, errors.New("name the project (its id, pj_…, from list_projects)")
	}
	p, err := c.e.st.Project(id)
	if err != nil {
		return nil, fmt.Errorf("no project %q", id)
	}
	return p, nil
}

// optionalProject is the project a call is limited to ("" every project).
func (c *opCallCtx) optionalProject(a opArgs) (string, error) {
	if a.str("project") == "" {
		return "", nil
	}
	p, err := c.project(a)
	if err != nil {
		return "", err
	}
	return p.ID, nil
}

// chat is the chat a call names.
func (c *opCallCtx) chat(id string) (*store.Thread, error) {
	if id == "" {
		return nil, errors.New("name the chat (its id, t…, from list_chats)")
	}
	t, err := c.e.st.Thread(id)
	if err != nil {
		return nil, fmt.Errorf("no chat %q", id)
	}
	return t, nil
}

func opChatRef(t *store.Thread) []store.OpRef {
	return []store.OpRef{{ProjectID: t.ProjectID, ChatID: t.ID}}
}

func opProjectRef(id string) []store.OpRef { return []store.OpRef{{ProjectID: id}} }

// opProjectRefs is a ref for each project a result shows.
type opProjectRefs map[string]bool

func (r opProjectRefs) refs() []store.OpRef {
	var out []store.OpRef
	for _, id := range slices.Sorted(maps.Keys(r)) {
		if id != "" {
			out = append(out, store.OpRef{ProjectID: id})
		}
	}
	return out
}

// opTime writes a time for the model: the server's local time, to the minute.
func opTime(ms int64) string {
	if ms <= 0 {
		return ""
	}
	return time.UnixMilli(ms).Local().Format("2006-01-02 15:04")
}

// opGB writes bytes in GB.
func opGB(b uint64) string { return fmt.Sprintf("%.1f GB", float64(b)/(1<<30)) }

// ---------- health ----------

// opArea is one area of a health check.
type opArea struct {
	Area  string `json:"area"`
	Level string `json:"level"` // ok | warn | bad
	Text  string `json:"text"`
}

func opHealthCheck(c *opCallCtx, _ opArgs) opResult {
	began := time.Now()
	e := c.e
	automations, failing := e.opHealthAutomations()
	areas := []opArea{e.opHealthServer(), e.opHealthMachines(), e.opHealthModels(), e.opHealthAgents(), automations, e.opHealthBackups()}
	took := time.Since(began).Milliseconds()
	e.opEmit(c.c.ID, c.c.Scope, "op_health", map[string]any{"areas": areas, "took_ms": took}, false, failing...)
	return opResult{view: map[string]any{"areas": areas, "note": "The user sees this as a health card."}, refs: failing}
}

func (e *Engine) opHealthServer() opArea {
	lines, _ := e.Log().Lines(logring.Query{N: logring.MaxLines})
	since := time.Now().Add(-time.Hour).UnixMilli()
	errs := 0
	for _, l := range lines {
		if l.TS >= since && opErrorLine(l.Text) {
			errs++
		}
	}
	a := opArea{Area: "server", Level: "ok", Text: "Version " + Build}
	if errs > 0 {
		a.Level = "warn"
		a.Text += fmt.Sprintf("; %d error lines in the log in the last hour", errs)
	}
	return a
}

// opErrorLine: a log line that reports a failure.
func opErrorLine(s string) bool {
	s = strings.ToLower(s)
	return strings.Contains(s, "error") || strings.Contains(s, "failed") || strings.Contains(s, "panic")
}

func (e *Engine) opHealthMachines() opArea {
	ms, err := e.Machines()
	if err != nil {
		return opArea{Area: "machines", Level: "bad", Text: "The machines couldn't be read: " + err.Error()}
	}
	var offline, low, outdated []string
	running := 0
	for _, m := range ms {
		running += m.Running + m.Orchestrators
		if !m.Online && m.State != "draining" {
			offline = append(offline, m.Name)
		}
		if m.Disk != nil && m.Disk.Low {
			low = append(low, m.Name)
		}
		if m.Outdated != nil {
			outdated = append(outdated, m.Name)
		}
	}
	a := opArea{Area: "machines", Level: "ok", Text: fmt.Sprintf("%d machines, %d active chats", len(ms), running)}
	var issues []string
	if len(offline) > 0 {
		issues = append(issues, "offline: "+strings.Join(offline, ", "))
	}
	if len(low) > 0 {
		issues = append(issues, "low on disk: "+strings.Join(low, ", "))
	}
	if len(outdated) > 0 {
		issues = append(issues, "out of date: "+strings.Join(outdated, ", "))
	}
	if len(issues) > 0 {
		a.Level, a.Text = "warn", a.Text+"; "+strings.Join(issues, "; ")
		if len(offline) == len(ms) {
			a.Level = "bad"
		}
	}
	return a
}

func (e *Engine) opHealthModels() opArea {
	ms, err := e.st.Models()
	if err != nil {
		return opArea{Area: "models", Level: "bad", Text: "The models couldn't be read: " + err.Error()}
	}
	untested := 0
	for _, m := range ms {
		if m.Untested {
			untested++
		}
	}
	ts, _ := e.st.Threads("")
	waiting := 0
	for _, t := range ts {
		if e.ModelWaitOf(t.ID) != nil {
			waiting++
		}
	}
	a := opArea{Area: "models", Level: "ok", Text: fmt.Sprintf("%d models", len(ms))}
	switch {
	case len(ms) == 0:
		a.Level, a.Text = "bad", "No models: add a provider in Settings → Models"
	case waiting > 0:
		a.Level, a.Text = "warn", a.Text+fmt.Sprintf("; %d chats wait for a model that can't be reached", waiting)
	case untested > 0:
		a.Text += fmt.Sprintf("; %d self-hosted not tested yet", untested)
	}
	return a
}

func (e *Engine) opHealthAgents() opArea {
	ts, err := e.st.Threads("")
	if err != nil {
		return opArea{Area: "agents", Level: "bad", Text: "The chats couldn't be read: " + err.Error()}
	}
	var running, failed, stuck int
	slow := time.Now().Add(-10 * time.Minute).UnixMilli()
	mail, _ := e.st.PendingMailCounts()
	waiting := 0 // chats with messages they can't take: no machine to run them on
	fits := map[string]bool{}
	for _, t := range ts {
		if t.Archived {
			continue
		}
		if mail[t.ID] > 0 && t.Status != "running" && t.Status != "starting" && t.Status != "error" && e.opWaitsForMachine(&t, fits) {
			waiting++
		}
		switch t.Status {
		case "running":
			running++
		case "error":
			failed++
		case "starting":
			if ph := e.StartPhaseOf(t.ID); ph != nil && ph.Began > 0 && ph.Began < slow {
				stuck++
			}
		}
	}
	a := opArea{Area: "agents", Level: "ok", Text: fmt.Sprintf("%d running", running)}
	if failed > 0 || stuck > 0 {
		a.Level = "warn"
		if failed > 0 {
			a.Text += fmt.Sprintf("; %d ended with an error", failed)
		}
		if stuck > 0 {
			a.Text += fmt.Sprintf("; %d starting for over 10 minutes", stuck)
		}
	}
	if n := waiting; n > 0 { // (a message sent, and nothing running it: "0 running" alone would read as fine)
		a.Level = "warn"
		// The count only, never the chats' titles: an agent or its model can write a title, and the
		// card's "look into it" sends this line to Operator as the user's own message.
		verb := "chat waits"
		if n > 1 {
			verb = "chats wait"
		}
		a.Text += fmt.Sprintf("; %d %s for a machine, with messages not delivered", n, verb)
	}
	return a
}

// opWaitsForMachine: the chat can't run now for want of a machine: the one it lives on is
// offline, or, for a chat not placed yet, no online machine carries all of its project's labels
// (placement's rule). fits keeps a project's answer for the chats after it.
func (e *Engine) opWaitsForMachine(t *store.Thread, fits map[string]bool) bool {
	if t.MachineID != "" {
		return !e.machineOnline(t.MachineID)
	}
	if ok, known := fits[t.ProjectID]; known {
		return !ok
	}
	p, err := e.st.Project(t.ProjectID)
	ms, err2 := e.st.Machines()
	ok := err != nil || err2 != nil || len(ms) == 0 // (unknown, or no machines at all: this computer runs them)
	for _, m := range ms {
		ok = ok || m.State == "active" && hasLabels(m.Labels, p.MachineLabels) && e.machineOnline(m.ID)
	}
	fits[t.ProjectID] = ok
	return !ok
}

// opHealthAutomations: with the projects whose automations it names.
func (e *Engine) opHealthAutomations() (opArea, []store.OpRef) {
	xs, err := e.Automations("")
	if err != nil {
		return opArea{Area: "automations", Level: "bad", Text: "The automations couldn't be read: " + err.Error()}, nil
	}
	on, failing, of := 0, []string{}, opProjectRefs{}
	for _, x := range xs {
		if !x.Enabled {
			continue
		}
		on++
		if x.Failing {
			failing, of[x.ProjectID] = append(failing, x.Name), true
		}
	}
	a := opArea{Area: "automations", Level: "ok", Text: fmt.Sprintf("%d on", on)}
	if len(failing) > 0 {
		a.Level, a.Text = "warn", a.Text+"; last run failed: "+strings.Join(failing, ", ")
	}
	return a, of.refs()
}

func (e *Engine) opHealthBackups() opArea {
	b, err := e.Backups()
	if err != nil {
		return opArea{Area: "backups", Level: "bad", Text: "The backup settings couldn't be read: " + err.Error()}
	}
	st := b.Status
	switch {
	case !b.Settings.Configured || !b.Settings.Enabled:
		return opArea{Area: "backups", Level: "warn", Text: "Backups aren't set up (Settings → Backups)"}
	case st.LastFailure != nil && (st.LastSuccess == nil || st.LastFailure.At > st.LastSuccess.At):
		return opArea{Area: "backups", Level: "bad", Text: "The last backup failed (" + opTime(st.LastFailure.At) + "): " + clip(st.LastFailure.Error, 160)}
	case st.LastSuccess == nil:
		return opArea{Area: "backups", Level: "warn", Text: "No backup has succeeded yet"}
	case b.Settings.Daily && time.Since(time.UnixMilli(st.LastSuccess.At)) > 48*time.Hour:
		return opArea{Area: "backups", Level: "warn", Text: "The last backup is from " + opTime(st.LastSuccess.At)}
	}
	return opArea{Area: "backups", Level: "ok", Text: "Last backup " + opTime(st.LastSuccess.At)}
}

// ---------- the log ----------

func opServerLog(c *opCallCtx, a opArgs) opResult {
	lines, more := c.e.Log().Lines(logring.Query{N: a.num("lines", 100, 1, 300), Grep: a.str("grep"), Before: uint64(a.num("before", 0, 0, 1<<62))})
	var b strings.Builder
	for _, l := range lines {
		fmt.Fprintf(&b, "%d %s %s\n", l.Seq, time.UnixMilli(l.TS).Local().Format("01-02 15:04:05"), l.Text)
	}
	if more && len(lines) > 0 {
		fmt.Fprintf(&b, "(older lines match too: before=%d)\n", lines[0].Seq)
	}
	if len(lines) == 0 {
		b.WriteString("(no lines)")
	}
	title := "Server log"
	if g := a.str("grep"); g != "" {
		title += " · " + clip(oneLine(g, 200), 40)
	}
	of := opProjectRefs{} // (any project's text may be in the log)
	if ps, err := c.e.st.Projects(); err == nil {
		for _, p := range ps {
			of[p.ID] = true
		}
	}
	return opResult{view: b.String(), title: title, refs: of.refs()}
}

// ---------- chats ----------

type opChatRow struct {
	ID       string `json:"id"`
	Project  string `json:"project,omitempty"`
	Title    string `json:"title"`
	Kind     string `json:"kind"`
	Role     string `json:"role,omitempty"`
	Status   string `json:"status"`
	Model    string `json:"model"`
	Parent   string `json:"parent,omitempty"`
	Archived bool   `json:"archived,omitempty"`
	Updated  string `json:"updated"`
}

func opChatRowOf(t *store.Thread, project string) opChatRow {
	return opChatRow{ID: t.ID, Project: project, Title: clip(t.Title, 100), Kind: t.Kind, Role: t.Role, Status: t.Status,
		Model: t.ModelID, Parent: t.ParentID, Archived: t.Archived, Updated: opTime(t.Updated)}
}

func opListChats(c *opCallCtx, a opArgs) opResult {
	pid, err := c.optionalProject(a)
	if err != nil {
		return opResult{err: err}
	}
	ts, err := c.e.st.Threads(pid)
	if err != nil {
		return opResult{err: err}
	}
	status, archived := a.str("status"), a.flag("archived")
	ts = slices.DeleteFunc(ts, func(t store.Thread) bool {
		return (t.Archived && !archived) || (status != "" && t.Status != status) || t.Consult != ""
	})
	sort.SliceStable(ts, func(i, j int) bool { return ts[i].Updated > ts[j].Updated })
	page := a.num("page", 1, 1, 1000)
	from := (page - 1) * opListPage
	rows := []opChatRow{}
	names := map[string]string{}
	of := opProjectRefs{pid: true}
	for i := from; i < len(ts) && i < from+opListPage; i++ {
		name := ""
		of[ts[i].ProjectID] = true
		if pid == "" {
			if _, ok := names[ts[i].ProjectID]; !ok {
				names[ts[i].ProjectID] = c.e.projectLabel(ts[i].ProjectID) + " (" + ts[i].ProjectID + ")"
			}
			name = names[ts[i].ProjectID]
		}
		rows = append(rows, opChatRowOf(&ts[i], name))
	}
	out := map[string]any{"chats": rows, "total": len(ts), "page": page}
	if from+opListPage < len(ts) {
		out["next_page"] = page + 1
	}
	title := "List chats"
	if pid != "" {
		title += " · " + c.e.projectLabel(pid)
	}
	return opResult{view: out, title: title, refs: of.refs()}
}

type opChatView struct {
	opChatRow
	ProjectName string                  `json:"project_name"`
	Effort      string                  `json:"effort,omitempty"`
	Branch      string                  `json:"branch,omitempty"`
	Machine     string                  `json:"machine,omitempty"`
	Created     string                  `json:"created"`
	DoneBy      string                  `json:"done_by,omitempty"`
	Automation  string                  `json:"automation,omitempty"`
	Starting    *StartPhase             `json:"starting,omitempty"`
	ModelWait   *store.ModelWait        `json:"waiting_for_model,omitempty"`
	Questions   int                     `json:"open_questions"`
	Agents      map[string]int          `json:"agents,omitempty"` // by state
	Resources   []store.ResourceSummary `json:"resources,omitempty"`
}

func opChatInfo(c *opCallCtx, a opArgs) opResult {
	t, err := c.chat(a.str("chat"))
	if err != nil {
		return opResult{err: err}
	}
	e := c.e
	v := opChatView{opChatRow: opChatRowOf(t, t.ProjectID), ProjectName: e.projectLabel(t.ProjectID), Effort: t.Effort, Branch: t.Branch,
		Created: opTime(t.Created), DoneBy: t.DoneBy, Automation: t.Automation, Starting: e.StartPhaseOf(t.ID), ModelWait: e.ModelWaitOf(t.ID)}
	if m, err := e.st.Machine(t.MachineID); err == nil {
		v.Machine = m.Name + " (" + m.ID + ")"
	}
	if qs, err := e.st.OpenQuestions(t.ID); err == nil {
		v.Questions = len(qs)
	}
	if kids, err := e.st.Children(t.ID); err == nil && len(kids) > 0 {
		v.Agents = map[string]int{}
		for _, k := range kids {
			v.Agents[k.Status]++
		}
	}
	v.Resources = e.ResourceSummary(t.ID)
	return opResult{view: v, title: "Chat · " + opChatName(t), refs: opChatRef(t)}
}

// opChatName names a chat on a tool call's line.
func opChatName(t *store.Thread) string {
	if t.Title != "" {
		return clip(oneLine(t.Title, 200), 50)
	}
	return t.ID
}

// opBuildStep is one step of a build, as chat_build_log reads it from the build's own lines.
type opBuildStep struct {
	Step   int     `json:"step"`             // docker's step number ("#N …" in the log)
	TookS  float64 `json:"took_s"`           // seconds it took, read from the log's elapsed times
	Lines  int     `json:"lines"`            // log lines it wrote
	Failed bool    `json:"failed,omitempty"` // the step a failed build died at (the last its log reached)
	Error  string  `json:"error,omitempty"`  // the ERROR line it wrote, when one
}

// opBuildLogView is chat_build_log's result: the attempt's record, the steps, and one page of
// the log.
type opBuildLogView struct {
	Attempt   string        `json:"attempt"`
	Status    string        `json:"status"` // running | built | failed | interrupted
	Machine   string        `json:"machine,omitempty"`
	Started   string        `json:"started"`
	Ended     string        `json:"ended,omitempty"`
	Seconds   int           `json:"seconds,omitempty"`
	Error     string        `json:"error,omitempty"`
	ExitCode  int           `json:"exit_code,omitempty"`
	Steps     []opBuildStep `json:"steps,omitempty"`
	StepsNote string        `json:"steps_note,omitempty"`
	Note      string        `json:"note,omitempty"`
	Page      int           `json:"page"`
	Pages     int           `json:"pages"`
	Log       string        `json:"log"`
}

// opBuildLogStepsMax: steps a view lists (the last ones, a failed build's among them).
const opBuildLogStepsMax = 40

func opChatBuildLog(c *opCallCtx, a opArgs) opResult {
	t, err := c.chat(a.str("chat"))
	if err != nil {
		return opResult{err: err}
	}
	title := "Build log · " + opChatName(t)
	at, err := c.e.st.LastBuildAttempt(t.ID)
	if err != nil {
		return opResult{view: "This chat has no recorded image build: its most recent start reused the project's image, or built none.", title: title, refs: opChatRef(t)}
	}
	// (the log masked whole, before paging: a secret split across lines can't survive a cut)
	out := c.e.maskText(at.ProjectID, at.Output)
	steps := parseBuildSteps(out, at.Status == "failed")
	v := opBuildLogView{Attempt: at.ID, Status: at.Status, Machine: at.MachineName, Started: opTime(at.Started),
		Ended: opTime(at.Ended), Seconds: at.Seconds, Error: clip(at.Error, 1200), ExitCode: buildExitStatus(at.Error),
		Page: a.num("page", 1, 1, 100000), Pages: max(1, (len(out)+opPage-1)/opPage)}
	if at.Machine == store.LocalMachine || (at.Machine == "" && at.MachineName == "") {
		v.Machine = "this computer"
	}
	if len(steps) > opBuildLogStepsMax { // (the last ones: a failed build's is the last, and the early ones' times are in the log)
		v.StepsNote = fmt.Sprintf("the last %d of %d steps (earlier ones are in the log)", opBuildLogStepsMax, len(steps))
		steps = steps[len(steps)-opBuildLogStepsMax:]
	}
	for _, s := range steps {
		v.Steps = append(v.Steps, opBuildStep{Step: s.Step, TookS: s.Took, Lines: s.Lines, Failed: s.Failed, Error: clip(s.ErrText, 300)})
	}
	switch {
	case at.Status == "running":
		v.Note = "The build is still running: the log is what it has written so far."
	case at.Status == "built" && at.OutputTotal == 0:
		v.Note = "No build ran: the image was already there (this start or proposal needed no build)."
	case at.OutputTotal > len(at.Output):
		v.Note = fmt.Sprintf("Only the end of the log is kept: the build wrote %d KB in all.", (at.OutputTotal+1023)/1024)
	}
	if v.Page <= v.Pages {
		from := (v.Page - 1) * opPage
		to := min(len(out), from+opPage)
		for from > 0 && from < len(out) && !utf8.RuneStart(out[from]) {
			from--
		}
		for to < len(out) && !utf8.RuneStart(out[to]) {
			to--
		}
		v.Log = out[from:to]
	} else {
		v.Log = fmt.Sprintf("(the log has %d pages)", v.Pages)
	}
	return opResult{view: v, title: title, refs: opChatRef(t)}
}

func opChatStats(c *opCallCtx, a opArgs) opResult {
	t, err := c.chat(a.str("chat"))
	if err != nil {
		return opResult{err: err}
	}
	s, ok := c.e.Stats(t.ID)
	if !ok {
		return opResult{view: "No steps recorded for this chat since the server started.", title: "Chat stats · " + opChatName(t), refs: opChatRef(t)}
	}
	v := struct {
		Model       string  `json:"model"`
		Context     int64   `json:"context_tokens"`
		Limit       int     `json:"context_limit"`
		Known       bool    `json:"limit_known"`
		Output      int64   `json:"last_output_tokens"`
		TPS         float64 `json:"tokens_per_second"`
		TTFT        int64   `json:"time_to_first_token_ms"`
		Compactions int     `json:"compactions"`
		CompactAt   int     `json:"compacts_at,omitempty"`
	}{s.Model, s.Context, s.Limit, s.Known, s.Output, s.TPS, s.TTFT, s.Compact, s.CompactAt}
	return opResult{view: v, title: "Chat stats · " + opChatName(t), refs: opChatRef(t)}
}

type opTreeNode struct {
	ID     string        `json:"id"`
	Role   string        `json:"role,omitempty"`
	Title  string        `json:"title"`
	Status string        `json:"status"`
	Model  string        `json:"model"`
	Agents []*opTreeNode `json:"agents,omitempty"`
}

func opAgentTree(c *opCallCtx, a opArgs) opResult {
	t, err := c.chat(a.str("chat"))
	if err != nil {
		return opResult{err: err}
	}
	n := 0
	var walk func(t *store.Thread, depth int) *opTreeNode
	walk = func(t *store.Thread, depth int) *opTreeNode {
		n++
		node := &opTreeNode{ID: t.ID, Role: t.Role, Title: clip(t.Title, 80), Status: t.Status, Model: t.ModelID}
		if depth >= 6 {
			return node
		}
		kids, _ := c.e.st.Children(t.ID)
		for i := range kids {
			if n >= opTreeMax {
				break
			}
			node.Agents = append(node.Agents, walk(&kids[i], depth+1))
		}
		return node
	}
	root := walk(t, 0)
	out := map[string]any{"tree": root}
	if n >= opTreeMax {
		out["note"] = fmt.Sprintf("Only the first %d agents are shown.", opTreeMax)
	}
	return opResult{view: out, title: "Agents · " + opChatName(t), refs: opChatRef(t)}
}

// ---------- transcripts ----------

// opTranscriptLine is one event of a chat's transcript as Operator reads it, "" for one it
// skips (reasoning, deltas, the server's bookkeeping).
func opTranscriptLine(ev store.Event) string {
	var p map[string]any
	_ = json.Unmarshal(ev.Payload, &p)
	s := func(k string) string { v, _ := p[k].(string); return v }
	at := time.UnixMilli(ev.TS).Local().Format("01-02 15:04")
	head := fmt.Sprintf("#%d %s ", ev.ID, at)
	switch ev.Type {
	case "user_message":
		if s("via") == "operator" { // (one Operator proposed and the user approved)
			return head + "user (sent through Operator, approved by the user): " + s("text")
		}
		return head + "user: " + s("text")
	case "assistant_text":
		return head + "agent: " + s("text")
	case "agent_message", "mail":
		return head + "message: " + clip(s("text")+s("body"), 2000)
	case "tool_call":
		out := head + "tool " + s("status") + ": " + clip(oneLine(s("title"), 400), 200)
		if in := s("input"); in != "" {
			out += "\n  input: " + clip(oneLine(in, 2000), 400)
		}
		if o := s("output"); o != "" {
			out += "\n  output: " + clip(o, 800)
		}
		return out
	case "run_started":
		return head + "turn started"
	case "run_finished":
		return head + "turn ended " + s("reason") + " " + s("note")
	case "error", "warning":
		return head + ev.Type + ": " + s("message")
	case "reasoning", "assistant_delta", "reasoning_delta", "tool_progress", "usage", "todo", "stats":
		return ""
	}
	return head + ev.Type + ": " + clip(string(ev.Payload), 300)
}

func opReadTranscript(c *opCallCtx, a opArgs) opResult {
	t, err := c.chat(a.str("chat"))
	if err != nil {
		return opResult{err: err}
	}
	var lines []string
	size := 0
	var next int64
	if a.flag("last") {
		err = c.e.st.ThreadEvents(t.ID, store.EventsQuery{Last: 400}, func(evs []store.Event) error {
			for _, ev := range evs {
				if l := opTranscriptLine(ev); l != "" {
					lines = append(lines, clip(l, opPage))
				}
			}
			return nil
		})
		first := len(lines) // (the newest lines that fit a page)
		for first > 0 && size+len(lines[first-1]) <= opPage {
			first--
			size += len(lines[first]) + 1
		}
		lines = lines[min(first, max(len(lines)-1, 0)):]
	} else {
		from := int64(a.num("from", 0, 0, 1<<62))
		full := errors.New("full")
		err = c.e.st.ThreadEvents(t.ID, store.EventsQuery{Since: from}, func(evs []store.Event) error {
			for _, ev := range evs {
				l := opTranscriptLine(ev)
				if l == "" {
					next = ev.ID
					continue
				}
				if size+len(l) > opPage && len(lines) > 0 {
					return full
				}
				lines = append(lines, clip(l, opPage))
				size += len(l) + 1
				next = ev.ID
			}
			return nil
		})
		if errors.Is(err, full) {
			err = nil
			lines = append(lines, fmt.Sprintf("(more: read_transcript with from=%d)", next))
		}
	}
	if err != nil {
		return opResult{err: err}
	}
	if len(lines) == 0 {
		lines = []string{"(no events here)"}
	}
	title := "Read transcript · " + opChatName(t)
	if a.flag("last") {
		title += " · last page"
	} else if from := a.num("from", 0, 0, 1<<62); from > 0 {
		title += fmt.Sprintf(" · from #%d", from)
	}
	return opResult{view: strings.Join(lines, "\n"), title: title, refs: opChatRef(t)}
}

// ---------- the activity log ----------

func opChatCommands(c *opCallCtx, a opArgs) opResult {
	t, err := c.chat(a.str("chat"))
	if err != nil {
		return opResult{err: err}
	}
	x, err := c.e.AuditCommands(t.ID, AuditQuery{Text: a.str("find"), Failed: a.flag("failed"), Before: int64(a.num("before", 0, 0, 1<<62))})
	if err != nil {
		return opResult{err: err}
	}
	var lines []string
	size, more := 0, x.More
	for _, k := range x.Commands {
		took := ""
		if k.MS != nil {
			took = " took " + (time.Duration(*k.MS) * time.Millisecond).String()
		}
		res := k.Result
		if k.ExitCode != nil && *k.ExitCode != 0 {
			res = fmt.Sprintf("exit %d", *k.ExitCode)
		}
		l := fmt.Sprintf("#%d %s%s [%s] %s", k.ID, time.UnixMilli(k.Started).Local().Format("01-02 15:04:05"), took, res, clip(k.Command, 1500))
		if size+len(l) > opPage && len(lines) > 0 {
			more = true
			break
		}
		lines = append(lines, l)
		size += len(l) + 1
	}
	if more {
		lines = append(lines, "(older ones: before = the last #id)")
	}
	if len(lines) == 0 {
		lines = []string{"(no commands here)"}
	}
	return opResult{view: strings.Join(lines, "\n"), title: "Chat commands · " + opChatName(t), refs: opChatRef(t)}
}

func opChatNetwork(c *opCallCtx, a opArgs) opResult {
	t, err := c.chat(a.str("chat"))
	if err != nil {
		return opResult{err: err}
	}
	page := a.num("page", 1, 1, 1<<20)
	x, err := c.e.AuditNetwork(t.ID, AuditQuery{Text: a.str("find"), Failed: a.flag("failed"), Limit: auditPage, Offset: (page - 1) * auditPage})
	if err != nil {
		return opResult{err: err}
	}
	lines := []string{fmt.Sprintf("%d hosts, %d connections, %d bytes sent, %d received", x.Total, x.Connections, x.Sent, x.Received)}
	if x.LoggedWith != "" {
		lines = append(lines, "This is a consult agent: its connections are logged with the chat it works in, "+x.LoggedWith+".")
	}
	for _, h := range x.Hosts {
		name := "(more hosts)"
		if h.Host != "" {
			name = fmt.Sprintf("%s:%d", clip(h.Host, 120), h.Port)
		}
		l := fmt.Sprintf("%s from %s, %s to %s: %d connections", name, h.Via, opTime(h.First), opTime(h.Last), h.Connections)
		if h.Failed > 0 {
			l += fmt.Sprintf(" (%d refused or failed: %s)", h.Failed, h.Why)
		}
		lines = append(lines, l+fmt.Sprintf(", %d bytes sent, %d received", h.Sent, h.Received))
	}
	if x.More {
		lines = append(lines, fmt.Sprintf("(more: page %d)", page+1))
	}
	return opResult{view: strings.Join(lines, "\n"), title: "Chat network · " + opChatName(t), refs: opChatRef(t)}
}

// ---------- providers and models ----------

type opProviderView struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	Host   string `json:"host"`
	Local  bool   `json:"local"`
	HasKey bool   `json:"has_key"`
	Models int    `json:"models"`
}

func opListProviders(c *opCallCtx, _ opArgs) opResult {
	pvs, err := c.e.st.Providers()
	if err != nil {
		return opResult{err: err}
	}
	ms, _ := c.e.st.Models()
	count := map[string]int{}
	for _, m := range ms {
		count[m.ProviderID]++
	}
	out := []opProviderView{}
	for i := range pvs {
		pv := &pvs[i]
		out = append(out, opProviderView{ID: pv.ID, Name: pv.Name, Kind: pv.Kind, Host: providerHost(pv),
			Local: providerLocal(pv), HasKey: pv.HasKey, Models: count[pv.ID]})
	}
	return opResult{view: out}
}

type opModelView struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Label     string   `json:"label,omitempty"`
	Provider  string   `json:"provider"`
	Tools     *bool    `json:"tools,omitempty"`
	Vision    *bool    `json:"vision,omitempty"`
	Reasoning *bool    `json:"reasoning,omitempty"`
	Efforts   []string `json:"efforts,omitempty"`
	Context   int      `json:"context"`
	PriceIn   float64  `json:"price_in"`
	PriceOut  float64  `json:"price_out"`
	Untested  bool     `json:"untested,omitempty"`
	Tested    string   `json:"tested,omitempty"`
}

func opModelViewOf(m *store.Model) opModelView {
	limit, _ := m.Caps.ContextLimit()
	tested := ""
	if m.Tested > 0 {
		tested = opTime(m.Tested)
	}
	return opModelView{ID: m.ID, Name: m.Name, Label: m.Caps.Label, Provider: m.ProviderID, Tools: m.Caps.Tools, Vision: m.Caps.Vision,
		Reasoning: m.Caps.Reason, Efforts: m.Caps.Efforts, Context: limit, PriceIn: m.Caps.PriceIn, PriceOut: m.Caps.PriceOut,
		Untested: m.Untested, Tested: tested}
}

func opListModels(c *opCallCtx, a opArgs) opResult {
	ms, err := c.e.st.Models()
	if err != nil {
		return opResult{err: err}
	}
	pv := a.str("provider")
	out := []opModelView{}
	for i := range ms {
		if pv == "" || ms[i].ProviderID == pv {
			out = append(out, opModelViewOf(&ms[i]))
		}
	}
	return opResult{view: out}
}

func opTestModel(c *opCallCtx, a opArgs) opResult {
	if c.t.tests >= opMaxTests {
		return opFail("a model is tested at most once a turn: ask the user before testing another")
	}
	id := a.str("model")
	if _, err := c.e.st.Model(id); err != nil {
		return opFail("no model %q", id)
	}
	c.t.tests++
	m, err := c.e.TestModel(c.ctx, id)
	if err != nil {
		return opResult{err: fmt.Errorf("the test failed: %v", err), title: "Test model · " + id}
	}
	return opResult{view: opModelViewOf(m), title: "Test model · " + id}
}

// ---------- projects ----------

type opProjectRow struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	DefaultModel string `json:"default_model"`
	AgentModel   string `json:"agent_model,omitempty"`
	Chats        int    `json:"chats"`
	Running      int    `json:"running"`
}

func opListProjects(c *opCallCtx, _ opArgs) opResult {
	ps, err := c.e.st.Projects()
	if err != nil {
		return opResult{err: err}
	}
	ts, _ := c.e.st.Threads("")
	chats, running := map[string]int{}, map[string]int{}
	for _, t := range ts {
		if !t.Archived {
			chats[t.ProjectID]++
		}
		if t.Status == "running" || t.Status == "starting" {
			running[t.ProjectID]++
		}
	}
	out, of := []opProjectRow{}, opProjectRefs{}
	for _, p := range ps {
		out = append(out, opProjectRow{ID: p.ID, Name: p.Name, DefaultModel: p.DefaultModel, AgentModel: p.DefaultAgentModel, Chats: chats[p.ID], Running: running[p.ID]})
		of[p.ID] = true
	}
	return opResult{view: out, refs: of.refs()}
}

type opProjectView struct {
	ID            string       `json:"id"`
	Name          string       `json:"name"`
	DefaultModel  string       `json:"default_model"`
	AgentModel    string       `json:"default_agent_model"`
	AgentEffort   string       `json:"default_agent_effort"`
	FallbackModel string       `json:"fallback_model"`
	Stages        store.Stages `json:"stages"`
	DefaultEffort string       `json:"default_effort"`
	Network       string       `json:"network"`
	Allow         []string     `json:"allow,omitempty"`
	Permission    string       `json:"permission"`
	MachineLabels []string     `json:"machine_labels"`
	Docker        string       `json:"docker"`
	Android       string       `json:"android"`
	Browser       string       `json:"browser"`
	Repos         []string     `json:"repos"`
	Variables     []string     `json:"variables"` // names only
	BuildStatus   string       `json:"build_status,omitempty"`
}

func opProjectSettings(c *opCallCtx, a opArgs) opResult {
	p, err := c.project(a)
	if err != nil {
		return opResult{err: err}
	}
	v := opProjectView{ID: p.ID, Name: p.Name, DefaultModel: p.DefaultModel, AgentModel: p.DefaultAgentModel, AgentEffort: p.DefaultAgentEffort, FallbackModel: p.FallbackModel,
		Stages: p.Stages, DefaultEffort: p.DefaultEffort, Network: p.Network, Allow: p.Allow, Permission: p.Permission,
		MachineLabels: nonNilStrings(p.MachineLabels), Docker: cmp.Or(p.Docker, "on"), Android: cmp.Or(p.Android, "off"), Browser: onOff(browserOn(p)),
		Repos: []string{}, Variables: slices.Sorted(maps.Keys(p.Env)), BuildStatus: p.BuildStatus}
	if v.Variables == nil {
		v.Variables = []string{}
	}
	for _, r := range p.Repos {
		s := r.Name + " (" + r.URL
		if r.Branch != "" {
			s += ", branch " + r.Branch
		}
		v.Repos = append(v.Repos, s+")")
	}
	return opResult{view: v, title: "Project settings · " + clip(p.Name, 50), refs: opProjectRef(p.ID)}
}

func opProjectMemory(c *opCallCtx, a opArgs) opResult {
	p, err := c.project(a)
	if err != nil {
		return opResult{err: err}
	}
	file := a.str("file")
	if file == "" {
		files, err := c.e.MemoryList(p.ID)
		if err != nil {
			return opResult{err: err}
		}
		return opResult{view: map[string]any{"files": nonNilStrings(files)}, title: "Project memory", refs: opProjectRef(p.ID)}
	}
	text, err := c.e.MemoryRead(p.ID, file)
	if err != nil {
		return opFail("no memory file %q", file)
	}
	return opResult{view: opPageOf(text, a.num("part", a.num("page", 1, 1, 1000), 1, 1000)), title: "Project memory · " + clip(oneLine(file, 200), 50), refs: opProjectRef(p.ID)}
}

// opPageOf is part n (from 1) of a long text, opPage characters at a time, with how many
// parts it has.
func opPageOf(text string, n int) string {
	parts := max(1, (len(text)+opPage-1)/opPage)
	if n > parts {
		return fmt.Sprintf("(it has %d parts)", parts)
	}
	from := (n - 1) * opPage
	to := min(len(text), from+opPage)
	for from > 0 && from < len(text) && !utf8.RuneStart(text[from]) {
		from--
	}
	for to < len(text) && !utf8.RuneStart(text[to]) {
		to--
	}
	out := text[from:to]
	if parts > 1 {
		out = fmt.Sprintf("(part %d of %d)\n", n, parts) + out
	}
	return out
}

// ---------- machines ----------

type opMachineRow struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Online        bool     `json:"online"`
	State         string   `json:"state"`
	Capacity      int      `json:"capacity"`
	Running       int      `json:"running"`
	Orchestrators int      `json:"orchestrators,omitempty"`
	Labels        []string `json:"labels"`
	CPUs          int      `json:"cpus,omitempty"`
	Memory        string   `json:"memory,omitempty"`
	DiskFree      string   `json:"disk_free,omitempty"`
	DiskLow       bool     `json:"disk_low,omitempty"`
	Outdated      bool     `json:"outdated,omitempty"`
	LastSeen      string   `json:"last_seen,omitempty"`
	Pressure      string   `json:"pressure,omitempty"`
}

func opListMachines(c *opCallCtx, _ opArgs) opResult {
	ms, err := c.e.Machines()
	if err != nil {
		return opResult{err: err}
	}
	out := []opMachineRow{}
	for _, m := range ms {
		r := opMachineRow{ID: m.ID, Name: m.Name, Online: m.Online, State: m.State, Capacity: m.Capacity, Running: m.Running, Orchestrators: m.Orchestrators,
			Labels: nonNilStrings(m.Labels), CPUs: m.Info.CPUs, Outdated: m.Outdated != nil, LastSeen: opTime(m.LastSeen)}
		if m.Info.MemoryMB > 0 {
			r.Memory = fmt.Sprintf("%.1f GB", float64(m.Info.MemoryMB)/1024)
		}
		if m.Pressure != nil {
			r.Pressure = m.Pressure.line()
		}
		if m.Disk != nil {
			r.DiskFree, r.DiskLow = opGB(m.Disk.Free)+" of "+opGB(m.Disk.Total), m.Disk.Low
		}
		out = append(out, r)
	}
	return opResult{view: out}
}

func (c *opCallCtx) machine(id string) (*store.Machine, error) {
	if id == "" {
		return nil, errors.New("name the machine (its id, from list_machines)")
	}
	m, err := c.e.st.Machine(id)
	if err != nil {
		return nil, fmt.Errorf("no machine %q", id)
	}
	return m, nil
}

func opMachineUsage(c *opCallCtx, a opArgs) opResult {
	m, err := c.machine(a.str("machine"))
	if err != nil {
		return opResult{err: err}
	}
	u, err := c.e.MachineUsage(c.ctx, m.ID)
	if err != nil {
		return opResult{err: err, title: "Machine usage · " + m.Name}
	}
	disks := []string{}
	for _, d := range u.Disks {
		disks = append(disks, fmt.Sprintf("%s: %s free of %s (%.0f%% used; %s)", d.Mount, opGB(d.Free), opGB(d.Total), d.Percent, strings.Join(d.Roles, ", ")))
	}
	v := map[string]any{"machine": m.Name, "os": u.OS, "arch": u.Arch, "uptime_hours": u.UptimeS / 3600,
		"cpu":    map[string]any{"cores": u.CPU.Cores, "percent": u.CPU.Percent, "load": u.CPU.Load},
		"memory": map[string]any{"total": opGB(u.Memory.Total), "used": opGB(u.Memory.Used), "available": opGB(u.Memory.Available), "swap_used": opGB(u.Memory.SwapUsed)},
		"disks":  disks}
	if u.Pressure != nil {
		v["pressure"] = u.Pressure.line()
	}
	if u.Docker != nil {
		v["docker"] = map[string]any{"chats": u.Docker.Chats, "containers": u.Docker.Containers, "images": u.Docker.Images,
			"images_size": opGB(u.Docker.ImagesBytes), "build_cache": opGB(u.Docker.CacheBytes)}
	}
	return opResult{view: v, title: "Machine usage · " + m.Name}
}

func opMachineStorage(c *opCallCtx, a opArgs) opResult {
	m, err := c.machine(a.str("machine"))
	if err != nil {
		return opResult{err: err}
	}
	r, err := c.e.MachineStorage(c.ctx, m.ID, false)
	if err != nil {
		return opResult{err: err, title: "Machine storage · " + m.Name}
	}
	gb := func(n int64) string { return opGB(uint64(max(n, 0))) }
	projects, of := []string{}, opProjectRefs{}
	for _, p := range r.Projects {
		projects = append(projects, fmt.Sprintf("%s (%s): %s", p.Name, p.ID, gb(p.Size)))
		of[p.ID] = true
	}
	v := map[string]any{"machine": m.Name, "taken": r.Taken, "partial": r.Partial,
		"disk":   map[string]any{"total": opGB(r.Disk.Total), "used": opGB(r.Disk.Used), "free": opGB(r.Disk.Free)},
		"totals": map[string]any{"images": gb(r.Totals.Images), "build_cache": gb(r.Totals.BuildCache), "projects": gb(r.Totals.Projects), "chats": gb(r.Totals.Chats), "other": gb(r.Totals.Other), "resources": gb(r.Totals.Resources), "reclaimable": gb(r.Totals.Reclaimable), "tidy": gb(r.Totals.Tidy)},
		"images": len(r.Images), "projects": projects,
		"clean_up": "Settings → Machines → " + m.Name + " → Storage"}
	return opResult{view: v, title: "Machine storage · " + m.Name, refs: of.refs()}
}

// ---------- automations ----------

type opAutomationRow struct {
	ID      string `json:"id"`
	Project string `json:"project"`
	Name    string `json:"name"`
	Task    string `json:"task"`
	When    string `json:"when"`
	TZ      string `json:"tz,omitempty"`
	Model   string `json:"model,omitempty"`
	Mode    string `json:"mode"`
	Enabled bool   `json:"enabled"`
	Failing bool   `json:"failing,omitempty"`
	Running string `json:"running_chat,omitempty"`
	LastRun string `json:"last_run,omitempty"`
	// LastStatus: how its last run ended (or where it is)
	LastStatus string `json:"last_status,omitempty"`
	Error      string `json:"last_error,omitempty"`
}

func opListAutomations(c *opCallCtx, a opArgs) opResult {
	pid, err := c.optionalProject(a)
	if err != nil {
		return opResult{err: err}
	}
	xs, err := c.e.Automations(pid)
	if err != nil {
		return opResult{err: err}
	}
	out, of := []opAutomationRow{}, opProjectRefs{pid: true}
	for _, x := range xs {
		of[x.ProjectID] = true
		r := opAutomationRow{ID: x.ID, Project: x.ProjectID, Name: x.Name, Task: clip(x.Task, 200), When: cmp.Or(x.Describe, x.Cron), TZ: x.TZ,
			Model: x.Model, Mode: x.Mode, Enabled: x.Enabled, Failing: x.Failing, Running: x.RunningThread}
		if l := x.Last; l != nil {
			r.LastRun, r.LastStatus, r.Error = opTime(l.Started), l.Status, clip(l.Error, 200)
		}
		out = append(out, r)
	}
	return opResult{view: out, refs: of.refs()}
}

// automation is the automation a call names.
func (c *opCallCtx) automation(id string) (*store.Automation, error) {
	x, err := c.e.st.Automation(id)
	if err != nil {
		return nil, fmt.Errorf("no automation %q", id)
	}
	return x, nil
}

func opAutomationRuns(c *opCallCtx, a opArgs) opResult {
	x, err := c.automation(a.str("automation"))
	if err != nil {
		return opResult{err: err}
	}
	rs, err := c.e.AutomationRuns(x.ID, a.num("limit", 10, 1, 30))
	if err != nil {
		return opResult{err: err}
	}
	type run struct {
		Started string `json:"started"`
		Ended   string `json:"ended,omitempty"`
		Status  string `json:"status"`
		Trigger string `json:"trigger"`
		Chat    string `json:"chat,omitempty"`
		Error   string `json:"error,omitempty"`
		Repeats int    `json:"repeats,omitempty"`
	}
	out := []run{}
	for _, r := range rs {
		chat := r.ThreadID
		if r.ThreadGone {
			chat = ""
		}
		out = append(out, run{Started: opTime(r.Started), Ended: opTime(r.Ended), Status: r.Status, Trigger: r.Trigger, Chat: chat, Error: clip(r.Error, 300), Repeats: r.Repeats})
	}
	return opResult{view: out, title: "Automation runs · " + clip(x.Name, 50), refs: opProjectRef(x.ProjectID)}
}

// ---------- usage ----------

func opUsageReport(c *opCallCtx, a opArgs) opResult {
	days := a.num("days", 7, 1, 90)
	us, err := c.e.Usage(days)
	if err != nil {
		return opResult{err: err}
	}
	type row struct {
		Project  string  `json:"project"`
		Model    string  `json:"model"`
		Input    int64   `json:"input"`
		Output   int64   `json:"output"`
		Cached   int64   `json:"cached"`
		Tokens   int64   `json:"tokens"`
		Cost     float64 `json:"cost_usd"`
		Requests int64   `json:"requests"`
	}
	out := []row{}
	var cost float64
	var tokens int64
	names, of := map[string]string{}, opProjectRefs{}
	for _, u := range us {
		of[u.ProjectID] = true
		name := "Operator"
		if !u.Operator {
			if _, ok := names[u.ProjectID]; !ok {
				names[u.ProjectID] = c.e.projectLabel(u.ProjectID)
			}
			name = names[u.ProjectID]
		}
		out = append(out, row{Project: name, Model: u.ModelID, Input: u.Input + u.CacheWrite, Output: u.Output, Cached: u.Cached, Tokens: u.Tokens, Cost: u.Cost, Requests: u.Requests})
		cost += u.Cost
		tokens += u.Tokens
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Cost > out[j].Cost })
	return opResult{view: map[string]any{"days": days, "rows": out, "total_cost_usd": cost, "total_tokens": tokens, "note": "Costs use the models' prices as set (0 for a model without prices)."},
		title: fmt.Sprintf("Usage · %d days", days), refs: of.refs()}
}

// ---------- what waits ----------

func opWaitingOnYou(c *opCallCtx, a opArgs) opResult {
	pid, err := c.optionalProject(a)
	if err != nil {
		return opResult{err: err}
	}
	items, err := c.e.st.Inbox(true)
	if err != nil {
		return opResult{err: err}
	}
	type item struct {
		ID      string `json:"id"`
		Project string `json:"project"`
		Chat    string `json:"chat"`
		Kind    string `json:"kind"`
		Asked   string `json:"asked"`
		Text    string `json:"text,omitempty"`
		// Options: a question's choices, one of which answers it unless Free
		Options []string `json:"options,omitempty"`
		Free    bool     `json:"free_answer,omitempty"`
		Yours   bool     `json:"you_can_answer,omitempty"` // with propose answer_question
	}
	out, of := []item{}, opProjectRefs{pid: true}
	for _, it := range items {
		if pid != "" && it.ProjectID != pid {
			continue
		}
		v := item{ID: it.ID, Project: it.ProjectID, Chat: it.ThreadID, Kind: it.Kind, Asked: opTime(it.Created)}
		of[it.ProjectID] = true
		v.Text = clip(oneLine(it.Body, 4*opInboxBody), opInboxBody)
		if opAnswerable(&it) == nil {
			ask := opAskOf(&it)
			v.Yours, v.Free = true, ask.AllowOther || len(ask.Options) == 0
			for _, o := range ask.Options {
				v.Options = append(v.Options, o.Label)
			}
		}
		out = append(out, v)
	}
	props, _ := c.e.st.OpProposals(store.OpWaiting)
	mine := []string{}
	for _, p := range props {
		if pid == "" || p.TargetProject == pid {
			mine = append(mine, p.ID+": "+p.Title)
			of[p.TargetProject] = true
		}
	}
	return opResult{view: map[string]any{"questions_and_approvals": out, "operator_proposals_waiting": mine,
		"note": "The user answers these in their chat (switchboard:chat/<id>); a question marked you_can_answer, you may propose an answer to when they tell you what it is."}, refs: of.refs()}
}

// ---------- the user guide ----------

func opDocs(c *opCallCtx, a opArgs) opResult {
	page, find := a.str("page"), strings.ToLower(a.str("find"))
	if page != "" {
		page = strings.TrimPrefix(strings.TrimSuffix(page, ".md")+".md", "/")
		b, err := fs.ReadFile(site.Guide, page)
		if err != nil {
			return opFail("no page %q in the user guide: docs without a page lists them", page)
		}
		return opResult{view: opPageOf(string(b), a.num("part", 1, 1, 1000)), title: "User guide · " + clip(page, 60)}
	}
	var pages []string
	_ = fs.WalkDir(site.Guide, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".md") {
			return err
		}
		b, _ := fs.ReadFile(site.Guide, path)
		if find != "" && !strings.Contains(strings.ToLower(string(b)), find) {
			return nil
		}
		pages = append(pages, path+": "+opDocTitle(string(b)))
		return nil
	})
	title := "User guide"
	if find != "" {
		title += " · " + clip(oneLine(find, 200), 40)
	}
	if len(pages) == 0 {
		return opResult{view: "(no page holds it)", title: title}
	}
	return opResult{view: strings.Join(pages, "\n"), title: title}
}

// opDocTitle is a page's title and description, from its front matter.
func opDocTitle(page string) string {
	var title, desc string
	for _, l := range strings.SplitN(page, "\n", 12) {
		switch {
		case strings.HasPrefix(l, "title:"):
			title = strings.Trim(strings.TrimSpace(strings.TrimPrefix(l, "title:")), `"'`)
		case strings.HasPrefix(l, "description:"):
			desc = strings.Trim(strings.TrimSpace(strings.TrimPrefix(l, "description:")), `"'`)
		}
	}
	if desc != "" {
		return title + " — " + clip(desc, 160)
	}
	return title
}

// ---------- backups and the network ----------

func opBackupStatus(c *opCallCtx, _ opArgs) opResult {
	b, err := c.e.Backups()
	if err != nil {
		return opResult{err: err}
	}
	s := b.Settings
	v := map[string]any{"configured": s.Configured, "enabled": s.Enabled, "daily": s.Daily, "hour": s.Hour, "keep": s.Keep, "paused": s.Paused,
		"next": opTime(b.Next), "warning": b.Warning}
	run := func(r *BackupRun) map[string]any {
		if r == nil {
			return nil
		}
		return map[string]any{"at": opTime(r.At), "size": opGB(uint64(max(r.Size, 0))), "seconds": r.Seconds, "error": clip(r.Error, 300), "skipped": len(r.Skipped)}
	}
	v["last_success"], v["last_failure"] = run(b.Status.LastSuccess), run(b.Status.LastFailure)
	if j := b.Job; j != nil {
		v["job"] = map[string]any{"kind": j.Kind, "phase": j.Phase, "started": opTime(j.Started), "error": clip(j.Error, 300)}
	}
	return opResult{view: v}
}

// SetOperatorNetwork gives Operator's network_mode tool how the server is reached (the API
// knows; nil until it's set).
func (e *Engine) SetOperatorNetwork(summary func() map[string]any) { e.op.network = summary }

func opNetworkMode(c *opCallCtx, _ opArgs) opResult {
	if c.e.op.network == nil {
		return opFail("the server's network isn't known here")
	}
	n := c.e.op.network()
	v := map[string]any{"kind": n["kind"], "primary": n["primary"], "urls": n["urls"], "machines_can_join": n["machines"],
		"guide": "how-to/networks.md"}
	return opResult{view: v}
}

// ---------- the feed ----------

func opListFeed(c *opCallCtx, a opArgs) opResult {
	p, err := c.project(a)
	if err != nil {
		return opResult{err: err}
	}
	items, _, err := c.e.st.ListFeed(store.FeedFilter{Project: p.ID, Unread: a.flag("unread"), Limit: opListPage})
	if err != nil {
		return opResult{err: err}
	}
	type row struct {
		ID       string `json:"id"`
		Kind     string `json:"kind"`
		Severity string `json:"severity,omitempty"`
		Title    string `json:"title"`
		Source   string `json:"source"`
		Mine     bool   `json:"yours,omitempty"`
		Read     bool   `json:"read"`
		Pinned   bool   `json:"pinned,omitempty"`
		Updated  string `json:"updated"`
	}
	out := []row{}
	for _, it := range items {
		if it.Dismissed {
			continue
		}
		sev := ""
		if it.Severity != "info" {
			sev = it.Severity
		}
		out = append(out, row{ID: it.ID, Kind: it.Kind, Severity: sev, Title: it.Title, Source: it.Source, Mine: it.From == store.FromOperator,
			Read: it.Read, Pinned: it.Pinned, Updated: opTime(it.Updated)})
	}
	return opResult{view: out, title: "Feed · " + clip(p.Name, 50), refs: opProjectRef(p.ID)}
}

func opReadFeedItem(c *opCallCtx, a opArgs) opResult {
	it, err := c.e.st.FeedItemByID(a.str("item"))
	if err != nil {
		return opFail("no feed item %q", a.str("item"))
	}
	v := map[string]any{"id": it.ID, "kind": it.Kind, "severity": it.Severity, "title": it.Title, "body": it.Body, "labels": it.Labels,
		"source": it.Source, "chat": it.ThreadID, "due": opTime(it.Due), "read": it.Read, "pinned": it.Pinned, "dismissed": it.Dismissed, "updated": opTime(it.Updated)}
	refs := opProjectRef(it.ProjectID)
	if it.ThreadID != "" {
		refs = []store.OpRef{{ProjectID: it.ProjectID, ChatID: it.ThreadID}}
	}
	return opResult{view: v, title: "Read feed item · " + clip(it.Title, 50), refs: refs}
}

func opFeedPost(c *opCallCtx, a opArgs) opResult {
	if c.t.posts >= opMaxPosts {
		return opFail("at most %d feed posts a turn", opMaxPosts)
	}
	p, err := c.project(a)
	if err != nil {
		return opResult{err: err}
	}
	args := map[string]any(maps.Clone(a))
	delete(args, "project")
	c.t.posts++
	it, err := c.e.OperatorFeedPost(p.ID, c.c.ID, args)
	if err != nil {
		return opResult{err: err, title: "Post to feed · " + clip(p.Name, 50)}
	}
	post := map[string]any{"item_id": it.ID, "project_id": it.ProjectID, "kind": it.Kind, "title": it.Title}
	if it.Due > 0 {
		post["due"] = it.Due
	}
	c.e.opEmit(c.c.ID, c.c.Scope, "op_feed_post", post, false, store.OpRef{ProjectID: p.ID})
	return opResult{view: fmt.Sprintf("Posted %s to %s's feed. The user can undo it from the card.", it.ID, p.Name),
		title: "Post to feed · " + clip(it.Title, 50), refs: opProjectRef(p.ID)}
}

func opFeedDismiss(c *opCallCtx, a opArgs) opResult {
	p, err := c.project(a)
	if err != nil {
		return opResult{err: err}
	}
	it, err := c.e.OperatorFeedDismiss(p.ID, a.str("item"))
	if err != nil {
		return opResult{err: err}
	}
	return opResult{view: fmt.Sprintf("Dismissed %s.", it.ID), title: "Dismiss feed item · " + clip(it.Title, 50), refs: opProjectRef(p.ID)}
}
