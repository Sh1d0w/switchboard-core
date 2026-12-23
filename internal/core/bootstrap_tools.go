package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The agents' bootstrap tools. Any working chat of the project may read the bootstrap script
// (with the image's state and the end of its last build log, secrets masked). Changing it is
// only ever a proposal: the script runs as root when the image is built and can read the
// project's build secrets, so the user approves exactly the script the agent proposed (shown
// as a diff against the script it replaces), and only while the project still has the script
// and the build secrets the agent saw. Approving builds the image from it first; the script is
// saved only once that build succeeds, so a failing script never replaces a working one (and
// the agent's own next start still finds a working image). The agent is told how the build
// went, with the end of the log when it failed, so it can fix the script and propose again.

// maxBootstrap: the largest script an agent may propose.
const maxBootstrap = 64 << 10

var bootstrapTools = []ToolDef{
	{"project_bootstrap", "Read the project's bootstrap script (Project settings → Bootstrap script: it builds the image every chat starts from), the image's build state, the names of its build secrets and environment variables, and the end of the last build log. The script is also left in /work/.scratch/bootstrap.sh, exactly as saved, to edit.",
		obj(map[string]any{})},
	{"project_bootstrap_save", "Propose a new bootstrap script for the project: the WHOLE script, which replaces the current one (read it first with project_bootstrap). Give it as a file (file: edit /work/.scratch/bootstrap.sh, which project_bootstrap leaves) rather than copying a long script into script. Only when the user asks you to set, change or fix it. The user sees it as a diff and approves or declines it; once approved the image is built from it and, if that succeeds, it is saved. You get a message with the result (with the end of the build log when it fails). An empty script with clear=true removes it (chats then use the base image).",
		obj(map[string]any{
			"script": str("The complete new script, as it goes in the settings: no shebang (Switchboard adds `#!/usr/bin/env bash` and `set -euo pipefail`), one command per line, no secrets. Or give file instead"),
			"file":   str("Instead of script: a file in your workspace holding the complete new script, e.g. /work/.scratch/bootstrap.sh"),
			"clear":  map[string]any{"type": "boolean", "description": "true with an empty script: remove the bootstrap script"},
			"reason": str("One line: what the user asked for, or what this changes"),
			"notes":  str("Optional: what the user should add in Project settings themselves (build secrets, environment variables, a start hook)"),
		}, "reason")},
}

func init() { allTools = append(allTools, bootstrapTools...) }

// bootstrapSaveFor: proposing needs someone to answer, so not in an automation's run: neither
// the chat it started nor an agent that chat started.
func (e *Engine) bootstrapSaveFor(t *store.Thread) bool {
	cur := t
	for i := 0; cur != nil && i < 10; i++ {
		if cur.Automation != "" {
			return false
		}
		if cur.ParentID == "" {
			return true
		}
		cur, _ = e.st.Thread(cur.ParentID)
	}
	return cur == nil // (a missing parent: nothing to inherit from)
}

// bootstrapBase identifies what an approval was shown: the script it replaces and the build
// secrets the new script could read.
func bootstrapBase(script string, secrets []string) string {
	sum := sha256.Sum256([]byte(strings.TrimRight(script, "\n") + "\x00" + strings.Join(secrets, ",")))
	return hex.EncodeToString(sum[:8])
}

// buildSecretNames: the names (never the values) of the project's build-scope secrets, sorted.
func (e *Engine) buildSecretNames(projectID string) []string {
	secs, _ := e.st.Secrets(projectID)
	names := []string{}
	for _, s := range secs {
		if s.Scope == "build" {
			names = append(names, s.Name)
		}
	}
	slices.Sort(names)
	return names
}

// quoteLog shows build output to an agent: secrets masked, every line indented behind a bar,
// so nothing in it (a ``` line) can end the quote and pass for Switchboard's own words.
func (e *Engine) quoteLog(projectID, log string) string {
	lines := strings.Split(strings.TrimRight(e.maskText(projectID, tailLines(log, 60, 6000)), "\n"), "\n")
	for i, l := range lines {
		lines[i] = "  │ " + l
	}
	return strings.Join(lines, "\n")
}

// tailLines: the last n lines of s, at most max bytes.
func tailLines(s string, n, max int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return tail(strings.Join(lines, "\n"), max)
}

func (e *Engine) bootstrapTool(t *store.Thread, name string, a map[string]any) (string, error) {
	if name == "project_bootstrap" {
		return e.toolBootstrapRead(t)
	}
	if !e.bootstrapSaveFor(t) {
		return "", fmt.Errorf("a scheduled run can't change the bootstrap script; say in your report what should change")
	}
	return e.toolBootstrapSave(t, a)
}

func (e *Engine) toolBootstrapRead(t *store.Thread) (string, error) {
	p, err := e.st.Project(t.ProjectID)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	state := p.BuildStatus
	switch {
	case p.BuildReason == "no_machine":
		state = "not built yet: no machine was online to build it (it's built when one comes online, or at a chat's start)"
	case state == "" || state == "none":
		state = "not built yet"
	case p.BuildMachineName != "":
		state += " (on " + p.BuildMachineName + ")"
	}
	if strings.TrimSpace(p.Bootstrap) == "" {
		b.WriteString("The project has no bootstrap script: chats use Switchboard's base image as it is.\n")
	} else {
		fmt.Fprintf(&b, "Bootstrap script (%d lines; last image build: %s). It runs as root at image build time, below `#!/usr/bin/env bash` and `set -euo pipefail`:\n```bash\n",
			strings.Count(strings.TrimRight(p.Bootstrap, "\n"), "\n")+1, state)
		b.WriteString(strings.TrimRight(p.Bootstrap, "\n"))
		b.WriteString("\n```\n")
	}
	if names := e.buildSecretNames(p.ID); len(names) > 0 {
		fmt.Fprintf(&b, "Build secrets (read them at /run/secrets/<NAME>, only during the build): %s\n", strings.Join(names, ", "))
	} else {
		b.WriteString("Build secrets: none\n")
	}
	if len(p.Env) > 0 {
		keys := make([]string, 0, len(p.Env))
		for k := range p.Env {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		fmt.Fprintf(&b, "Environment variables for chats: %s\n", strings.Join(keys, ", "))
	}
	if strings.TrimSpace(p.BuildLog) != "" {
		fmt.Fprintf(&b, "End of the last build log (%s):\n%s\n", state, e.quoteLog(p.ID, p.BuildLog))
	}
	if e.st.PendingInbox(t.ID, "bootstrap_save") > 0 {
		b.WriteString("Your earlier proposal is still waiting for the user; a new one replaces it.\n")
	}
	return b.String(), nil
}

func (e *Engine) toolBootstrapSave(t *store.Thread, a map[string]any) (string, error) {
	script, ok := a["script"].(string)
	if !ok {
		return "", fmt.Errorf("script (or file) is required: the whole new script")
	}
	clear, _ := a["clear"].(bool)
	reason, _ := a["reason"].(string)
	notes, _ := a["notes"].(string)
	reason, notes = clip(strings.TrimSpace(reason), 200), clip(strings.TrimSpace(notes), 2000)
	if reason == "" {
		return "", fmt.Errorf("reason is required: what the user asked for")
	}
	script, err := e.bootstrapProposal(t.ProjectID, script, clear)
	if err != nil {
		return "", err
	}
	p, err := e.st.Project(t.ProjectID)
	if err != nil {
		return "", err
	}
	if strings.TrimRight(strings.ReplaceAll(p.Bootstrap, "\r\n", "\n"), "\n") == strings.TrimRight(script, "\n") {
		return "The project's bootstrap script already is exactly that; nothing to change.", nil
	}
	it, err := e.putBootstrapProposal(t, p, script, reason, notes)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Asked the user to approve this bootstrap script (%s). Once they do, the image is built from it and, if that works, it's saved; the result comes as a message that starts your next turn. Carry on with other work meanwhile, or end your turn if nothing else is left: don't wait or check for it.", it.ID), nil
}

// bootstrapProposal normalizes and checks a proposed script — the whole text the user will
// approve — for whoever proposes it (an agent's project_bootstrap_save, Operator's
// project_bootstrap_save): the same rules, so what a proposal can hold never depends on who
// proposed it. It returns the script normalized (no trailing newline games, the "\n" ending),
// or an error saying why nothing was proposed.
func (e *Engine) bootstrapProposal(projectID, script string, clear bool) (string, error) {
	script = strings.ReplaceAll(script, "\r\n", "\n")
	if strings.TrimSpace(script) == "" {
		if !clear {
			return "", fmt.Errorf("the script is empty; to remove the bootstrap script, pass clear=true (nothing was proposed)")
		}
		script = ""
	} else {
		script = strings.TrimRight(script, "\n") + "\n"
	}
	if len(script) > maxBootstrap {
		return "", fmt.Errorf("the script is %d KB; the limit is %d KB (nothing was proposed)", len(script)>>10, maxBootstrap>>10)
	}
	// what the user approves must be all there is: nothing invisible or reordered
	if !utf8.ValidString(script) {
		return "", fmt.Errorf("the script must be text (nothing was proposed)")
	}
	if h := hiddenIn(script); h != "" {
		return "", fmt.Errorf("the script contains a control or invisible character (%s); remove it (nothing was proposed)", h)
	}
	if e.maskText(projectID, script) != script { // the card would show it masked: never what's saved
		return "", fmt.Errorf("the script contains the value of one of the project's secrets; read build secrets from /run/secrets/<NAME> instead (nothing was proposed)")
	}
	return script, nil
}

// putBootstrapProposal asks the user to approve a script for a project, as a proposal of the
// chat t (the card shows in that chat, and the build's outcome is told to it): the inbox item,
// the superseding of t's earlier waiting proposals and the approval event — the one path from
// a proposal to the user's answer, whoever proposed it (an agent's tool, Operator's).
func (e *Engine) putBootstrapProposal(t *store.Thread, p *store.Project, script, reason, notes string) (*store.InboxItem, error) {
	op := "edit"
	switch {
	case script == "":
		op = "clear"
	case strings.TrimSpace(p.Bootstrap) == "":
		op = "create"
	}
	secrets := e.buildSecretNames(p.ID)
	body, _ := json.Marshal(map[string]string{"action": "bootstrap_save", "op": op, "project": p.Name, "project_id": p.ID,
		"script": script, "base": bootstrapBase(p.Bootstrap, secrets), "reason": reason, "notes": notes})
	it := &store.InboxItem{ProjectID: p.ID, ThreadID: t.ID, Kind: "approval", Body: string(body)}
	if err := e.st.PutInbox(it); err != nil {
		return nil, err
	}
	e.supersedeBootstrapProposals(t, it.ID) // a newer proposal from this chat replaces its earlier one
	e.Emit(p.ID, t.ID, "approval", map[string]any{"id": it.ID, "action": "bootstrap_save", "op": op, "project_id": p.ID, "project_name": p.Name,
		"script": script, "diff": lineDiff(strings.ReplaceAll(p.Bootstrap, "\r\n", "\n"), script, 3), "reason": reason, "notes": notes, "build_secrets": secrets}, false)
	return it, nil
}

// ---------- Operator's bootstrap tools ----------

// opProjectBootstrap is project_bootstrap for Operator: the project's script (a page at a
// time), the image's build state, the secrets' and variables' names, and the end of its last
// build's log — the newest build attempt's when the project has one (a chat's start's, or a
// proposal's, which the project's own log doesn't keep), else the project's build log.
func opProjectBootstrap(c *opCallCtx, a opArgs) opResult {
	p, err := c.project(a)
	if err != nil {
		return opResult{err: err}
	}
	e := c.e
	var b strings.Builder
	state := p.BuildStatus
	switch {
	case p.BuildReason == "no_machine":
		state = "not built yet: no machine was online to build it (it's built when one comes online, or at a chat's start)"
	case state == "" || state == "none":
		state = "not built yet"
	case p.BuildMachineName != "":
		state += " (on " + p.BuildMachineName + ")"
	}
	script := strings.TrimRight(strings.ReplaceAll(p.Bootstrap, "\r\n", "\n"), "\n")
	if script == "" {
		b.WriteString("The project has no bootstrap script: chats use Switchboard's base image as it is.\n")
	} else {
		fmt.Fprintf(&b, "Bootstrap script of %s (%d lines; last image build: %s). It runs as root at image build time, below `#!/usr/bin/env bash` and `set -euo pipefail`:\n```bash\n",
			e.projectLabel(p.ID), strings.Count(script, "\n")+1, state)
		b.WriteString(opPageOf(script, a.num("part", 1, 1, 1000)))
		b.WriteString("\n```\n")
	}
	if names := e.buildSecretNames(p.ID); len(names) > 0 {
		fmt.Fprintf(&b, "Build secrets (read them at /run/secrets/<NAME>, only during the build): %s\n", strings.Join(names, ", "))
	} else {
		b.WriteString("Build secrets: none\n")
	}
	if len(p.Env) > 0 {
		keys := make([]string, 0, len(p.Env))
		for k := range p.Env {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		fmt.Fprintf(&b, "Environment variables for chats: %s\n", strings.Join(keys, ", "))
	}
	logText, logState := "", ""
	if at, err := e.st.LastProjectBuildAttempt(p.ID); err == nil && at.Output != "" {
		logText, logState = at.Output, state
	} else if strings.TrimSpace(p.BuildLog) != "" {
		logText, logState = p.BuildLog, state
	}
	if logText != "" { // (short: chat_build_log pages a chat's whole build log)
		lines := strings.Split(strings.TrimRight(e.maskText(p.ID, tailLines(logText, 40, 3000)), "\n"), "\n")
		for i, l := range lines {
			lines[i] = "  │ " + l
		}
		fmt.Fprintf(&b, "End of the last build log (%s):\n%s\n", logState, strings.Join(lines, "\n"))
	}
	if ids, err := e.st.PendingBootstrapProposals(p.ID); err == nil && len(ids) > 0 {
		b.WriteString("Waiting for the user: ")
		for i, it := range ids {
			name := it.ThreadID
			if t, terr := e.st.Thread(it.ThreadID); terr == nil {
				name = opChatName(t) + " (" + t.ID + ")"
			}
			if i > 0 {
				b.WriteString("; ")
			}
			fmt.Fprintf(&b, "proposal %s in chat %s", it.ID, name)
		}
		b.WriteString(".\n")
	}
	return opResult{view: b.String(), title: "Bootstrap · " + e.projectLabel(p.ID), refs: opProjectRef(p.ID)}
}

// opProjectBootstrapSave proposes a bootstrap script for the user to approve, through the
// agent's project_bootstrap_save's own path (putBootstrapProposal): the same card, the same
// build-then-save on approval, the outcome told to the chat it's proposed in.
func opProjectBootstrapSave(c *opCallCtx, a opArgs) opResult {
	p, err := c.project(a)
	if err != nil {
		return opResult{err: err}
	}
	e := c.e
	reason := clip(strings.TrimSpace(a.str("reason")), 200)
	if reason == "" {
		return opFail("reason is required: what the user asked for")
	}
	notes := clip(strings.TrimSpace(a.str("notes")), 2000)
	script, err := e.bootstrapProposal(p.ID, a.str("script"), a.flag("clear"))
	if err != nil {
		return opResult{err: err}
	}
	if strings.TrimRight(strings.ReplaceAll(p.Bootstrap, "\r\n", "\n"), "\n") == strings.TrimRight(script, "\n") {
		return opResult{view: "The project's bootstrap script already is exactly that; nothing was proposed.",
			title: "Propose bootstrap script · " + e.projectLabel(p.ID), refs: opProjectRef(p.ID)}
	}
	// the chat the card shows in and hears the build's outcome from: named, else the
	// project's most recently used one
	var t *store.Thread
	if id := a.str("chat"); id != "" {
		if t, err = c.chat(id); err != nil {
			return opResult{err: err}
		}
		if t.ProjectID != p.ID { // (a server conversation may name any chat: the proposal is for this project's)
			return opFail("that chat is not in this project: name one of its chats (chat, from list_chats)")
		}
	} else if ts, terr := e.st.Threads(p.ID); terr == nil {
		sort.SliceStable(ts, func(i, j int) bool { return ts[i].Updated > ts[j].Updated })
		for i := range ts {
			if ts[i].ParentID == "" && ts[i].Automation == "" && ts[i].Consult == "" && !ts[i].Archived {
				t = &ts[i]
				break
			}
		}
		if t == nil {
			return opFail("the project has no chat to show the approval in: name one (chat, from list_chats)")
		}
	}
	if t == nil {
		return opFail("the project has no chat to show the approval in: name one (chat, from list_chats)")
	}
	it, err := e.putBootstrapProposal(t, p, script, reason, notes)
	if err != nil {
		return opResult{err: err}
	}
	return opResult{
		view: fmt.Sprintf("Asked the user to approve this bootstrap script (%s). The card shows in chat %s (%s), and their \"Needs you\" sheet links to it; nothing changes until they approve it: then the image is built from it and, if that build succeeds, the script is saved. The build's outcome is told to that chat. Carry on with other work meanwhile; don't wait or check for it.",
			it.ID, opChatName(t), t.ID),
		title: "Propose bootstrap script · " + e.projectLabel(p.ID), refs: opChatRef(t)}
}

// supersedeBootstrapProposals answers the chat's other waiting bootstrap proposals as
// declined, replaced by the newer one (keep).
func (e *Engine) supersedeBootstrapProposals(t *store.Thread, keep string) {
	ids, _ := e.st.PendingInboxItems(t.ID, "bootstrap_save")
	for _, id := range ids {
		if id == keep {
			continue
		}
		it, err := e.st.AnswerInbox(id, "deny")
		if err != nil { // (answered meanwhile)
			continue
		}
		_ = e.st.SetInboxOutcome(it.ID, "replaced") // (settled: the reconcile of answered proposals leaves it alone)
		e.Emit(it.ProjectID, it.ThreadID, "approval_resolved", map[string]any{"id": it.ID, "approved": false, "action": "bootstrap_save",
			"outcome": "replaced", "message": "Replaced by a newer proposal"}, false)
	}
}

// resolveBootstrapApproval builds the approved script's image and saves the script once it
// builds, when the project still has the script and build secrets the agent saw. The card
// follows along (building, then saved or build_failed), and the agent hears the outcome,
// whatever it is, as a message that starts its next turn (tellOutcome).
func (e *Engine) resolveBootstrapApproval(it *store.InboxItem, approved bool, a map[string]string) {
	resolved := func(outcome, msg string) {
		if outcome != "building" { // (an end: recorded, so a restart can tell an answer the server stopped before carrying out — reconcileBootstrapApprovals)
			_ = e.st.SetInboxOutcome(it.ID, outcome)
		}
		e.Emit(it.ProjectID, it.ThreadID, "approval_resolved", map[string]any{"id": it.ID, "approved": approved, "action": "bootstrap_save",
			"outcome": outcome, "message": msg}, false)
	}
	if !approved {
		resolved("declined", "")
		e.tellOutcome(it.ThreadID, "[The user declined your bootstrap script]", "the user declined its bootstrap script", true)
		return
	}
	script := a["script"]
	stale := func() {
		msg := "The bootstrap script or the build secrets changed after the agent proposed this."
		resolved("stale", msg)
		e.Emit(it.ProjectID, it.ThreadID, "error", map[string]string{"message": "Not saved: " + msg}, false)
		e.tellOutcome(it.ThreadID, "[Approved by the user, but not saved] The project's bootstrap script or its build secrets changed after you proposed this. Read it again (project_bootstrap) and propose again if your change is still needed.",
			"its bootstrap script wasn't saved: the script changed meanwhile", true)
	}
	fail := func(err error) {
		resolved("failed", err.Error())
		e.Emit(it.ProjectID, it.ThreadID, "error", map[string]string{"message": "Not saved: " + err.Error()}, false)
		e.tellOutcome(it.ThreadID, "[Approved by the user, but not saved] "+err.Error(), "its bootstrap script wasn't saved: "+err.Error(), true)
	}
	p, err := e.st.Project(it.ProjectID)
	if err != nil {
		fail(err)
		return
	}
	if bootstrapBase(p.Bootstrap, e.buildSecretNames(p.ID)) != a["base"] {
		stale()
		return
	}
	secrets := e.buildSecretNames(p.ID)
	// built on a machine first (the proposing chat's, if it can: workerbuilds.go); with none
	// online, it's saved as approved and built when one is, or at the next chat's start
	machine := ""
	if t, err := e.st.Thread(it.ThreadID); err == nil {
		machine = t.MachineID
	}
	if machine = e.buildMachine(p, machine); machine == "" && strings.TrimSpace(script) != "" {
		if err := e.st.SetProjectBootstrap(p.ID, script, store.ImageBuild{Status: "none", Reason: "no_machine"}, func(cur string) bool { return bootstrapBase(cur, secrets) == a["base"] }); errors.Is(err, store.ErrConflict) {
			stale()
			return
		} else if err != nil {
			fail(err)
			return
		}
		if q, err := e.st.Project(p.ID); err == nil {
			e.Emit(q.ID, "", "project", q, false)
			e.Emit(q.ID, "", "build", map[string]any{"status": "none", "reason": "no_machine"}, false)
			e.ProjectUpdated(q)
		}
		resolved("saved_unbuilt", "Saved. No machine is online to build it: it's built when one comes online, or when a chat next starts.")
		e.tellOutcome(it.ThreadID, "[Approved by the user] Saved the bootstrap script, but no machine is online to build its image yet: it's built when one comes online, or when a chat of the project next starts. If it doesn't build, the project's build status says why (project_bootstrap shows it).",
			"its bootstrap script was approved and saved (not built yet: no machine online)", false)
		return
	}
	resolved("building", "")
	const interrupted = "[Approved by the user, but not saved] The server stopped before the image was built. Propose the script again if it's still needed."
	started := e.goBG(func() { // the build takes minutes: the answer returns at once
		ctx, cancel := context.WithTimeout(e.bgCtx, time.Hour)
		defer cancel()
		start := time.Now()
		if machine == "" { // (no script: the base image, which needs no machine)
			machine = store.LocalMachine
		}
		b, err := e.buildImage(ctx, machine, p, script, false, it.ThreadID) // (the proposing chat's: its attempt keeps the log of a failed build, which the project doesn't)
		if e.bgCtx.Err() != nil {                                           // the server is stopping: not the script's fault
			resolved("interrupted", "The server stopped before the image was built; nothing was saved.")
			e.tellOutcome(it.ThreadID, interrupted, "", true)
			return
		}
		if err != nil {
			if b.lost != nil { // (its machine went away, and it isn't tried again here)
				b.lost()
			}
			log := ""
			if b.log != "" { // this build's own output only
				log = "\nEnd of the build log:\n" + e.quoteLog(p.ID, b.log)
			}
			resolved("build_failed", clip(e.maskText(p.ID, err.Error()), 300))
			e.tellOutcome(it.ThreadID, "[Approved by the user, but the image didn't build, so the script was not saved; the project keeps its previous script] "+
				clip(e.maskText(p.ID, strings.Join(strings.Fields(err.Error()), " ")), 400)+log+"\nFix the script and propose it again with project_bootstrap_save.",
				"its bootstrap script didn't build; it was told the error", true)
			return
		}
		built := store.ImageBuild{Status: "ready", Image: b.res.Tag, Hash: b.res.Hash, Machine: b.machine, MachineName: b.machineName}
		if b.built {
			built.Seconds = int(b.res.Took.Seconds())
		}
		unsaved := func() { // (its build marked the project "building": back to its saved script's state)
			if cur, err := e.st.Project(p.ID); err == nil && cur.BuildStatus == "building" && cur.BuildMachine == b.machine {
				cur.BuildMachine, cur.BuildMachineName = p.BuildMachine, p.BuildMachineName
				e.settleBuild(cur, "")
				e.Emit(p.ID, "", "build", map[string]any{"status": cur.BuildStatus}, false)
			}
		}
		if err := e.st.SetProjectBootstrap(p.ID, script, built, func(cur string) bool { return bootstrapBase(cur, secrets) == a["base"] }); errors.Is(err, store.ErrConflict) {
			unsaved()
			stale()
			return
		} else if err != nil {
			unsaved()
			fail(err)
			return
		}
		if q, err := e.st.Project(p.ID); err == nil {
			key := b.key                // (what was built: a build secret changed since is built again, ImageUpToDate)
			if b.built && b.log != "" { // (the build log is the saved script's now)
				q.BuildLog = b.log
				_ = e.st.SetProjectBuild(q)
			}
			_ = e.st.SetSetting("built_key:"+q.ID, key)
			if strings.TrimSpace(script) != "" {
				e.markWarmKey(b.machine, q.ID, key)
			}
			e.Emit(q.ID, "", "project", q, false)
			e.emitBuilt(q.ID, b)
			e.ProjectUpdated(q)
			e.prewarm(q.ID) // (the other machines that ran it build it ahead of their chats)
		}
		took := time.Since(start).Round(time.Second)
		resolved("saved", "")
		what := "Saved the bootstrap script; the image is ready (" + took.String() + "). New chats start from it; running chats keep their container until they restart."
		if script == "" {
			what = "Removed the bootstrap script: new chats start from the base image."
		}
		e.tellOutcome(it.ThreadID, "[Approved by the user] "+what, "its bootstrap script was approved and the image built", false)
	})
	if !started { // the server is stopping
		resolved("interrupted", "The server stopped before the image was built; nothing was saved.")
		e.tellOutcome(it.ThreadID, interrupted, "", true)
	}
}

// reconcileBootstrapApprovals, at start: bootstrap proposals the user answered that the server
// stopped before carrying to an end (no outcome recorded — SetInboxOutcome): approved ones were
// building when the stop came (settled interrupted, or saved if the save did land), declined
// ones are settled declined, so the agent hears the outcome and the card doesn't hang on
// "Approved · building" forever.
func (e *Engine) reconcileBootstrapApprovals() {
	items, err := e.st.BootstrapApprovalsUnsettled()
	if err != nil || len(items) == 0 {
		return
	}
	const interrupted = "[Approved by the user, but not saved] The server stopped before the image was built. Propose the script again if it's still needed."
	for _, it := range items {
		a, err := approvalFields(it.Body)
		if err != nil {
			continue
		}
		if it.Answer != "approve" {
			_ = e.st.SetInboxOutcome(it.ID, "declined")
			e.Emit(it.ProjectID, it.ThreadID, "approval_resolved", map[string]any{"id": it.ID, "approved": false, "action": "bootstrap_save",
				"outcome": "declined", "message": ""}, false)
			e.tellOutcome(it.ThreadID, "[The user declined your bootstrap script]", "the user declined its bootstrap script", true)
			continue
		}
		// (the stop may have come between the save and its outcome: the project keeps the
		// proposed script, and the save only lands after a build that worked)
		if p, err := e.st.Project(it.ProjectID); err == nil &&
			strings.TrimRight(strings.ReplaceAll(p.Bootstrap, "\r\n", "\n"), "\n") == strings.TrimRight(a["script"], "\n") {
			switch {
			case p.BuildStatus == "none" && p.BuildReason == "no_machine":
				_ = e.st.SetInboxOutcome(it.ID, "saved_unbuilt")
				e.Emit(it.ProjectID, it.ThreadID, "approval_resolved", map[string]any{"id": it.ID, "approved": true, "action": "bootstrap_save",
					"outcome": "saved_unbuilt", "message": "Saved. No machine is online to build it: it's built when one comes online, or when a chat next starts."}, false)
				e.tellOutcome(it.ThreadID, "[Approved by the user] Saved the bootstrap script, but no machine is online to build its image yet: it's built when one comes online, or when a chat of the project next starts. If it doesn't build, the project's build status says why (project_bootstrap shows it).",
					"its bootstrap script was approved and saved (not built yet: no machine online)", false)
			case p.BuildStatus == "failed" || p.BuildStatus == "none":
				// (the script is the project's, but its image is not built — a build of it
				// failed or never ran: the chat hears what is known, not that the image is ready)
				_ = e.st.SetInboxOutcome(it.ID, "saved_unbuilt")
				e.Emit(it.ProjectID, it.ThreadID, "approval_resolved", map[string]any{"id": it.ID, "approved": true, "action": "bootstrap_save",
					"outcome": "saved_unbuilt", "message": "Saved. The image is not built: the project's build status says where it is (project_bootstrap shows it)."}, false)
				e.tellOutcome(it.ThreadID, "[Approved by the user] Saved the bootstrap script. Its image is not built: the project's build status says where it is (project_bootstrap shows it); it's built when a machine comes online, or when a chat of the project next starts.",
					"its bootstrap script was approved and saved (its image is not built)", true)
			default:
				_ = e.st.SetInboxOutcome(it.ID, "saved")
				e.Emit(it.ProjectID, it.ThreadID, "approval_resolved", map[string]any{"id": it.ID, "approved": true, "action": "bootstrap_save",
					"outcome": "saved", "message": ""}, false)
				e.tellOutcome(it.ThreadID, "[Approved by the user] Saved the bootstrap script; the image is ready. New chats start from it; running chats keep their container until they restart.",
					"its bootstrap script was approved and the image built", false)
			}
			continue
		}
		_ = e.st.SetInboxOutcome(it.ID, "interrupted")
		e.Emit(it.ProjectID, it.ThreadID, "approval_resolved", map[string]any{"id": it.ID, "approved": true, "action": "bootstrap_save",
			"outcome": "interrupted", "message": "The server stopped before the image was built; nothing was saved."}, false)
		e.tellOutcome(it.ThreadID, interrupted, "", true)
	}
	log.Printf("settled %d bootstrap approvals the server's stop cut", len(items))
}

// diffLines are a text's lines, blank ones at its end included, without its final line break.
func diffLines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(s, "\n"), "\n")
}

// lineDiff is a unified diff of two texts by line (@@ hunks with ctx lines of context). Very
// long texts, where the table would be too big, show as all removed and all added.
func lineDiff(a, b string, ctx int) string {
	x, y := diffLines(a), diffLines(b)
	type op struct {
		kind byte // ' ', '-', '+'
		text string
	}
	var ops []op
	// the common start and end need no table: a script's edits are usually a few lines
	pre := 0
	for pre < len(x) && pre < len(y) && x[pre] == y[pre] {
		pre++
	}
	suf := 0
	for suf < len(x)-pre && suf < len(y)-pre && x[len(x)-1-suf] == y[len(y)-1-suf] {
		suf++
	}
	for _, l := range x[:pre] {
		ops = append(ops, op{' ', l})
	}
	mx, my := x[pre:len(x)-suf], y[pre:len(y)-suf]
	if len(mx)*len(my) > 4_000_000 { // too big a table: all removed, then all added
		for _, l := range mx {
			ops = append(ops, op{'-', l})
		}
		for _, l := range my {
			ops = append(ops, op{'+', l})
		}
	} else {
		// lcs[i][j]: the longest common subsequence of mx[i:] and my[j:]
		lcs := make([][]int32, len(mx)+1)
		for i := range lcs {
			lcs[i] = make([]int32, len(my)+1)
		}
		for i := len(mx) - 1; i >= 0; i-- {
			for j := len(my) - 1; j >= 0; j-- {
				if mx[i] == my[j] {
					lcs[i][j] = lcs[i+1][j+1] + 1
				} else {
					lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
				}
			}
		}
		i, j := 0, 0
		for i < len(mx) || j < len(my) {
			switch {
			case i < len(mx) && j < len(my) && mx[i] == my[j]:
				ops = append(ops, op{' ', mx[i]})
				i++
				j++
			case i < len(mx) && (j == len(my) || lcs[i+1][j] >= lcs[i][j+1]): // removals before additions
				ops = append(ops, op{'-', mx[i]})
				i++
			default:
				ops = append(ops, op{'+', my[j]})
				j++
			}
		}
	}
	for _, l := range x[len(x)-suf:] {
		ops = append(ops, op{' ', l})
	}
	// hunks: changed lines with ctx lines around them
	var out strings.Builder
	n := len(ops)
	for start := 0; start < n; {
		for start < n && ops[start].kind == ' ' {
			start++
		}
		if start == n {
			break
		}
		lo := max(0, start-ctx)
		hi, last := start, start
		for hi < n {
			if ops[hi].kind != ' ' {
				last = hi
			} else if hi-last > 2*ctx {
				break
			}
			hi++
		}
		hi = min(n, last+ctx+1)
		// line numbers of the hunk's first line in each text
		ai, bi := 1, 1
		for _, o := range ops[:lo] {
			if o.kind != '+' {
				ai++
			}
			if o.kind != '-' {
				bi++
			}
		}
		ac, bc := 0, 0
		for _, o := range ops[lo:hi] {
			if o.kind != '+' {
				ac++
			}
			if o.kind != '-' {
				bc++
			}
		}
		if ac == 0 {
			ai--
		}
		if bc == 0 {
			bi--
		}
		fmt.Fprintf(&out, "@@ -%d,%d +%d,%d @@\n", ai, ac, bi, bc)
		for _, o := range ops[lo:hi] {
			out.WriteByte(o.kind)
			out.WriteString(o.text)
			out.WriteByte('\n')
		}
		start = hi
	}
	return out.String()
}
