package core

import (
	"embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

//go:embed prompts/*.md
var promptFS embed.FS

func prompt(name string) string {
	b, err := promptFS.ReadFile("prompts/" + name + ".md")
	if err != nil {
		panic(err)
	}
	return string(b)
}

// cfgDir holds files the host writes for a chat. It is never mounted writable into the
// container (the agent-writable home is), so host writes cannot be redirected by symlinks.
func (e *Engine) cfgDir(threadID string) string { return filepath.Join(e.threadDir(threadID), "cfg") }

// writeAgentConfig writes the per-chat OpenCode config and AGENTS.md (role prompt +
// memory preamble). They are bind-mounted read-only over ~/.config/opencode/ files.
// outputLimit is the room kept for a reply: a quarter of the context, at most 32k tokens.
func outputLimit(context int) int { return min(32768, context/4) }

// Working context: every chat uses its model's whole window and compacts at compactAt of
// it. There is no flat cap any more: the coordinator's conversation used to be held to
// 64k because every request carries the whole of it, but the bound is the model's own
// window now, so a model with a large one can use it. Its replies stay short
// (coordinatorOutput): it only plans and delegates, which leaves the room to the
// conversation.
const (
	coordinatorOutput = 8_192
	// compactAt is the most of the working context, in tenths of a percent, a conversation
	// fills before compaction: 92.5 → the reserve keeps 7.5% of the window. The share was
	// halved from 15% on 2026-12-05 at the user's ask (more room for the conversation
	// before compaction); on small windows the floor in compactReserve still binds, so the
	// change mostly helps large windows.
	compactAt = 925
	// toolOutputMaxBytes / toolOutputMaxLines: the generic tool-result cap Switchboard emits in
	// every chat's config (OpenCode's default, kept explicit so the policy is Switchboard's; long
	// mail never rides a tool result — mailread.go). toolStepTokens is the largest a single step
	// can grow the conversation by before the next overflow check, counting about four bytes to
	// a token (OpenCode's own estimator is len/4).
	toolOutputMaxBytes = 51_200
	toolOutputMaxLines = 2_000
	toolStepTokens     = toolOutputMaxBytes / 4
)

// workingContext is the context a chat's agent works with: its model's window. A model
// that advertises none already comes with store.DefaultContext from ContextLimit; a
// window of zero (a model entry without limits) falls back to it too, so a chat always
// has a bound to compact against.
func workingContext(window int) int {
	if window <= 0 {
		return store.DefaultContext
	}
	return window
}

// compactReserve is what OpenCode keeps free of the working context: compaction starts at
// context - reserve. The reserve is a share of the window (the rest of compactAt), but never
// less than the room a compaction actually needs. That room is measurable: between two
// overflow checks the conversation grows by at most one tool result (toolStepTokens) and
// one reply (output), so a reserve of output+toolStepTokens guarantees the step that
// trips compaction, and its own answer, still fit the model's real window. On a small
// window the reserve is held to half of it, so there is always something to work with.
//
// The floor is deliberate — do not lower or drop it: below output+toolStepTokens the step
// that trips compaction can push the request past the model's real window and fail (c849172:
// Haiku 4.5 on 200k reserved exactly its reply room, and a step could overflow). The share
// may shrink (as it did on 2026-12-05); the floor may not.
func compactReserve(context, output int) int {
	return min(max(context*(1000-compactAt)/1000, output+toolStepTokens), context/2)
}

// chatPermissions: OpenCode's tools as the chat may use them. The coordinator has no checkout
// and delegates all work, so it neither runs commands nor edits files (when it did, their
// output filled its context for good). Off for every chat, OpenCode's own tools that
// Switchboard serves itself or can't see:
//   - task: sub-agents of OpenCode's own that Switchboard can't see, stop or show (agents
//     start agents with switchboard_spawn_agent); its description was ~1k tokens of every
//     request, for 3 calls in 16.6k. skill, question, websearch: switchboard_skill,
//     switchboard_ask_user, switchboard_web_search (which keep the project's rules).
//   - execute (Code Mode, 2.x): MCP tools are then sent to the model as tools of their own,
//     as every model here is prompted to call them, instead of from a JavaScript sandbox.
//   - opencode_* (2.x): worktrees, moving or renaming its session, its models, MCP resources.
//     All but opencode_worktree_remove, which asks for edit's permission instead of its own:
//     a working agent keeps it (its shell's git worktree remove does as much), a coordinator
//     doesn't (no edits).
func chatPermissions(t *store.Thread, perm string) map[string]string {
	if leanChat(t) {
		perm = "deny"
	}
	p := map[string]string{"edit": perm, "shell": perm, "webfetch": "allow"}
	for _, off := range []string{"task", "skill", "question", "websearch", "execute", "opencode_*"} {
		p[off] = "deny"
	}
	return p
}

// basePrompt is the text OpenCode's build agent runs with, ahead of AGENTS.md. A working chat
// gets the one about code and its file and shell tools. The coordinator gets its own: it has
// neither a shell nor edits (chatPermissions), and the working text named only read, edit,
// write, glob, grep and bash as its tools. On 2026-12-06 a self-hosted Qwen coordinator said
// its tools were "glob, grep, read, Bash" (that list, less what it is denied) and that it had
// no todo tool, three turns running, while every request carried todowrite and all the
// Switchboard tools (measured: TestCoordinatorToolsReachModel, and the requests' token
// counts). The working text had been its base since 2026-12-03 with no such trouble, so it
// isn't what changed that day; it is false about a coordinator's tools, and is replaced.
func basePrompt(t *store.Thread) string {
	if leanChat(t) {
		return prompt("base-lean")
	}
	return prompt("base")
}

// writeAgentConfig writes a chat's agent config into its cfg dir on this machine (a consult
// agent's into its host's: consult.go).
func (e *Engine) writeAgentConfig(p *store.Project, t *store.Thread) error {
	if isConsult(t) {
		host, err := e.hostOf(t)
		if err != nil {
			return err
		}
		return e.writeConsultConfig(t, host, store.LocalMachine)
	}
	files, err := e.agentFiles(p, t)
	if err != nil {
		return err
	}
	return writeConfigFiles(e.cfgDir(t.ID), files)
}

// consultBase: a consult agent's path on its host's sockets ("" for any other chat).
func consultBase(t *store.Thread) string {
	if isConsult(t) {
		return "/consult/" + t.ID
	}
	return ""
}

// writeConfigFiles writes cfg files, in place: file bind mounts pin the inode.
func writeConfigFiles(dir string, files map[string]string) error {
	if err := mkdirChatReads(dir); err != nil { // (the chat reads them: chatuser.go)
		return err
	}
	for name, content := range files {
		if strings.ContainsAny(name, "/\\") || name == "" || name[0] == '.' {
			return fmt.Errorf("bad config file name %q", name)
		}
		path := filepath.Join(dir, name)
		if name == "start.sh" && content == "" {
			_ = os.Remove(path)
			continue
		}
		mode := os.FileMode(0o644)
		if name == "start.sh" {
			mode = 0o755
		}
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			return err
		}
		if err := os.Chmod(path, mode); err != nil {
			return err
		}
	}
	return nil
}

// agentFiles is a chat's cfg dir: the agent's config, its instructions, and the project's
// start hook ("" when there is none).
func (e *Engine) agentFiles(p *store.Project, t *store.Thread) (map[string]string, error) {
	m, err := e.st.Model(t.ModelID)
	if err != nil {
		return nil, fmt.Errorf("chat %s has no usable model (%q): add a provider and pick a model", t.ID, t.ModelID)
	}
	models, _ := e.st.Models()
	ocModels := map[string]any{}
	chatContext, chatOutput := 0, 0 // the chat model's working context and reply room (compaction is set from them)
	for _, x := range models {
		if x.ProviderID != m.ProviderID {
			continue
		}
		entry := map[string]any{"name": x.Name, "tool_call": x.Caps.Tools == nil || *x.Caps.Tools}
		if x.Caps.Reason != nil && *x.Caps.Reason {
			entry["reasoning"] = true
		}
		// OpenCode passes images (the user's attachments, files it reads) only to models
		// whose input says so.
		if x.Caps.Vision != nil && *x.Caps.Vision {
			entry["attachment"] = true
			entry["modalities"] = map[string][]string{"input": {"text", "image"}, "output": {"text"}}
		}
		// Always a limit: OpenCode compacts the conversation only when it knows one (it
		// starts when context + the reply's room would pass it).
		ctx, _ := x.Caps.ContextLimit()
		limit := map[string]int{"context": ctx, "output": outputLimit(ctx)}
		if x.Name == m.Name { // the chat's model: compaction at compactAt of its working context
			ctx = workingContext(ctx)
			out := outputLimit(ctx)
			if leanChat(t) {
				out = min(out, coordinatorOutput) // (its replies are short: more room for the conversation)
			}
			// (with an input limit, OpenCode compacts at input - compaction.reserved)
			limit = map[string]int{"context": ctx, "input": ctx, "output": out}
			chatContext, chatOutput = ctx, out
		}
		entry["limit"] = limit
		ocModels[x.Name] = entry
	}
	pv, err := e.st.Provider(m.ProviderID)
	if err != nil {
		return nil, fmt.Errorf("chat %s: the model's provider was removed", t.ID)
	}
	k := kindOf(pv)
	// Auto: free inside the container (the container is the sandbox). Ask: commands and edits
	// wait for the user (askPermission); fetching follows the network policy either way.
	perm := "allow"
	if p.Permission == "ask" {
		perm = "ask"
	}
	guest := e.advisorGuest(t)
	if guest { // read-only: no edits, no commands (advisorguest.go)
		perm = "deny"
	}
	perms := chatPermissions(t, perm)
	if guest { // (nor fetches: what it reads can't leave through a URL; web_search stays)
		perms["webfetch"] = "deny"
	}
	providerID, provider := "sb", map[string]any{
		// the gateway (socket-forwarded to 127.0.0.1:4000) swaps in the real key
		"npm":  k.npm,
		"name": "Switchboard",
		// (a consult agent's through its host's: consultRoute)
		"options": sdkOptions(pv, "http://127.0.0.1:4000"+consultBase(t)+k.prefix),
		"models":  ocModels,
	}
	if k.agent != "" { // one of OpenCode's own (the subscription: Claude Code, claudesub.go), still through the gateway
		providerID, provider = agentProvider(k, "http://127.0.0.1:4000"+consultBase(t), ocModels)
	}
	cfg := map[string]any{
		"$schema":            "https://opencode.ai/config.json",
		"provider":           map[string]any{providerID: provider},
		"model":              providerID + "/" + m.Name,
		"small_model":        providerID + "/" + m.Name,
		"disabled_providers": []string{"opencode"},
		"autoupdate":         false,
		"share":              "disabled",
		// OpenCode 2.x's own scheduler would wake the session where Switchboard can't see or
		// stop it: agents set timers (switchboard_set_timer) and ask for automations instead
		"automations": false,
		// pinned: generic tool results stay at OpenCode's 51,200 B / 2,000 lines (never raised);
		// its [showing …] marker is kept in the record (runner/toolcall.ts recordOutput)
		"tool_output": map[string]any{"max_bytes": toolOutputMaxBytes, "max_lines": toolOutputMaxLines},
		// skill: OpenCode's own skills come from files an agent can write (the workspace, its
		// home); Switchboard's skill tool serves the project's instead
		"permission": perms,
		// summarise the conversation as it fills the context (at compactAt of it). An agent's old
		// tool output (builds, test runs) is pruned first; a coordinator's isn't: its tool results
		// are small, each prune rewrites the conversation (the provider's cache of it is lost:
		// 130-230k tokens read again), and refresh.go starts it afresh well before compaction
		"compaction": map[string]any{"auto": true, "prune": !leanChat(t), "reserved": compactReserve(chatContext, chatOutput)},
		// messages that arrive mid-turn are handed over after each tool call; shell commands stay
		// in the foreground (runner/opencode-plugin)
		"plugins": []map[string]string{{"package": "/sb/runner/opencode-plugin"}},
		// how long a Switchboard tool may take (ms): longer than the longest wait_for_messages.
		// todo: OpenCode 2.x's todowrite is opt-in (the plan panel and the todo checks read it)
		"experimental": map[string]any{"mcp_timeout": mcpRequestTimeout.Milliseconds(), "todo": true},
		// no session titles from OpenCode: Switchboard names chats itself, and on a self-hosted
		// model each one would be a request that evicts the chat's cached prompt. build (the
		// agent every chat runs as) gets Switchboard's base text in place of OpenCode's own,
		// which OpenCode picks per model family and which contradicts Switchboard's rules ("never
		// commit unless asked", "fewer than 4 lines", "use the Task tool"): every model reads the
		// same instructions. OpenCode's tools, its environment block and AGENTS.md stay.
		"agent": map[string]any{"title": map[string]bool{"disable": true}, "build": map[string]string{"prompt": basePrompt(t)}},
	}
	if perm != "allow" { // formatters and language servers run the repositories' programs unasked
		cfg["formatter"], cfg["lsp"] = false, false
	}
	b, _ := json.MarshalIndent(cfg, "", "  ")
	hook := ""
	if strings.TrimSpace(p.StartHook) != "" && !leanChat(t) && !isConsult(t) { // (it sets up the project's image; a consult's container ran it)
		hook = "#!/usr/bin/env bash\nset -euo pipefail\n" + p.StartHook + "\n"
	}
	return map[string]string{"opencode.json": string(b), "AGENTS.md": e.renderPreamble(p, t, m), "start.sh": hook}, nil
}

// sdkOptions are the options of the chat's provider package. includeUsage: compatible
// servers then report tokens in streams (the gateway meters them). Not OpenRouter's: its
// package asks for usage itself (usage: {include: true}) and copies options it doesn't know
// into the request, where the gateway refuses any field it doesn't forward (request.go).
func sdkOptions(pv *store.Provider, baseURL string) map[string]any {
	o := map[string]any{"baseURL": baseURL, "apiKey": "switchboard"}
	if pv.Kind != KindOpenRouter {
		o["includeUsage"] = true
	}
	return o
}

func (e *Engine) renderPreamble(p *store.Project, t *store.Thread, m *store.Model) string {
	role := map[string]string{"orchestrator": "the orchestrator", "sub": "an agent", "chat": "an assistant"}[t.Kind]
	if t.Kind == "sub" {
		role = "an agent" + roleTag(t.Role)
	}
	lean, workspace := leanChat(t), "workspace"
	if lean {
		workspace = "workspace-lean"
	}
	var repos []string
	for _, r := range ProjectRepos(p) {
		if lean {
			repos = append(repos, e.repoWithBranch(p, r))
		} else {
			repos = append(repos, "`/work/"+r.Name+"`")
		}
	}
	start := "your parent's latest committed work"
	if t.ParentID != "" && e.parentBranch(t) == mainBranch {
		start = "the project's base, `origin/sb/main`: the work accepted so far. For newer work from the real remote, `git merge upstream/<default-branch>` (fetched every turn); another agent's work is on its branch, to merge when your task says so: `git fetch origin && git merge origin/sb/<id>`"
		var viaPR []string
		for _, r := range ProjectRepos(p) {
			if e.prBased(t, r) {
				viaPR = append(viaPR, r.Name)
			}
		}
		if len(viaPR) > 0 {
			start = "the latest commit of the repository's branch named above (`upstream/<branch>`, as it was when you started) for " + strings.Join(viaPR, ", ") +
				": your work there goes out as a pull request into it, holding only your changes. " +
				"Another agent's work is on its branch, to merge only when your task says so: `git fetch origin && git merge origin/sb/<id>`. " +
				"(Repositories without a GitHub or GitLab connection start from the project's base, `origin/sb/main`.)"
		}
	}
	network := map[string]string{
		"open":       "public internet through Switchboard's proxy (HTTP_PROXY is set). Local network and mesh addresses are blocked.",
		"restricted": "restricted to an allowlist (" + strings.Join(p.Allow, ", ") + "). Other hosts are refused by the proxy. If a refusal blocks your work, you can ask the user for access with ask_user's network subject ({\"network\": {\"host\": \"...\"}}, exact host only, right after the refusal): the user sees a card with Deny, Allow for this chat and Always allow, and their answer comes back as a message. Don't ask for a host the allowlist already covers, and don't retry after a denial.",
		"none":       "none. This project has no network access.",
	}[p.Network]
	vision := "- You cannot see images; if a user or tool gives you one, work from its file path and say so."
	switch {
	case m.Caps.Vision != nil && *m.Caps.Vision:
		vision = "- You can see images the user shares."
	case m.Untested:
		vision = "- Images aren't shown to you yet: Switchboard hasn't finished testing what this model can do (it does so on its own; the user can also run it in Settings → Models → Test). If a user or tool gives you an image, work from its file path and say that it may be visible to you once the test has run."
	}
	_ = e.ensureMemory(p.ID)
	mem := rulesPreamble(e.readRules(p.ID))
	if fileRules(mem) == nil {
		mem = "(No rules yet.)"
	}
	todos := ""
	if open, _ := openTodoLines(e.todosOf(t), ""); open != "" {
		todos = "## Your open todos\n\n" + open
	}
	have := map[string]bool{} // the tools this chat gets, its skills' included: its instructions speak of those alone (and don't change as it loads one)
	for _, d := range e.toolsWithSkills(t) {
		have[d.Name] = true
	}
	mcp := ""
	if have[mcpToolsDef.Name] { // (the index of connected tools comes with their tools)
		mcp = e.mcpPreamble(p)
	}
	branch := t.Branch
	if host, err := e.hostOf(t); err == nil && isConsult(t) { // (a consult has no branch of its own: it works on its host's checkout, consult.go)
		branch = host.Branch
	}
	r := strings.NewReplacer(
		"{{ROLE}}", role, "{{PROJECT}}", p.Name, "{{REPOS}}", strings.Join(repos, ", "),
		"{{BRANCH}}", branch, "{{NETWORK}}", network, "{{VISION}}", vision,
		"{{MEMORY}}", strings.TrimSpace(mem), "{{OPEN_TODOS}}", todos, "{{SKILLS}}", e.skillIndex(p.ID),
		"{{MAX_ACTIVE}}", fmt.Sprint(e.cfg.MaxActive), "{{PARENT}}", t.ParentID, "{{ROLE_NAME}}", "agent"+roleTag(t.Role),
		"{{START}}", start, "{{MCP}}", mcp, "{{NOTE_KEY}}", e.noteKey(t.ID),
	)
	kind := t.Kind
	if kind == "" {
		kind = "chat"
	}
	if kind == "sub" {
		kind = "subagent"
	}
	if isConsult(t) {
		kind = "consult"
		if e.advisorGuest(t) {
			kind = "advisor-guest"
		} else if e.workflowGuest(t) {
			kind = "workflow-block"
		}
	}
	common := strings.Replace(prompt("common"), "{{WORKSPACE}}\n", prompt(workspace), 1) // (before r: it has placeholders)
	common = strings.Replace(common, "{{DOCKER}}\n", e.dockerPreamble(p, t), 1)
	common = strings.Replace(common, "{{ANDROID}}\n", e.androidPreamble(p, t), 1)
	common = strings.Replace(common, "{{BROWSER}}\n", e.browserPreamble(p, t), 1)
	common = toolBullets(common, have)
	if e.agentInitiated(t) { // (it answers the agent that asked it, not the user's questions about the app)
		common = dropSection(common, appMapHeading)
	}
	out := r.Replace(common + "\n" + prompt(kind))
	if e.CanSpawn(t) { // an agent that can start helpers knows what it can give them
		out = strings.TrimRight(out, "\n") + e.helperModelsSection(t) + "\n"
	}
	out = strings.TrimRight(out, "\n") + e.advisorSection(t) + "\n" // (only when it has one)
	// what changes as the project goes (skills, connected tools, memory, open todos) comes
	// last: a change there keeps the cache of the prompt before it. Not of the conversation
	// after it: a chat resumed (container restart) with changed memory or todos reads its whole
	// conversation again. Most resumes come after an idle reclaim, past a provider's cache
	// lifetime anyway; a chat whose session is new (a clear, a refresh) needs them here.
	out = strings.TrimRight(out, "\n") + "\n\n" + strings.TrimSpace(r.Replace(prompt("context"))) + "\n"
	if e.isTidy(t) { // a memory tidy's role (memtidy.go)
		out += "\n" + tidyInstructions()
	}
	return out
}

// toolBulletHead is a bullet's head in the "Switchboard tools" section: "- **Title** (`a`,
// `b`…)", the tools it is about in the brackets.
var toolBulletHead = lazyRegexp(`^- \*\*[^*\n]+\*\* \(([^)]*)\)`)

var backticked = lazyRegexp("`([a-z_]+)`") // (a name in code quotes)

// toolBullets keeps, of common.md's "Switchboard tools", the bullets about tools the chat has
// (have: its toolsFor), so its instructions don't spend context on tools it lacks: a bullet
// whose head names Switchboard tools stays, whole, when the chat has one of them; a bullet
// naming none (writing for reviewers, todos) always does. What a kept bullet names besides
// must be the chat's too (TestToolBulletsMatchTools).
func toolBullets(common string, have map[string]bool) string {
	start := strings.Index(common, "\n## Switchboard tools")
	if start < 0 {
		return common
	}
	end := strings.Index(common[start+1:], "\n## ")
	if end < 0 {
		end = len(common)
	} else {
		end += start + 1
	}
	var out strings.Builder
	out.WriteString(common[:start])
	var block strings.Builder
	flush := func() {
		if b := block.String(); b != "" && keepToolBullet(b, have) {
			out.WriteString(b)
		}
		block.Reset()
	}
	for _, line := range strings.SplitAfter(common[start:end], "\n") {
		if strings.HasPrefix(line, "- ") {
			flush()
		}
		block.WriteString(line)
	}
	flush()
	out.WriteString(common[end:])
	return out.String()
}

const appMapHeading = "## Questions about the Switchboard app itself"

// dropSection removes a "## " section of common.md, heading to the next one.
func dropSection(common, heading string) string {
	start := strings.Index(common, "\n"+heading+"\n")
	if start < 0 {
		return common
	}
	end := strings.Index(common[start+1:], "\n## ")
	if end < 0 {
		return common[:start]
	}
	return common[:start] + common[start+1+end:]
}

// keepToolBullet: whether a bullet stays for a chat with these tools (a block that isn't a
// bullet, the section's heading, always does).
func keepToolBullet(block string, have map[string]bool) bool {
	tools := bulletTools(block)
	if len(tools) == 0 {
		return true
	}
	for _, n := range tools {
		if have[n] {
			return true
		}
	}
	return false
}

// bulletTools are the Switchboard tools a bullet's head names.
func bulletTools(block string) []string {
	m := toolBulletHead.FindStringSubmatch(block)
	if m == nil {
		return nil
	}
	var out []string
	for _, b := range backticked.FindAllStringSubmatch(m[1], -1) {
		if isToolName(b[1]) {
			out = append(out, b[1])
		}
	}
	return out
}

// isToolName: name is one of Switchboard's tools (any chat's).
func isToolName(name string) bool {
	for _, d := range allTools {
		if d.Name == name {
			return true
		}
	}
	return false
}

// repoWithBranch names a repository with its branch, as the project sets it or the
// host-only upstream copy has it (never the agent-writable mirror). A new project's may not
// be known yet.
func (e *Engine) repoWithBranch(p *store.Project, r store.Repo) string {
	if b := pinnedBranch(r); b != "" { // (the project works on it, not on the remote's default)
		return "`" + r.Name + "` (branch `" + b + "`: the project's, instead of the default branch; pull requests go into it)"
	}
	b, up := "", e.upstreamPath(p.ID, r.Name)
	if r.URL != "" && exists(filepath.Join(up, "HEAD")) {
		b = defaultBranch(up)
	}
	if !branchNameRe.MatchString(b) {
		return "`" + r.Name + "`"
	}
	return "`" + r.Name + "` (default branch `" + b + "`)"
}
