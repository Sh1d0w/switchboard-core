package core

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// ---------- the cards that give agents work ----------

const (
	opSendMessage = "send_message"
	opMessageMax  = 4000 // a message's or an answer's text, in characters
	opTaskMax     = 8000 // a new chat's first message or an automation's task, in characters
)

// opHearsBack is the last effect of a card whose chat the conversation follows once approved.
const opHearsBack = "Operator hears back when it finishes, asks you something or fails"

// opNotFollowed takes its place when the conversation follows as many as it may.
var opNotFollowed = fmt.Sprintf("Operator follows %d chats already, so it doesn't hear back from this one", opMaxFollows)

var opWorkKinds = map[string]*opKind{
	opSendMessage: {target: "chat", verb: "Send a message", compare: []string{"archived"}, help: "value: the message's text, as the user asked for it to be said (plain text, at most 4000 characters, one message; it can't start with /), or {\"text\", \"push\": true, \"pr\": true} when the user also said the agent may push its branch, or open a pull request, for it, or \"files\": [ids of files attached to this conversation], for the agent to have them. The user reads it whole on the card; approved, it reaches the agent as yours",
		fields: []opField{{name: "text", label: "Message", show: opShowText, text: true}, opFilesField, opMayPush, opMayPR},
		read:   opReadRecipient,
		value: func(e *Engine, now opNow, v string) (map[string]string, error) {
			if err := opCanReceive(now); err != nil {
				return nil, err
			}
			after := map[string]string{"text": strings.TrimSpace(v)}
			if m, ok := opJSON(v).(map[string]any); ok && m["text"] != nil {
				files, err := e.opTakeFiles(now.conv, m)
				if err != nil {
					return nil, err
				}
				if after, err = opOptions(m, []string{"text"}, "push", "pr"); err != nil {
					return nil, err
				}
				if files != "" {
					after["files"] = files
				}
			}
			opOnlyYes(after, "push", "pr")
			return after, opCheckText("message", after["text"], opMessageMax)
		},
		check: func(_ context.Context, e *Engine, id string, after map[string]string) error {
			now, err := opReadRecipient(e, id)
			if err != nil {
				return err
			}
			if strings.TrimSpace(after["text"]) == "" {
				return errors.New("the message is empty")
			}
			return opCanReceive(now)
		},
		work: func(_ context.Context, e *Engine, id string, after map[string]string) (string, error) {
			return id, e.postOperatorMessage(id, after["text"], opGrant(after), opCardFiles(after["files"]))
		},
		effects: func(e *Engine, now opNow, _ map[string]string) []string {
			out := []string{"The agent acts on it with " + opCardName(e, e.projectLabel(now.project)) + "'s permissions, and reads it as Operator's, approved by you"}
			switch now.values["delivery"] {
			case "machine":
				out = append(out, "It waits until the chat's machine is back")
			case "queued":
				out = append(out, "It waits for the agent's current step, then the agent reads it")
			default:
				out = append(out, "It starts the chat's next turn")
			}
			return append(out, opHearsBack)
		},
		warning: opPushWarning("push", "pr", "Lets the agent")},

	"start_chat": {target: "project", verb: "Start a chat", titled: "title", compare: []string{}, help: "value: {\"title\": a short name, \"text\": the first message (its whole task, complete on its own, at most 8000 characters; it can't start with /), \"kind\": \"chat\" (the default) or \"orchestrator\" (one that starts agents of its own), \"push\": true, \"pr\": true, \"files\": [ids of files attached to this conversation, for its agent to have them]}; push and pr only when the user said it may push its branch or open a pull request. It runs on the project's default model",
		fields: []opField{{name: "title", label: "Chat"}, {name: "kind", label: "Kind", show: opShowChatKind}, {name: "text", label: "First message", show: opShowText, text: true}, opFilesField, opMayPush, opMayPR},
		read:   opReadProjectOnly,
		value: func(e *Engine, now opNow, v string) (map[string]string, error) {
			m := opJSON(v)
			var files string
			if o, ok := m.(map[string]any); ok {
				var err error
				if files, err = e.opTakeFiles(now.conv, o); err != nil {
					return nil, err
				}
			}
			after, err := opOptions(m, []string{"title", "text", "kind"}, "push", "pr")
			if err != nil {
				return nil, err
			}
			if files != "" {
				after["files"] = files
			}
			opOnlyYes(after, "push", "pr")
			after["kind"] = cmp.Or(after["kind"], "chat")
			after["title"] = oneLine(after["title"], 4*opTitleMax)
			switch {
			case after["title"] == "" || utf8.RuneCountInString(after["title"]) > opTitleMax:
				return nil, fmt.Errorf("a chat needs a title of at most %d characters", opTitleMax)
			case after["kind"] != "chat" && after["kind"] != "orchestrator":
				return nil, errors.New("kind is chat or orchestrator")
			}
			return after, opCheckText("first message", after["text"], opTaskMax)
		},
		check: func(_ context.Context, e *Engine, id string, _ map[string]string) error {
			p, err := e.st.Project(id)
			if err != nil {
				return err
			}
			if _, err := e.st.Model(p.DefaultModel); err != nil {
				return fmt.Errorf("%s has no default model to start a chat on: the user chooses one first (set_project_models)", p.Name)
			}
			return nil
		},
		work: func(_ context.Context, e *Engine, id string, after map[string]string) (string, error) {
			t, err := e.CreateChat(id, NewChat{Kind: after["kind"], Title: after["title"]})
			if err != nil {
				return "", err
			}
			if err := e.postOperatorMessage(t.ID, after["text"], opGrant(after), opCardFiles(after["files"])); err != nil {
				if _, _, derr := e.deleteTree(t.ID, nil); derr != nil { // (without its task it is an empty chat)
					log.Printf("operator: deleting chat %s: %v", t.ID, derr)
				}
				return "", err
			}
			return t.ID, nil
		},
		effects: func(e *Engine, now opNow, _ map[string]string) []string {
			return []string{"A new chat starts in " + opCardName(e, now.name) + " on " + opShowModel("no model")(e, now.values["default_model"]) + ", with the project's settings and permissions",
				"Its agent reads the message as Operator's, approved by you", opHearsBack}
		},
		warning: opPushWarning("push", "pr", "Lets the agent")},

	"answer_question": {target: "question", verb: "Answer a question", compare: []string{}, help: "target: the question's id, from waiting_on_you (one marked you_can_answer). value: {\"answer\": the answer the user told you, one of its options where it has them (several, a line each, where it takes several)}. Never answer for the user: only with what they said",
		fields: []opField{{name: "answer", label: "Answer", show: opShowText, text: true}},
		read: func(e *Engine, id string) (opNow, error) {
			it, err := opQuestion(e, id)
			if err != nil {
				return opNow{}, err
			}
			t, err := e.st.Thread(it.ThreadID)
			if err != nil {
				return opNow{}, fmt.Errorf("no question %q", id)
			}
			return opNow{name: opChatName(t), project: it.ProjectID, values: map[string]string{"question": it.Body}}, nil
		},
		value: func(_ *Engine, _ opNow, v string) (map[string]string, error) {
			after := map[string]string{"answer": opText(v)}
			if m, ok := opJSON(v).(map[string]any); ok {
				var err error
				if after, err = opOptions(m, []string{"answer"}); err != nil {
					return nil, err
				}
			}
			if n := utf8.RuneCountInString(after["answer"]); n == 0 || n > opMessageMax {
				return nil, fmt.Errorf("value is the answer, at most %d characters", opMessageMax)
			}
			return after, nil
		},
		check: func(_ context.Context, e *Engine, id string, after map[string]string) error {
			it, err := opQuestion(e, id)
			if err != nil {
				return err
			}
			_, err = opAskOf(it).answer(after["answer"])
			return err
		},
		work: func(_ context.Context, e *Engine, id string, after map[string]string) (string, error) {
			it, err := e.st.InboxItem(id)
			if err != nil {
				return "", err
			}
			return it.ThreadID, e.answerInbox(id, after["answer"], false, fromOperator)
		},
		effects: func(e *Engine, now opNow, _ map[string]string) []string {
			return []string{"The question: " + opCardText(e, now.values["question"], 600), "The agent carries on with this answer, as Operator's, approved by you", opHearsBack}
		}},

	"mark_done": {target: "chat", verb: "Mark a chat done", compare: []string{"status", "archived"}, help: "no value: the chat's work is finished, so it is archived and its container and workspace are freed. Only when the user says it's finished",
		fields: []opField{{name: "status", label: "State"}},
		read:   opReadChat,
		value: func(_ *Engine, now opNow, _ string) (map[string]string, error) {
			if now.values["archived"] == "yes" {
				return nil, errors.New("it is archived already")
			}
			return map[string]string{"status": "done"}, nil
		},
		check: func(_ context.Context, e *Engine, id string, _ map[string]string) error {
			t, err := e.st.Thread(id)
			switch {
			case err != nil:
				return err
			case isMainChat(t):
				return ErrMainChat
			case working(t) || e.busy(id): // (the user's own Mark done would stop it)
				return errors.New("it is still working: wait for it to finish, or stop it first")
			}
			return nil
		},
		apply: func(ctx context.Context, e *Engine, id string, _ map[string]string) error {
			_, err := e.UserMarkDone(ctx, id, false) // (never discarding: unsaved work refuses it)
			return err
		},
		effects: func(*Engine, opNow, map[string]string) []string {
			return []string{"It and its agents are archived, their containers and workspaces freed; transcripts and published branches are kept",
				"Nothing is done if any of them is still working or has work that isn't committed"}
		}},

	"create_automation": {target: "project", verb: "Create an automation", titled: "name", compare: []string{}, help: "value: {\"name\", \"task\": what each run is told, complete on its own, \"cron\": five fields, or \"once_at\": \"YYYY-MM-DD HH:MM\", \"tz\": a zone name (the server's when left out), \"repos\": [names] (all when left out), \"model\": a model id (the project's when left out), \"mode\": \"agent\" (under the project's coordinator, the default) or \"chat\" (a chat of its own), \"notify\": \"never\"|\"attention\"|\"always\", \"after\": \"archive\"|\"keep\" its finished chats, \"allow_push\": true, \"allow_pr\": true}; the last two only when the user said its runs may push their branches or open pull requests",
		fields: opAutomationFields, read: opReadProjectOnly,
		value: func(_ *Engine, _ opNow, v string) (map[string]string, error) {
			after, err := opAutomationValue(v)
			if err == nil {
				opOnlyYes(after, "allow_push", "allow_pr")
				delete(after, "enabled")
				after["mode"] = cmp.Or(after["mode"], "agent")
			}
			return after, err
		},
		check: func(_ context.Context, e *Engine, id string, after map[string]string) error {
			x, err := opNewAutomation(id, after)
			if err != nil {
				return err
			}
			return e.normalizeAutomation(x, true)
		},
		work: func(_ context.Context, e *Engine, id string, after map[string]string) (string, error) {
			x, err := opNewAutomation(id, after)
			if err != nil {
				return "", err
			}
			return "", e.CreateAutomation(x, "")
		},
		effects: func(e *Engine, now opNow, after map[string]string) []string {
			return append(opNextRuns(after, ""), "Each run starts an agent in "+opCardName(e, now.name)+" by itself, until you switch the automation off")
		},
		warning: opPushWarning("allow_push", "allow_pr", "Lets its runs")},

	"edit_automation": {target: "automation", verb: "Change", compare: []string{"rev"}, help: "value: any of create_automation's fields, and \"enabled\": true or false",
		fields: opAutomationFields, read: opReadAutomationWhole,
		value: func(_ *Engine, now opNow, v string) (map[string]string, error) {
			after, err := opAutomationValue(v)
			if err != nil {
				return nil, err
			}
			for f, s := range after { // (compare is of its revision, so what stays as it is goes here)
				if now.values[f] == s {
					delete(after, f)
				}
			}
			for f, other := range map[string]string{"cron": "once_at", "once_at": "cron"} { // (one takes the other's place)
				if after[f] != "" && now.values[other] != "" {
					after[other] = ""
				}
			}
			return after, nil
		},
		check: func(_ context.Context, e *Engine, id string, after map[string]string) error {
			x, err := e.st.Automation(id)
			if err != nil {
				return err
			}
			p, err := opAutomationPatch(after, x.TZ)
			if err != nil {
				return err
			}
			p.apply(x)
			return e.normalizeAutomation(x, p.Cron != nil || p.OnceAt != nil || p.TZ != nil || (p.Enabled != nil && *p.Enabled))
		},
		work: func(_ context.Context, e *Engine, id string, after map[string]string) (string, error) {
			x, err := e.st.Automation(id)
			if err != nil {
				return "", err
			}
			p, err := opAutomationPatch(after, x.TZ)
			if err != nil {
				return "", err
			}
			_, err = e.UpdateAutomation(id, p, x.Rev, "")
			return "", err
		},
		effects: func(_ *Engine, now opNow, after map[string]string) []string {
			return append(opNextRuns(after, now.values["tz"]), "A run under way carries on as it started")
		},
		warning: func(e *Engine, now opNow, after map[string]string) string {
			for _, f := range []string{"task", "cron", "once_at", "tz", "repos", "model", "mode", "enabled", "allow_push", "allow_pr"} { // (what changes the work)
				if v, set := after[f]; set && v != "no" { // ("" is a choice: all, the project's)
					return opPushWarning("allow_push", "allow_pr", "Lets its runs")(e, now, after)
				}
			}
			return ""
		}},

	"run_automation": {target: "automation", verb: "Run", compare: []string{"rev"}, help: "no value: runs it once, now",
		fields: []opField{{name: "run", label: "Run"}},
		read: func(e *Engine, id string) (opNow, error) {
			now, err := opReadAutomationWhole(e, id)
			if err == nil {
				now.values["run"] = "on its timetable"
			}
			return now, err
		},
		value: func(*Engine, opNow, string) (map[string]string, error) {
			return map[string]string{"run": "once, now"}, nil
		},
		check: func(context.Context, *Engine, string, map[string]string) error { return nil },
		work: func(_ context.Context, e *Engine, id string, _ map[string]string) (string, error) {
			t, _, err := e.RunAutomation(id)
			if t == nil {
				return "", err
			}
			return t.ID, err
		},
		effects: func(e *Engine, now opNow, _ map[string]string) []string {
			return []string{"Its task: " + opCardText(e, now.values["task"], 600), "It runs with the automation's own permissions, and its timetable stays as it is", opHearsBack}
		},
		warning: opPushWarning("allow_push", "allow_pr", "Lets this run")},

	"edit_memory": {target: "project", verb: "Edit the memory of", compare: []string{}, help: "value: {\"file\": a memory file (project_memory lists them; RULES.md holds the user's rules, MEMORY.md facts), \"old\": exact text of it, which occurs once, to replace (left out: new is added as a line), \"new\": the text in its place (left out: old is removed)}",
		fields: []opField{{name: "file", label: "File"}, {name: "old", label: "Removed", show: opShowText, text: true}, {name: "new", label: "Added", show: opShowText, text: true}},
		read:   opReadProjectOnly,
		value: func(_ *Engine, _ opNow, v string) (map[string]string, error) {
			after, err := opOptions(opJSON(v), []string{"file", "old", "new"})
			if err != nil {
				return nil, err
			}
			for _, f := range []string{"old", "new"} {
				if after[f] == "" {
					delete(after, f)
				}
				if utf8.RuneCountInString(after[f]) > opTaskMax {
					return nil, fmt.Errorf("%s is at most %d characters: change less at once", f, opTaskMax)
				}
			}
			after["file"] = memRel(after["file"])
			return after, nil
		},
		check: func(_ context.Context, e *Engine, id string, after map[string]string) error {
			rel := after["file"]
			if strings.HasPrefix(rel, workDir) || strings.HasPrefix(rel, archiveDir) {
				return fmt.Errorf("%s is Switchboard's own record: it can't be edited", rel)
			}
			if dir, _ := path.Split(rel); !strings.HasPrefix(dir, "notes/") && rel != rulesFile && rel != indexFile {
				return fmt.Errorf("a memory file is %s, %s or notes/<topic>.md", rulesFile, indexFile)
			}
			cur, err := e.MemoryRead(id, rel)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			_, err = applyMemoryEdit(rel, cur, after["old"], after["new"])
			return err
		},
		work: func(_ context.Context, e *Engine, id string, after map[string]string) (string, error) {
			_, err := e.AgentMemoryEditSummary(id, "", after["file"], after["old"], after["new"], "Operator's proposal, approved by the user", true)
			return "", err
		},
		effects: func(e *Engine, now opNow, after map[string]string) []string {
			if after["file"] == rulesFile {
				return []string{"Every agent of " + opCardName(e, now.name) + " follows these rules from its next turn"}
			}
			return []string{"The agents of " + opCardName(e, now.name) + " find it from now on"}
		}},
}

// ---------- texts and permissions ----------

func opShowText(_ *Engine, v string) string { return v }

func opShowChatKind(_ *Engine, v string) string {
	if v == "orchestrator" {
		return "orchestrator: it starts agents of its own"
	}
	return v
}

// opCheckText: a text for an agent, as it is sent.
func opCheckText(what, text string, most int) error {
	switch {
	case text == "":
		return fmt.Errorf("value needs the %s's text", what)
	case utf8.RuneCountInString(text) > most:
		return fmt.Errorf("a %s is at most %d characters: say it shorter, or write a draft link for the user to edit", what, most)
	case strings.HasPrefix(text, "/"): // (it would read as a skill's or a command's)
		return fmt.Errorf("a %s that starts with / runs a skill or a command: write a draft link, and the user sends it themselves", what)
	}
	if bad := hiddenIn(text); bad != "" {
		return fmt.Errorf("the %s holds an invisible character (%s): it can't be proposed", what, bad)
	}
	return nil
}

// opCardText is a text others wrote as a card's server-written line quotes it: one line,
// masked for every project, scrubbed and clipped.
func opCardText(e *Engine, s string, n int) string {
	return clip(ScrubSecrets(e.ServerMask(AllProjects)(stripHidden(oneLine(s, 4*n)))), n)
}

// The permission a card may give, shown on it as fields of their own.
var (
	opMayPush = opField{name: "push", label: "May push its branch", show: opShowOr("no")}
	opMayPR   = opField{name: "pr", label: "May open a pull request", show: opShowOr("no")}
)

// opOnlyYes drops a permission not given: the card then says nothing of it.
func opOnlyYes(after map[string]string, flags ...string) {
	for _, f := range flags {
		if after[f] != "yes" {
			delete(after, f)
		}
	}
}

func opGrant(after map[string]string) store.Grant {
	return store.Grant{Push: after["push"] == "yes" || after["pr"] == "yes", PR: after["pr"] == "yes"}
}

// opPushWarning is the red line of a card that lets work leave the server, by a permission it
// gives or one its automation has already.
func opPushWarning(push, pr, who string) func(*Engine, opNow, map[string]string) string {
	return func(e *Engine, now opNow, after map[string]string) string {
		where := opCardName(e, e.projectLabel(now.project)) + "'s repositories"
		may := func(f string) bool {
			v, set := after[f]
			return v == "yes" || !set && now.values[f] == "yes"
		}
		switch {
		case may(pr):
			return who + " push its branch to " + where + " and open a pull request there"
		case may(push):
			return who + " push its branch to " + where
		}
		return ""
	}
}

// opReadProjectOnly is a project as where something new is made: its settings aren't what changes.
func opReadProjectOnly(e *Engine, id string) (opNow, error) {
	p, err := e.st.Project(id)
	if err != nil {
		return opNow{}, fmt.Errorf("no project %q", id)
	}
	return opNow{name: p.Name, project: p.ID, values: map[string]string{"default_model": p.DefaultModel}}, nil
}

// ---------- questions ----------

func opAskOf(it *store.InboxItem) (a Ask) {
	_ = json.Unmarshal(it.Ask, &a)
	return a
}

// opAnswerable: whether an approved card may answer the item: an agent's plain question. What
// gives a permission or changes a rule or a setting is answered on its own card only.
func opAnswerable(it *store.InboxItem) error {
	a := opAskOf(it)
	switch {
	case it.Kind != "question" || it.ThreadID == "":
		return errors.New("it isn't a question: the user answers it on its own card, in its chat")
	case it.Answered != 0:
		return errors.New("it is answered already")
	case a.Network != nil, a.PR != nil, a.Rule != "":
		return errors.New("it asks for a permission or a change of the user's rules: the user answers it on its own card, in its chat")
	}
	return nil
}

func opQuestion(e *Engine, id string) (*store.InboxItem, error) {
	it, err := e.st.InboxItem(id)
	if err != nil {
		return nil, fmt.Errorf("no question %q (waiting_on_you lists them)", id)
	}
	return it, opAnswerable(it)
}

// ---------- automations ----------

var opAutomationFields = []opField{{name: "name", label: "Name"}, {name: "task", label: "Task", show: opShowText, text: true},
	{name: "cron", label: "Timetable (cron)"}, {name: "once_at", label: "Once, at"}, {name: "tz", label: "Time zone", show: opShowOr("the server's")},
	{name: "repos", label: "Repositories", show: opShowOr("all")}, {name: "model", label: "Model", show: opShowModel("the project's")},
	{name: "mode", label: "Runs as", show: opShowRunMode}, {name: "notify", label: "Tells you"}, {name: "after", label: "Finished chats"},
	{name: "allow_push", label: "May push its branches", show: opShowOr("no")}, {name: "allow_pr", label: "May open pull requests", show: opShowOr("no")},
	{name: "enabled", label: "On"}}

func opShowRunMode(_ *Engine, v string) string {
	switch v {
	case "chat":
		return "a chat of its own"
	case "agent":
		return "an agent of the project's coordinator"
	}
	return v
}

const opTimeForm = "2006-01-02 15:04"

func opAutomationValue(v string) (map[string]string, error) {
	m, _ := opJSON(v).(map[string]any)
	if raw, ok := m["repos"]; ok {
		repos, err := opList(raw)
		if err != nil {
			return nil, err
		}
		m["repos"] = strings.Join(repos, ", ")
	}
	after, err := opOptions(m, []string{"name", "task", "cron", "once_at", "tz", "repos", "model", "mode", "notify", "after"}, "allow_push", "allow_pr", "enabled")
	if err != nil {
		return nil, err
	}
	if after["cron"] != "" && after["once_at"] != "" {
		return nil, errors.New("cron or once_at, not both: an automation runs on a timetable or once")
	}
	if utf8.RuneCountInString(after["task"]) > opTaskMax {
		return nil, fmt.Errorf("a task is at most %d characters", opTaskMax)
	}
	if bad := hiddenIn(after["task"]); bad != "" {
		return nil, fmt.Errorf("the task holds an invisible character (%s): it can't be proposed", bad)
	}
	return after, nil
}

// opReadAutomationWhole is an automation with every field a card may change.
func opReadAutomationWhole(e *Engine, id string) (opNow, error) {
	x, err := e.st.Automation(id)
	if err != nil {
		return opNow{}, fmt.Errorf("no automation %q", id)
	}
	once := ""
	if x.OnceAt > 0 {
		once = time.UnixMilli(x.OnceAt).In(opZone(x.TZ)).Format(opTimeForm)
	}
	return opNow{name: x.Name, project: x.ProjectID, values: map[string]string{"name": x.Name, "task": x.Task, "cron": x.Cron, "once_at": once, "tz": x.TZ,
		"repos": strings.Join(x.Repos, ", "), "model": x.Model, "mode": modeName(x.Mode), "notify": x.Notify, "after": x.After,
		"allow_push": opYes(x.AllowPush), "allow_pr": opYes(x.AllowPR), "enabled": opYes(x.Enabled), "rev": fmt.Sprint(x.Rev)}}, nil
}

func opZone(tz string) *time.Location {
	if tz != "" {
		if l, err := time.LoadLocation(tz); err == nil {
			return l
		}
	}
	return time.Local
}

// opAutomationPatch is the change to an automation's fields, as the API takes it. tz: the zone
// its one-off time is read in, unless the change sets another.
func opAutomationPatch(after map[string]string, tz string) (AutomationPatch, error) {
	set := func(k string) *string {
		if v, ok := after[k]; ok {
			return &v
		}
		return nil
	}
	flag := func(k string) *bool {
		if v, ok := after[k]; ok {
			b := v == "yes"
			return &b
		}
		return nil
	}
	p := AutomationPatch{Name: set("name"), Task: set("task"), Cron: set("cron"), TZ: set("tz"), Model: set("model"), Mode: set("mode"),
		Notify: set("notify"), After: set("after"), AllowPush: flag("allow_push"), AllowPR: flag("allow_pr"), Enabled: flag("enabled")}
	if v, ok := after["repos"]; ok {
		repos := opSplit(v)
		p.Repos = &repos
	}
	if v, ok := after["once_at"]; ok {
		var ms int64
		if v != "" {
			if z, ok := after["tz"]; ok {
				tz = z
			}
			at, err := time.ParseInLocation(opTimeForm, v, opZone(tz))
			if err != nil {
				return p, errors.New(`once_at is "YYYY-MM-DD HH:MM"`)
			}
			ms = at.UnixMilli()
		}
		p.OnceAt = &ms
	}
	return p, nil
}

func opNewAutomation(project string, after map[string]string) (*store.Automation, error) {
	p, err := opAutomationPatch(after, "")
	if err != nil {
		return nil, err
	}
	x := &store.Automation{ProjectID: project, Enabled: true}
	p.apply(x)
	return x, nil
}

// opNextRuns says when an automation runs next, for a card that sets its timetable.
func opNextRuns(after map[string]string, tz string) []string {
	if after["cron"] == "" && after["once_at"] == "" {
		return nil
	}
	p, err := opAutomationPatch(after, tz)
	if err != nil {
		return nil
	}
	x := store.Automation{TZ: tz}
	p.apply(&x)
	next, describe, err := PreviewTimetable(x.Cron, x.OnceAt, x.TZ)
	if err != nil || len(next) == 0 {
		return nil
	}
	return []string{describe + "; next on " + time.UnixMilli(next[0]).In(opZone(x.TZ)).Format("Monday 2 January 2006, 15:04 MST")}
}
