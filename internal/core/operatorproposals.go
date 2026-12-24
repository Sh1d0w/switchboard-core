package core

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// ---------- Operator's proposals ----------

// Operator changes nothing itself. A change it suggests is a proposal: a card the server writes
// from its own templates (the title, the target, the diff, the effects, the warning), with the
// model's one-line note as the only text it wrote. The change is checked as the API checks it
// (the Engine's Check* methods) when it's proposed, and stored with the values it changes
// from. Approving it applies it under one lock: the values are read again, and when one differs
// from those it was proposed against, nothing is applied (stale); otherwise it goes through the
// same Engine method the API's route does, and the audit keeps a row. No tool answers one: only
// the user's POST …/answer does.
//
// One kind changes no setting: send_message, a message for a chat. Its text is the model's (the
// one thing on a card that is, besides the note), shown whole and stored as it will be sent:
// one a mask or the scrubber would change is refused, when proposed and again when approved (a
// secret registered in between: opUnsafe). Approved, it is the user's message in
// every way (postUserMessage, as POST /threads/{id}/messages), marked `via: operator`. It is
// sent once: an approval the server stopped in ends failed, never sent again.

// opKind is one kind of change.
type opKind struct {
	target string    // what it changes: model | project | machine | automation | chat | server
	fields []opField // the fields it may change, in the card's order
	help   string    // its value, for the tool's description
	// verb: the title's ("Change": "Change Harbor Lights · Machines")
	verb string
	// read is the target as it is: its name, its project ("" none) and the fields' values
	read func(e *Engine, id string) (opNow, error)
	// value reads the model's value (text: JSON for an object or a list) into the fields' new
	// values (only those it changes)
	value func(e *Engine, now opNow, v string) (map[string]string, error)
	// check says whether the API would take the change now; apply makes it
	check func(ctx context.Context, e *Engine, id string, after map[string]string) error
	apply func(ctx context.Context, e *Engine, id string, after map[string]string) error
	// effects: what the change does beyond its fields (server-written lines)
	effects func(e *Engine, now opNow, after map[string]string) []string
	// warning: a red line when the change sends data somewhere new ("" none)
	warning func(e *Engine, now opNow, after map[string]string) string
}

// opField is one field of a kind: its name, its card label, and how a value shows.
type opField struct {
	name, label string
	show        func(e *Engine, v string) string // nil: as it is, "(none)" when empty
}

// opNow is a target as it is now.
type opNow struct {
	name, project string
	values        map[string]string
}

// opPlan is what a proposal stores of its change: the fields' values it was proposed against,
// and those it sets.
type opPlan struct {
	Before map[string]string `json:"before"`
	After  map[string]string `json:"after"`
}

const opNoteMax = 200 // the model's note, in characters

// opFreeText: the fields whose value is the model's own text (the others are ids, numbers and
// fixed words): the scrubber reads these too before one is stored (opProposal).
var opFreeText = map[string]bool{"label": true, "machines": true, "allow": true, "text": true}

// opSendMessage is the kind that sends a chat a message, and opMessageMax its text's length in
// characters. It isn't a setting: nothing is compared but whether the chat is still there and
// out of the archive, and it is sent once (opApply, opReconcileProposals).
const (
	opSendMessage = "send_message"
	opMessageMax  = 4000
)

// opApplyingSetting names the proposal whose approved change is being made ("" none): what a
// stop in the middle leaves for opReconcileProposals.
const opApplyingSetting = "operator_applying"

// opKinds are the kinds Operator may propose. There is no server-wide default effort to set
// (efforts are per chat and per project), so set_default_effort isn't one.
var opKinds = map[string]*opKind{
	"set_model_label": {target: "model", verb: "Change", help: `value: the display name ("" for the vendor's)`,
		fields: []opField{{name: "label", label: "Display name", show: opShowOr("the vendor's")}},
		read:   opReadModel,
		value: func(_ *Engine, _ opNow, v string) (map[string]string, error) {
			label, err := ModelLabel(opText(v))
			return map[string]string{"label": label}, err
		},
		check: func(_ context.Context, e *Engine, id string, after map[string]string) error {
			return e.CheckModelPatch(id, opModelPatch(after))
		},
		apply: func(_ context.Context, e *Engine, id string, after map[string]string) error {
			_, err := e.PatchModel(id, opModelPatch(after))
			return err
		},
		effects: func(*Engine, opNow, map[string]string) []string {
			return []string{"Every app and agent shows the model by this name", "Nothing running is restarted"}
		}},
	"set_model_prices": {target: "model", verb: "Change", help: "value: {\"price_in\", \"price_out\", \"price_cached\"}, USD per million tokens, any of them",
		fields: []opField{{name: "price_in", label: "Input price", show: opShowPrice}, {name: "price_out", label: "Output price", show: opShowPrice},
			{name: "price_cached", label: "Cached input price", show: opShowPrice}},
		read: opReadModel,
		value: func(_ *Engine, _ opNow, v string) (map[string]string, error) {
			return opNumbers(opJSON(v), []string{"price_in", "price_out", "price_cached"}, 0, 10000, false, "prices are USD per million tokens, from 0 to 10000")
		},
		check: func(_ context.Context, e *Engine, id string, after map[string]string) error {
			return e.CheckModelPatch(id, opModelPatch(after))
		},
		apply: func(_ context.Context, e *Engine, id string, after map[string]string) error {
			_, err := e.PatchModel(id, opModelPatch(after))
			return err
		},
		effects: func(*Engine, opNow, map[string]string) []string {
			return []string{"Costs from now on use these prices; what was spent before keeps its cost"}
		}},
	"set_model_context": {target: "model", verb: "Change", help: "value: the context size in tokens, 4096 to 10,000,000 (0: what the endpoint reports)",
		fields: []opField{{name: "context", label: "Context size", show: opShowContext}},
		read:   opReadModel,
		value: func(_ *Engine, _ opNow, v string) (map[string]string, error) {
			out, err := opNumbers(map[string]any{"context": opJSON(v)}, []string{"context"}, 0, 10_000_000, true, "the context size is a number of tokens, 4096 to 10,000,000 (0 uses what the endpoint reports)")
			if err == nil && out["context"] != "0" {
				if n, _ := strconv.Atoi(out["context"]); n < 4096 {
					return nil, errors.New("a context size is between 4096 and 10,000,000 tokens (0 uses what the endpoint reports)")
				}
			}
			return out, err
		},
		check: func(_ context.Context, e *Engine, id string, after map[string]string) error {
			return e.CheckModelPatch(id, opModelPatch(after))
		},
		apply: func(_ context.Context, e *Engine, id string, after map[string]string) error {
			_, err := e.PatchModel(id, opModelPatch(after))
			return err
		},
		effects: func(*Engine, opNow, map[string]string) []string {
			return []string{"Running chats on its provider take the new size after their current turn"}
		}},
	"set_project_models": {target: "project", verb: "Change", help: "value: {\"default_model\", \"default_agent_model\", \"fallback_model\"}, model ids (\"\" for none), and \"default_agent_effort\", the agent model's reasoning effort, one it takes (\"\" for the default); any of them",
		fields: []opField{{name: "default_model", label: "Default model", show: opShowModel("none")}, {name: "default_agent_model", label: "Agent model", show: opShowModel("the starting chat's")},
			{name: "default_agent_effort", label: "Agent model's effort", show: opShowOr("the default")},
			{name: "fallback_model", label: "Fallback model", show: opShowModel("none: wait")}},
		read: opReadProject,
		value: func(e *Engine, now opNow, v string) (map[string]string, error) {
			out, err := opStrings(opJSON(v), "default_model", "default_agent_model", "default_agent_effort", "fallback_model")
			if err != nil {
				return nil, err
			}
			model, changed := out["default_agent_model"]
			if _, given := out["default_agent_effort"]; changed && !given && now.values["default_agent_effort"] != "" {
				if e.CheckEffort(model, now.values["default_agent_effort"]) != nil { // (the save drops it: the card says so)
					out["default_agent_effort"] = ""
				}
			}
			return out, nil
		},
		check: opCheckProject, apply: opApplyProject,
		effects: func(*Engine, opNow, map[string]string) []string {
			return []string{"Chats and agents started from now on use it; running chats keep their model"}
		},
		warning: opModelWarning("default_model", "default_agent_model", "fallback_model")},
	"set_project_effort": {target: "project", verb: "Change", help: "value: the reasoning effort (minimal, low, medium, high, xhigh, max; \"\" for the model's default)",
		fields: []opField{{name: "default_effort", label: "Default effort", show: opShowOr("the model's default")}},
		read:   opReadProject,
		value: func(_ *Engine, _ opNow, v string) (map[string]string, error) {
			return map[string]string{"default_effort": opText(v)}, nil
		},
		check: opCheckProject, apply: opApplyProject,
		effects: func(*Engine, opNow, map[string]string) []string {
			return []string{"Chats that set no effort use it from their next request"}
		}},
	"set_project_stage": {target: "project", verb: "Change", help: "value: {\"stage\": \"planner\"|\"advisor\"|\"tester\"|\"reviewer\", \"model\": a model id (\"\" for none), \"effort\": one the model takes (left out: the default)}; one stage a proposal",
		fields: []opField{{name: "planner", label: "Planner", show: opShowStage}, {name: "advisor", label: "Advisor", show: opShowStage},
			{name: "tester", label: "Tester", show: opShowStage}, {name: "reviewer", label: "Reviewer", show: opShowStage}},
		read: opReadProject,
		value: func(_ *Engine, _ opNow, v string) (map[string]string, error) {
			m, err := opStrings(opJSON(v), "stage", "model", "effort")
			if err != nil {
				return nil, err
			}
			if _, ok := m["model"]; !ok || !slices.Contains(store.StageNames, m["stage"]) {
				return nil, fmt.Errorf("value needs a stage (%s) and a model (\"\" for none)", strings.Join(store.StageNames, ", "))
			}
			return map[string]string{m["stage"]: opStage(store.StageAgent{Model: m["model"], Effort: m["effort"]})}, nil
		},
		check: opCheckProject, apply: opApplyProject,
		effects: func(*Engine, opNow, map[string]string) []string {
			return []string{"Running chats learn of it after their current turn"}
		},
		warning: opModelWarning(store.StageNames...)},
	"set_project_resources": {target: "project", verb: "Change", help: "value: {\"docker\": \"on\"|\"off\", \"android\": \"on\"|\"off\", \"browser\": \"on\"|\"off\"}, any of them",
		fields: []opField{{name: "docker", label: "Docker for agents"}, {name: "android", label: "Android devices"}, {name: "browser", label: "Browser for agents"}},
		read:   opReadProject,
		value: func(_ *Engine, _ opNow, v string) (map[string]string, error) {
			out, err := opStrings(opJSON(v), "docker", "android", "browser")
			for k, s := range out {
				if s != "on" && s != "off" {
					return nil, fmt.Errorf("%s is on or off", k)
				}
			}
			return out, err
		},
		check: opCheckProject, apply: opApplyProject,
		effects: func(_ *Engine, _ opNow, after map[string]string) []string {
			if after["browser"] == "off" {
				return []string{"Running chats' browsers stop now (their profiles kept); the rest is got or lost when a chat's container next starts"}
			}
			return []string{"Running chats get or lose it when their container next starts"}
		}},
	"set_project_machines": {target: "project", verb: "Change", help: "value: the labels a chat's machine must ALL carry (a list; a chat starts only on a machine that has every one of them, so to let chats run on either of two machines give one label both carry, never one label of each; empty: any machine)",
		fields: []opField{{name: "machines", label: "Machines", show: opShowOr("any machine")}},
		read:   opReadProject,
		value: func(_ *Engine, _ opNow, v string) (map[string]string, error) {
			labels, err := opList(opJSON(v))
			return map[string]string{"machines": strings.Join(CleanLabels(labels), ", ")}, err
		},
		check: opCheckProject, apply: opApplyProject,
		effects: func(e *Engine, _ opNow, after map[string]string) []string {
			return []string{opMachinesEffect(e, opSplit(after["machines"])), "Nothing running is restarted"}
		}},
	"tighten_project_permissions": {target: "project", verb: "Tighten", help: "value: {\"permission\": \"ask\", \"network\": \"restricted\"|\"none\", \"allow\": [domains]}, any of them; only stricter than now",
		fields: []opField{{name: "permission", label: "Permission mode"}, {name: "network", label: "Network"}, {name: "allow", label: "Allowed domains", show: opShowOr("none")}},
		read:   opReadProject,
		value:  opTightenValue,
		check:  opCheckProject, apply: opApplyProject,
		effects: func(*Engine, opNow, map[string]string) []string {
			return []string{"Running chats switch after their current turn", "Agents may stop to ask you, or fail to reach sites they used"}
		}},
	"set_machine_limits": {target: "machine", verb: "Change", help: "value: {\"capacity\": chats at once (1-256), \"cache_gb\": its image cache in GiB (0: the default)}, either",
		fields: []opField{{name: "capacity", label: "Capacity (chats)"}, {name: "cache_gb", label: "Image cache (GiB)", show: opShowOr("the default (20)")}},
		read:   opReadMachine,
		value: func(_ *Engine, _ opNow, v string) (map[string]string, error) {
			out, err := opNumbers(opJSON(v), []string{"capacity", "cache_gb"}, 0, 65536, true, "capacity is 1 to 256 chats, cache_gb 1 to 65536 (0: the default), both whole numbers")
			if out["cache_gb"] == "0" {
				out["cache_gb"] = ""
			}
			return out, err
		},
		check: func(_ context.Context, e *Engine, id string, after map[string]string) error {
			m, err := opMachineWith(e, id, after)
			if err != nil {
				return err
			}
			return CheckMachine(m)
		},
		apply: func(_ context.Context, e *Engine, id string, after map[string]string) error {
			m, err := opMachineWith(e, id, after)
			if err != nil {
				return err
			}
			return e.UpdateMachine(m)
		},
		effects: func(*Engine, opNow, map[string]string) []string {
			return []string{"Placement uses it for the next chats that start", "Nothing running is moved or stopped"}
		}},
	"disable_automation": {target: "automation", verb: "Turn off", help: "no value",
		fields: []opField{{name: "enabled", label: "On"}},
		read:   opReadAutomation,
		value: func(_ *Engine, now opNow, _ string) (map[string]string, error) {
			if now.values["enabled"] != "yes" {
				return nil, errors.New("it is off already")
			}
			return map[string]string{"enabled": "no"}, nil
		},
		check: func(context.Context, *Engine, string, map[string]string) error { return nil },
		apply: func(_ context.Context, e *Engine, id string, _ map[string]string) error {
			return e.SetAutomationEnabled(id, false, "user", "Operator's proposal, approved by the user")
		},
		effects: func(*Engine, opNow, map[string]string) []string {
			return []string{"It doesn't run again until it's switched back on", "A run under way finishes"}
		}},
	"stop_chat": {target: "chat", verb: "Stop", help: "no value: stops the chat and its agents, as the user's Stop",
		fields: []opField{{name: "status", label: "State"}},
		read:   opReadChat,
		value: func(_ *Engine, now opNow, _ string) (map[string]string, error) {
			if s := now.values["status"]; s == "stopped" || s == "done" {
				return nil, fmt.Errorf("it is %s already", s)
			}
			return map[string]string{"status": "stopped"}, nil
		},
		check: func(context.Context, *Engine, string, map[string]string) error { return nil },
		apply: func(_ context.Context, e *Engine, id string, _ map[string]string) error {
			if err := e.UserStop(id, true); err != nil {
				return err
			}
			e.opTellChat(id, "Stopped by Operator, approved by you.")
			return nil
		},
		effects: func(*Engine, opNow, map[string]string) []string {
			return []string{"Its turn ends now, and its agents' too", "Its workspace and branch are kept: a message brings it back"}
		}},
	"restart_chat": {target: "chat", verb: "Restart", help: "no value: its container is stopped and started again",
		fields: []opField{{name: "status", label: "State"}},
		read:   opReadChat,
		value: func(_ *Engine, now opNow, _ string) (map[string]string, error) {
			if now.values["archived"] == "yes" {
				return nil, errors.New("it is archived")
			}
			return map[string]string{"status": "restarted"}, nil
		},
		check: func(context.Context, *Engine, string, map[string]string) error { return nil },
		apply: func(_ context.Context, e *Engine, id string, _ map[string]string) error {
			t, err := e.st.Thread(id)
			if err != nil {
				return err
			}
			e.StopContainer(id)
			e.wakeForUser(t)
			e.opTellChat(id, "Restarted by Operator, approved by you.")
			return nil
		},
		effects: func(*Engine, opNow, map[string]string) []string {
			return []string{"Its container is stopped and started again; a turn under way ends", "Its conversation, workspace and branch are kept"}
		}},
	"retry_start": {target: "chat", verb: "Retry", help: "no value: a chat whose start failed (state error) tries again",
		fields: []opField{{name: "status", label: "State"}},
		read:   opReadChat,
		value: func(_ *Engine, now opNow, _ string) (map[string]string, error) {
			if now.values["archived"] == "yes" { // (a retry would take it out of the archive, which the card doesn't say)
				return nil, errors.New("it is archived")
			}
			if now.values["status"] != "error" {
				return nil, fmt.Errorf("its start didn't fail (it is %s)", now.values["status"])
			}
			return map[string]string{"status": "starting"}, nil
		},
		check: func(context.Context, *Engine, string, map[string]string) error { return nil },
		apply: func(_ context.Context, e *Engine, id string, _ map[string]string) error {
			t, err := e.st.Thread(id)
			if err != nil {
				return err
			}
			e.wakeForUser(t)
			e.opTellChat(id, "Started again by Operator, approved by you.")
			return nil
		},
		effects: func(*Engine, opNow, map[string]string) []string {
			return []string{"Its start is tried again, on the machine placement picks"}
		}},
	opSendMessage: {target: "chat", verb: "Send a message", help: "value: the message's text, as the user asked for it to be said (plain text, at most 4000 characters, one message; it can't start with /). The user reads it whole on the card; approved, it reaches the chat as the user's own message",
		fields: []opField{{name: "text", label: "Message", show: func(_ *Engine, v string) string { return v }}},
		read:   opReadRecipient,
		value: func(_ *Engine, now opNow, v string) (map[string]string, error) {
			if err := opCanReceive(now); err != nil {
				return nil, err
			}
			text := strings.TrimSpace(v)
			switch {
			case text == "":
				return nil, errors.New("value is the message's text")
			case utf8.RuneCountInString(text) > opMessageMax:
				return nil, fmt.Errorf("a message is at most %d characters: say it shorter, or write a draft link for the user to edit", opMessageMax)
			case strings.HasPrefix(text, "/"): // (the server would run a skill with it, which the card doesn't say)
				return nil, errors.New("a message that starts with / runs a skill or a command: write a draft link, and the user sends it themselves")
			}
			if bad := hiddenIn(text); bad != "" {
				return nil, fmt.Errorf("the message holds an invisible character (%s): it can't be proposed", bad)
			}
			return map[string]string{"text": text}, nil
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
		apply: func(_ context.Context, e *Engine, id string, after map[string]string) error {
			// the user's own message in every way (queued while the agent works, mail, the wake),
			// with no grant of its own and nothing attached; its event says it came through Operator
			return e.postUserMessage(id, after["text"], store.Grant{}, nil, nil, "operator")
		},
		effects: func(e *Engine, now opNow, _ map[string]string) []string {
			out := []string{"The agent reads it as your message and acts on it with " + opCardName(e, e.projectLabel(now.project)) + "'s permissions"}
			switch now.values["delivery"] {
			case "machine":
				return append(out, "It waits until the chat's machine is back")
			case "queued":
				return append(out, "It waits for the agent's current step, then the agent reads it")
			}
			return append(out, "It starts the chat's next turn")
		}},
}

// opProposable are the kinds' names, sorted.
func opProposable() []string {
	out := make([]string, 0, len(opKinds))
	for k := range opKinds {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// opProposalHelp is the kinds for propose's description.
func opProposalHelp() string {
	var b strings.Builder
	for _, k := range opProposable() {
		fmt.Fprintf(&b, "%s (target: a %s; %s). ", k, opKinds[k].target, opKinds[k].help)
	}
	return strings.TrimSpace(b.String())
}

// opTellChat shows the user, in a chat, what Operator's approved change did to it.
func (e *Engine) opTellChat(id, msg string) {
	if t, err := e.st.Thread(id); err == nil {
		e.Emit(t.ProjectID, t.ID, "warning", map[string]string{"message": msg}, false)
	}
}

// ---------- reading targets ----------

func opReadModel(e *Engine, id string) (opNow, error) {
	m, err := e.st.Model(id)
	if err != nil {
		return opNow{}, fmt.Errorf("no model %q", id)
	}
	f := func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
	return opNow{name: cmp.Or(m.Caps.Label, m.Name), values: map[string]string{"label": m.Caps.LabelUser,
		"price_in": f(m.Caps.PriceIn), "price_out": f(m.Caps.PriceOut), "price_cached": f(m.Caps.PriceCached), "context": strconv.Itoa(m.Caps.ContextUser)}}, nil
}

func opReadProject(e *Engine, id string) (opNow, error) {
	p, err := e.st.Project(id)
	if err != nil {
		return opNow{}, fmt.Errorf("no project %q", id)
	}
	now := opNow{name: p.Name, project: p.ID, values: map[string]string{"default_model": p.DefaultModel, "default_agent_model": p.DefaultAgentModel,
		"default_agent_effort": p.DefaultAgentEffort,
		"fallback_model":       p.FallbackModel, "default_effort": p.DefaultEffort, "docker": cmp.Or(p.Docker, "on"),
		"android": cmp.Or(p.Android, "off"), "browser": onOff(browserOn(p)), "machines": strings.Join(p.MachineLabels, ", "), "permission": p.Permission,
		"network": p.Network, "allow": strings.Join(p.Allow, ", ")}}
	for _, name := range store.StageNames {
		now.values[name] = opStage(*p.Stages.Slot(name))
	}
	return now, nil
}

func opReadMachine(e *Engine, id string) (opNow, error) {
	m, err := e.st.Machine(id)
	if err != nil {
		return opNow{}, fmt.Errorf("no machine %q", id)
	}
	cache := ""
	if m.DockerCacheMax > 0 {
		cache = strconv.FormatInt(m.DockerCacheMax>>30, 10)
	}
	return opNow{name: m.Name, values: map[string]string{"capacity": strconv.Itoa(m.Capacity), "cache_gb": cache}}, nil
}

func opReadAutomation(e *Engine, id string) (opNow, error) {
	x, err := e.st.Automation(id)
	if err != nil {
		return opNow{}, fmt.Errorf("no automation %q", id)
	}
	return opNow{name: x.Name, project: x.ProjectID, values: map[string]string{"enabled": opYes(x.Enabled)}}, nil
}

func opReadChat(e *Engine, id string) (opNow, error) {
	t, err := e.st.Thread(id)
	if err != nil {
		return opNow{}, fmt.Errorf("no chat %q", id)
	}
	return opNow{name: cmp.Or(t.Title, t.ID), project: t.ProjectID, values: map[string]string{"status": t.Status, "archived": opYes(t.Archived)}}, nil
}

// opReadRecipient is a chat as a message's recipient: opReadChat's values, whether it is a
// consult agent's ended chat (a read-only archive), and how a message sent now would reach it
// ("delivery": machine, its machine is offline; queued, its agent is in a turn; turn, it starts
// the next one). A chat whose project is gone is no chat.
func opReadRecipient(e *Engine, id string) (opNow, error) {
	now, err := opReadChat(e, id)
	if err != nil {
		return now, err
	}
	t, err := e.st.Thread(id)
	if err != nil {
		return opNow{}, fmt.Errorf("no chat %q", id)
	}
	if _, err := e.st.Project(t.ProjectID); err != nil {
		return opNow{}, fmt.Errorf("no chat %q", id)
	}
	now.values["consult"] = t.Consult
	delivery := "turn"
	if t.MachineID != "" && !e.machineOnline(t.MachineID) {
		delivery = "machine"
	} else if rt := e.liveRuntime(t.ID); rt != nil {
		rt.mu.Lock()
		if (rt.busy || rt.handed) && !rt.compacting { // (as putUserMail says "queued")
			delivery = "queued"
		}
		rt.mu.Unlock()
	}
	now.values["delivery"] = delivery
	return now, nil
}

// opCanReceive: whether a message may be proposed for (and sent to) the chat as it is.
func opCanReceive(now opNow) error {
	if now.values["archived"] == "yes" { // (a message would take it out of the archive, which the card doesn't say)
		return errors.New("it is archived")
	}
	if now.values["consult"] == consultEnded {
		return errConsultEnded
	}
	return nil
}

// opCardName is a name (a project's, a chat's) as a card's server-written line carries it: one
// line, masked for every project, scrubbed and clipped.
func opCardName(e *Engine, name string) string {
	return clip(ScrubSecrets(e.ServerMask(AllProjects)(stripHidden(oneLine(name, 4*opTitleMax)))), opTitleMax)
}

// opUnsafe is the first field (by name) of a change whose value the mask of the conversation's
// scope or, for the model's own text, the scrubber would change ("" none): what is refused when
// proposed (opProposal), and again when approved (opApply), since a secret registered in between
// is masked from then on.
func (e *Engine) opUnsafe(scope string, after map[string]string) string {
	mask := e.ServerMask(opMaskScope(scope))
	fields := slices.Sorted(maps.Keys(after))
	for _, f := range fields {
		v := after[f]
		safe := mask(stripHidden(v))
		if opFreeText[f] {
			safe = ScrubSecrets(safe)
		}
		if safe != v {
			return f
		}
	}
	return ""
}

// opMasked is a proposal as an app reads it: masked for its conversation's scope, as its events
// are (opEmit). What was stored passed the mask when it was proposed; a secret registered since
// is masked here too.
func (e *Engine) opMasked(p *store.OpProposal) *store.OpProposal {
	raw, err := json.Marshal(p)
	if err != nil {
		return p
	}
	out := *p // (the fields apps never read stay as they are)
	out.Target, out.Changes, out.Effects = store.OpTarget{}, nil, nil
	if json.Unmarshal(e.ServerMaskJSON(opMaskScope(p.Scope))(raw), &out) != nil {
		return p
	}
	return &out
}

func opYes(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// ---------- values ----------

// opJSON reads a value written as JSON (an object, a list, a number); text that isn't JSON is
// the text itself.
func opJSON(v string) any {
	var out any
	if err := json.Unmarshal([]byte(v), &out); err != nil {
		return strings.TrimSpace(v)
	}
	return out
}

// opText reads a value that is text (written as a JSON string, or as it is).
func opText(v string) string {
	if s, ok := opJSON(v).(string); ok {
		return s
	}
	return strings.TrimSpace(v)
}

// opStrings reads an object's string fields (only those it has).
func opStrings(v any, keys ...string) (map[string]string, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("value is an object with any of: %s", strings.Join(keys, ", "))
	}
	out := map[string]string{}
	for _, k := range keys {
		if raw, ok := m[k]; ok {
			s, ok := raw.(string)
			if !ok {
				return nil, fmt.Errorf("%s is a string", k)
			}
			out[k] = strings.TrimSpace(s)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("value changes nothing: give any of %s", strings.Join(keys, ", "))
	}
	return out, nil
}

// opNumbers reads an object's number fields (only those it has), each lo..hi; whole: whole
// numbers only (a fraction would show on the card and be dropped by the change).
func opNumbers(v any, keys []string, lo, hi float64, whole bool, bounds string) (map[string]string, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("value is an object with any of: %s", strings.Join(keys, ", "))
	}
	out := map[string]string{}
	for _, k := range keys {
		raw, ok := m[k]
		if !ok {
			continue
		}
		n, ok := raw.(float64)
		if !ok || math.IsNaN(n) || n < lo || n > hi || (whole && n != math.Trunc(n)) {
			return nil, errors.New(bounds)
		}
		out[k] = strconv.FormatFloat(n, 'f', -1, 64)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("value changes nothing: give any of %s", strings.Join(keys, ", "))
	}
	return out, nil
}

// opList reads a list of strings (or one comma-separated string).
func opList(v any) ([]string, error) {
	switch x := v.(type) {
	case string:
		return opSplit(x), nil
	case []any:
		out := make([]string, 0, len(x))
		for _, s := range x {
			str, ok := s.(string)
			if !ok {
				return nil, errors.New("value is a list of strings")
			}
			out = append(out, str)
		}
		return out, nil
	case nil:
		return nil, nil
	}
	return nil, errors.New("value is a list of strings")
}

func opSplit(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// opTightenValue reads a tightening of a project's permissions: each field only stricter than
// it is now (ask over auto; none over restricted over open; fewer allowed domains).
func opTightenValue(_ *Engine, now opNow, v string) (map[string]string, error) {
	m, ok := opJSON(v).(map[string]any)
	if !ok {
		return nil, errors.New("value is an object with any of: permission, network, allow")
	}
	out := map[string]string{}
	for _, k := range []string{"permission", "network"} {
		if raw, ok := m[k]; ok && raw != nil {
			s, ok := raw.(string)
			if !ok {
				return nil, fmt.Errorf("%s is a string", k)
			}
			out[k] = strings.TrimSpace(s)
		}
	}
	if p, ok := out["permission"]; ok && p != "ask" {
		return nil, errors.New("permission can only be tightened to ask")
	}
	rank := map[string]int{"open": 0, "restricted": 1, "none": 2}
	network := now.values["network"]
	if n, ok := out["network"]; ok {
		r, known := rank[n]
		if !known || r < rank[network] {
			return nil, errors.New("network can only be tightened: open → restricted → none")
		}
		network = n
	}
	if raw, ok := m["allow"]; ok && raw != nil {
		allow, err := opList(raw)
		if err != nil {
			return nil, err
		}
		if network != "restricted" {
			return nil, errors.New("allowed domains apply to a restricted network only")
		}
		if now.values["network"] == "restricted" {
			for _, d := range allow {
				if !slices.Contains(opSplit(now.values["allow"]), d) {
					return nil, fmt.Errorf("%q isn't allowed now: a tightening only takes domains away", d)
				}
			}
		}
		out["allow"] = strings.Join(allow, ", ")
	}
	if len(out) == 0 {
		return nil, errors.New("value changes nothing: give any of permission, network, allow")
	}
	return out, nil
}

// opProjectPatch is the change to a project's fields, as the API takes it.
func opProjectPatch(after map[string]string) ProjectPatch {
	var p ProjectPatch
	set := func(k string) *string {
		if v, ok := after[k]; ok {
			return &v
		}
		return nil
	}
	p.DefaultModel, p.DefaultAgentModel, p.FallbackModel = set("default_model"), set("default_agent_model"), set("fallback_model")
	p.DefaultAgentEffort = set("default_agent_effort")
	p.DefaultEffort, p.Docker, p.Android = set("default_effort"), set("docker"), set("android")
	for _, name := range store.StageNames {
		if v, ok := after[name]; ok {
			if p.Stages == nil {
				p.Stages = map[string]*StagePatch{}
			}
			a := opStageAgent(v)
			p.Stages[name] = &StagePatch{Model: &a.Model, Effort: a.Effort}
		}
	}
	p.Browser = set("browser")
	p.Permission, p.Network = set("permission"), set("network")
	if v, ok := after["machines"]; ok {
		labels := opSplit(v)
		p.MachineLabels = &labels
	}
	if v, ok := after["allow"]; ok {
		allow := opSplit(v)
		p.Allow = &allow
	}
	return p
}

func opCheckProject(ctx context.Context, e *Engine, id string, after map[string]string) error {
	return e.CheckProjectPatch(ctx, id, opProjectPatch(after))
}

func opApplyProject(ctx context.Context, e *Engine, id string, after map[string]string) error {
	_, err := e.PatchProject(ctx, id, opProjectPatch(after))
	return err
}

// opModelPatch is the change to a model's fields, as the API takes it.
func opModelPatch(after map[string]string) ModelPatch {
	var p ModelPatch
	num := func(k string) *float64 {
		if v, ok := after[k]; ok {
			n, _ := strconv.ParseFloat(v, 64)
			return &n
		}
		return nil
	}
	p.PriceIn, p.PriceOut, p.PriceCached = num("price_in"), num("price_out"), num("price_cached")
	if v, ok := after["context"]; ok {
		n, _ := strconv.Atoi(v)
		p.Context = &n
	}
	if v, ok := after["label"]; ok {
		p.Label = &v
	}
	return p
}

// opMachineWith is a machine with the change's values.
func opMachineWith(e *Engine, id string, after map[string]string) (*store.Machine, error) {
	m, err := e.st.Machine(id)
	if err != nil {
		return nil, err
	}
	if v, ok := after["capacity"]; ok {
		m.Capacity, _ = strconv.Atoi(v)
	}
	if v, ok := after["cache_gb"]; ok {
		n, _ := strconv.ParseInt(cmp.Or(v, "0"), 10, 64)
		m.DockerCacheMax = n << 30
	}
	return m, nil
}

// opMachinesEffect says where a project's chats can start once its machine labels are these:
// the machines that carry all of them (placement's rule: every label, and a machine that isn't
// draining), by name, with which are offline now; or that none does.
func opMachinesEffect(e *Engine, labels []string) string {
	if len(labels) == 0 {
		return "Chats can start on any machine"
	}
	ms, _ := e.st.Machines()
	var names []string
	offline := 0
	for _, m := range ms {
		if m.State != "active" || !hasLabels(m.Labels, labels) {
			continue
		}
		name := clip(oneLine(stripHidden(m.Name), 160), 40)
		if !e.machineOnline(m.ID) {
			offline++
			name += " (offline)"
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return "No machine has all of these labels now: chats can't start until one does"
	}
	slices.Sort(names)
	more := ""
	if len(names) > 6 {
		more = fmt.Sprintf(" and %d more", len(names)-6)
		names = names[:6]
	}
	out := "Chats can start only on a machine with all of these labels: " + strings.Join(names, ", ") + more
	if offline == len(names) && more == "" {
		out += ". None of them is online now: chats wait until one is"
	}
	return out
}

// ---------- how values show ----------

func opShowOr(empty string) func(*Engine, string) string {
	return func(_ *Engine, v string) string { return cmp.Or(v, empty) }
}

func opShowPrice(_ *Engine, v string) string {
	if v == "" || v == "0" {
		return "0 (free or unknown)"
	}
	return "$" + v + " / M tokens"
}

func opShowContext(_ *Engine, v string) string {
	if v == "" || v == "0" {
		return "what the endpoint reports"
	}
	n, _ := strconv.Atoi(v)
	return groupDigits(n) + " tokens"
}

func opShowModel(empty string) func(*Engine, string) string {
	return func(e *Engine, v string) string {
		if v == "" {
			return empty
		}
		// (its display name, else its name at its provider, then its id: the same on both sides
		// of a card, whether or not the vendor gave the model a name)
		if m, err := e.st.Model(v); err == nil {
			return cmp.Or(m.Caps.Label, m.Name) + " (" + v + ")"
		}
		return v
	}
}

// opStage is a stage slot as one field's value ("" none), and opStageAgent reads it back.
func opStage(a store.StageAgent) string {
	if a == (store.StageAgent{}) {
		return ""
	}
	b, _ := json.Marshal(a)
	return string(b)
}

func opStageAgent(v string) (a store.StageAgent) {
	_ = json.Unmarshal([]byte(v), &a)
	return a
}

func opShowStage(e *Engine, v string) string {
	a := opStageAgent(v)
	out := opShowModel("none")(e, a.Model)
	if a.Effort != "" {
		out += ", " + a.Effort + " effort"
	}
	return out
}

func (f opField) display(e *Engine, v string) string {
	if f.show != nil {
		return f.show(e, v)
	}
	return cmp.Or(v, "(none)")
}

// opModelWarning warns when a change of these model fields sends a project's data to a provider
// it didn't go to, off this computer and network.
func opModelWarning(fields ...string) func(*Engine, opNow, map[string]string) string {
	return func(e *Engine, now opNow, after map[string]string) string {
		var places []string                 // (every provider the change adds, not only the first field's)
		model := func(f, v string) string { // (a stage's field holds its effort too)
			if slices.Contains(store.StageNames, f) {
				return opStageAgent(v).Model
			}
			return v
		}
		for _, f := range fields {
			id := model(f, after[f])
			if id == "" {
				continue
			}
			m, err := e.st.Model(id)
			if err != nil {
				continue
			}
			pv, err := e.st.Provider(m.ProviderID)
			if err != nil || providerLocal(pv) {
				continue
			}
			if before, err := e.st.Model(model(f, now.values[f])); err == nil && before.ProviderID == pv.ID {
				continue
			}
			if place := providerPlace(pv); !slices.Contains(places, place) {
				places = append(places, place)
			}
		}
		if len(places) == 0 {
			return ""
		}
		return "Chats of " + now.name + " will send their conversations, code and files to " + strings.Join(places, " and ") + ", which is outside this computer and your network."
	}
}

// ---------- proposing ----------

// opPropose is the propose tool: it checks the change, writes the card and shows it.
func opPropose(c *opCallCtx, a opArgs) opResult {
	kind := a.str("kind")
	k := opKinds[kind]
	if k == nil {
		return opFail("no kind %q: one of %s", kind, strings.Join(opProposable(), ", "))
	}
	var value string // (text: a model may write an object or a list as it is, not as JSON text)
	switch v := a["value"].(type) {
	case string:
		value = v
	case nil:
	default:
		b, _ := json.Marshal(v)
		value = string(b)
	}
	p, err := c.e.opProposal(c.ctx, c.c, kind, a.str("target"), value, a.str("note"))
	if err != nil {
		return opResult{err: err, title: "Propose · " + kind}
	}
	var refs []store.OpRef
	if p.TargetProject != "" {
		ref := store.OpRef{ProjectID: p.TargetProject}
		if p.Target.Type == "chat" {
			ref.ChatID = p.Target.ID
		}
		refs = []store.OpRef{ref}
	}
	c.e.opEmit(c.c.ID, c.c.Scope, "op_proposal", p, false, refs...)
	c.e.opChanged(c.c.ID)
	return opResult{view: fmt.Sprintf("Proposed %s: %q. It waits for the user's answer on its card (it expires in %d hours); nothing has changed yet. You'll be told how it ended.",
		p.ID, p.Title, int(opProposalTTL/time.Hour)), title: "Propose · " + p.Title, refs: refs}
}

// opProposal checks a change and stores its card.
func (e *Engine) opProposal(ctx context.Context, c *store.OpConversation, kind, target, value, note string) (*store.OpProposal, error) {
	k := opKinds[kind]
	clean := func(s string, n int) string { // (the card is stored and sent as it is: masked and scrubbed here)
		return clip(ScrubSecrets(e.ServerMask(opMaskScope(c.Scope))(stripHidden(oneLine(s, 4*n)))), n)
	}
	note = clean(note, opNoteMax)
	if note == "" {
		return nil, errors.New("a note is required: why, in one line")
	}
	now, err := k.read(e, target)
	if err != nil {
		return nil, err
	}
	// A project conversation, which reads what the project's agents wrote, proposes changes to
	// that project only: not to another, and not to what every project shares (a model, a
	// machine), which a Server conversation proposes.
	switch {
	case c.Scope != "" && now.project == "":
		return nil, fmt.Errorf("a %s is shared by every project, and this conversation is about %s only: the user opens a Server conversation to change it, or changes it in Settings", k.target, e.projectLabel(c.Scope))
	case c.Scope != "" && now.project != c.Scope:
		return nil, fmt.Errorf("this conversation is about %s only: for another project, the user opens a conversation there", e.projectLabel(c.Scope))
	}
	after, err := k.value(e, now, value)
	if err != nil {
		return nil, err
	}
	// What is stored is what is applied and what the card shows, as it is: a value the mask or
	// the scrubber would change (a secret, an invisible character) is refused, never rewritten.
	if f := e.opUnsafe(c.Scope, after); f != "" {
		return nil, fmt.Errorf("%s holds what looks like a secret, or invisible characters: it can't be proposed", f)
	}
	if err := k.check(ctx, e, target, after); err != nil {
		return nil, err
	}
	plan := opPlan{Before: map[string]string{}, After: after}
	var changes []store.OpChange
	var labels []string
	for _, f := range k.fields {
		v, ok := after[f.name]
		if !ok {
			continue
		}
		plan.Before[f.name] = now.values[f.name]
		if v == now.values[f.name] && k.target != "chat" {
			delete(after, f.name)
			continue
		}
		changes = append(changes, store.OpChange{Field: f.name, Label: f.label, Before: f.display(e, now.values[f.name]), After: f.display(e, v)})
		labels = append(labels, f.label)
	}
	if len(changes) == 0 {
		return nil, errors.New("it is set that way already: nothing to change")
	}
	for f := range plan.Before {
		if _, ok := after[f]; !ok {
			delete(plan.Before, f)
		}
	}
	if k.target == "chat" { // (a chat's state is compared, and whether it's archived, which isn't shown: a restart takes it out of the archive)
		plan.Before = map[string]string{"status": now.values["status"], "archived": now.values["archived"]}
	}
	if kind == opSendMessage { // (a message isn't a value to compare, and the chat's state moves on its own: only the archive is)
		plan.Before = map[string]string{"archived": now.values["archived"]}
	}
	raw, _ := json.Marshal(plan)
	name := clean(now.name, opTitleMax)
	title := k.verb + " " + name
	if k.verb == "Change" || k.verb == "Tighten" {
		title += " · " + strings.Join(labels, ", ")
	}
	if kind == opSendMessage { // ("Send a message · Booking flow (Harbor Lights)")
		title = k.verb + " · " + name + " (" + clean(e.projectLabel(now.project), opTitleMax) + ")"
	}
	p := &store.OpProposal{ConversationID: c.ID, Scope: c.Scope, Kind: kind, Title: title,
		Target: store.OpTarget{Type: k.target, ID: target, Name: name}, TargetProject: now.project,
		Changes: changes, Effects: k.effects(e, now, after), Note: note, Plan: raw, Expires: e.now().Add(opProposalTTL).UnixMilli()}
	if k.warning != nil {
		p.Warning = k.warning(e, now, after)
	}
	if p.Effects == nil {
		p.Effects = []string{}
	}
	switch err := e.st.AddOpProposal(p, opMaxWaiting); {
	case errors.Is(err, store.ErrOpTooManyWaiting):
		return nil, fmt.Errorf("%d of your proposals already wait for the user's answer: wait for those before proposing more", opMaxWaiting)
	case errors.Is(err, store.ErrNotFound):
		return nil, errOpDeleted
	case err != nil:
		return nil, err
	}
	return p, nil
}

// ---------- answering ----------

// OperatorProposals are the proposals (state "" every state), newest first, masked (opMasked).
func (e *Engine) OperatorProposals(state string) ([]store.OpProposal, error) {
	ps, err := e.st.OpProposals(state)
	for i := range ps {
		ps[i] = *e.opMasked(&ps[i])
	}
	return ps, err
}

// AnswerOperatorProposal is the user's answer to a proposal: "deny" ends it; "approve" applies
// it, unless it has expired, or what it changes is no longer as it was proposed against
// (stale: nothing applied), or applying fails (failed, with why). ErrConflict: it was answered
// already. It returns the proposal as it is now.
func (e *Engine) AnswerOperatorProposal(ctx context.Context, id, answer string) (*store.OpProposal, error) {
	if answer != "approve" && answer != "deny" {
		return nil, errors.New("answer is approve or deny")
	}
	// The answer is the user's, given: an app that goes away while it is applied (the request's
	// context ends) must not stop the change half-way, or fail a card whose change was checked.
	// Only a project's kinds read the context (PatchProject's checks); they get one that carries
	// the request's values and never its end.
	ctx = context.WithoutCancel(ctx)
	e.op.applyMu.Lock()
	defer e.op.applyMu.Unlock()
	p, err := e.st.OpProposal(id)
	if err != nil {
		return nil, err
	}
	if p.State != store.OpWaiting {
		return nil, fmt.Errorf("%w: the proposal is %s already", store.ErrConflict, p.State)
	}
	state, errText := store.OpDenied, ""
	if answer == "approve" {
		state, errText = e.opApply(ctx, p)
	}
	p, err = e.opResolve(p, state, answer, errText)
	if answer == "approve" && (err == nil || errors.Is(err, store.ErrNotFound)) { // (settled, or gone with its conversation)
		_ = e.st.SetSetting(opApplyingSetting, "")
	}
	if p != nil {
		p = e.opMasked(p)
	}
	return p, err
}

// opApply applies an approved proposal, as its state says.
func (e *Engine) opApply(ctx context.Context, p *store.OpProposal) (state, errText string) {
	if e.now().UnixMilli() > p.Expires {
		return store.OpExpired, ""
	}
	k := opKinds[p.Kind]
	var plan opPlan
	if k == nil || json.Unmarshal(p.Plan, &plan) != nil {
		return store.OpFailed, "this kind of change can't be applied by this server"
	}
	now, err := k.read(e, p.Target.ID)
	if err != nil {
		if p.Kind == opSendMessage { // (the chat, or its project, is gone: its delete cancels the card, so this is one that raced it)
			return store.OpStale, ""
		}
		return store.OpFailed, err.Error()
	}
	for f, v := range plan.Before {
		if now.values[f] != v {
			return store.OpStale, ""
		}
	}
	// (a restart or a retry wakes the chat, which takes it out of the archive: an archived chat
	// is never what such a card was written for, whatever it was proposed against)
	if k.target == "chat" && p.Kind != "stop_chat" && now.values["archived"] == "yes" {
		return store.OpStale, ""
	}
	if err := k.check(ctx, e, p.Target.ID, plan.After); err != nil {
		return store.OpFailed, err.Error()
	}
	// checked again as when it was proposed: a secret registered since must not be sent or set
	if f := e.opUnsafe(p.Scope, plan.After); f != "" {
		return store.OpFailed, fmt.Sprintf("%s now holds what looks like a secret (one registered after it was proposed), or invisible characters: nothing was changed or sent", f)
	}
	// (from here a stop leaves the change made and the proposal waiting: the mark says which one
	// the user approved, for opReconcileProposals)
	if err := e.st.SetSetting(opApplyingSetting, p.ID); err != nil {
		return store.OpFailed, "the approval couldn't be recorded, so nothing was changed: " + err.Error()
	}
	if err := k.apply(ctx, e, p.Target.ID, plan.After); err != nil {
		return store.OpFailed, err.Error()
	}
	return store.OpApplied, ""
}

// opResolve ends a proposal and tells the apps.
func (e *Engine) opResolve(p *store.OpProposal, state, answer, errText string) (*store.OpProposal, error) {
	p, err := e.st.ResolveOpProposal(p.ID, state, answer, errText)
	if err != nil {
		return nil, err
	}
	e.opEmit(p.ConversationID, p.Scope, "op_proposal", p, false)
	e.opChanged(p.ConversationID)
	return p, nil
}

// opReconcileProposals settles waiting proposals at boot. The one the user had approved when
// the server stopped (opApplyingSetting) is applied when its change is in place; when it isn't,
// nothing of it was made and it waits again, except a chat's (a stop, a restart), which can't
// be read back: that one failed, and says so. No other proposal is ever applied here: a change
// the user made by hand leaves its card waiting (approving it then finds it stale). And one past
// its time expires.
func (e *Engine) opReconcileProposals() {
	e.op.applyMu.Lock()
	defer e.op.applyMu.Unlock()
	ps, err := e.st.OpProposals(store.OpWaiting)
	if err != nil {
		log.Printf("operator: the waiting proposals: %v", err)
		return
	}
	applying := e.st.Setting(opApplyingSetting)
	for i := range ps {
		p := &ps[i]
		if p.ID == applying {
			k := opKinds[p.Kind]
			var plan opPlan
			switch {
			case k == nil || json.Unmarshal(p.Plan, &plan) != nil:
			case k.target == "chat":
				_, _ = e.opResolve(p, store.OpFailed, "approve", "The server stopped while this was being done: look at the chat to see whether it was.")
				continue
			default:
				if now, err := k.read(e, p.Target.ID); err == nil && opInPlace(now, plan.After) {
					_, _ = e.opResolve(p, store.OpApplied, "approve", "")
					continue
				}
			}
		}
		if e.now().UnixMilli() > p.Expires {
			_, _ = e.opResolve(p, store.OpExpired, "", "")
		}
	}
	if applying != "" {
		_ = e.st.SetSetting(opApplyingSetting, "")
	}
}

func opInPlace(now opNow, after map[string]string) bool {
	for f, v := range after {
		if now.values[f] != v {
			return false
		}
	}
	return len(after) > 0
}

// opExpireProposals ends the proposals past their time (the runtime's sweep calls it).
func (e *Engine) opExpireProposals() {
	ps, err := e.st.OpWaitingBefore(e.now().UnixMilli())
	if err != nil || len(ps) == 0 {
		return
	}
	if !e.op.applyMu.TryLock() { // (an approval is being applied, which can take a container's stop: the next sweep)
		return
	}
	defer e.op.applyMu.Unlock()
	for i := range ps {
		if _, err := e.opResolve(&ps[i], store.OpExpired, "", ""); err != nil && !errors.Is(err, store.ErrConflict) {
			log.Printf("operator: expiring %s: %v", ps[i].ID, err)
		}
	}
}
