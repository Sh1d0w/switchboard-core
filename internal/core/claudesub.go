package core

// The Claude subscription. The user runs `claude setup-token` (Anthropic's one-year OAuth token
// for scripts and CI) and adds it as a provider of kind claude-subscription. Its agents run the
// official Claude Code binary (internal/claudecode: pinned, downloaded once per machine, mounted
// read-only at /sb/claude) through OpenCode's built-in Claude Agent provider: OpenCode stays the
// agent loop and runs every tool and check; Claude Code is the model, with none of its own
// tools. The token never enters a container: Claude Code there is signed in with a placeholder,
// sends Anthropic's Messages API to the gateway (the Claude Agent provider's baseURL, the
// runner's 127.0.0.1:4000), and the gateway puts the real token in the placeholder's place
// (claudeSubAuth), meters the usage and checks the request as it does an API key's.
//
// Measured against a mock of Anthropic's API (docs/site/how-to/claude-subscription.md): with
// CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1 the only request Claude Code 2.1.354 makes is
// POST /v1/messages to that URL; without it, it calls api.anthropic.com directly (feature flags,
// bootstrap, telemetry) with the placeholder. 2.1.352 still sent only that with the clock past
// 2027-01-06, though its changelog announces /v1/messages/ subpaths then (the routes allow the
// ones the binary names: kinds.go). Not checked live: whether Anthropic takes the token from the
// server's address, the subpaths it really sends, the plan's limit errors, the model list.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/claudecode"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

const (
	// claudeTokenPrefix starts every token `claude setup-token` prints.
	claudeTokenPrefix = "sk-ant-oat01-"
	// claudePlaceholder is the token Claude Code in a container is signed in with: not a secret,
	// the gateway swaps it for the provider's.
	claudePlaceholder = claudeTokenPrefix + "switchboard-placeholder"
	// claudeOAuthBeta: Anthropic's API takes an OAuth token only with this beta.
	claudeOAuthBeta = "oauth-2025-04-20"
)

var errClaudeSubOwnCalls = errors.New("a Claude subscription's models answer agents only (through Claude Code), not Switchboard's own calls (titles, advisor, Operator, model tests, memory search)")

// errClaudeSubOperator: Operator runs on Switchboard's own model client, never through Claude Code.
var errClaudeSubOperator = errors.New("a Claude subscription's model can't run Operator: it answers agents only, through Claude Code; choose a model of an API key or a self-hosted one in Settings → Operator")

// claudeSubAuth sends the provider's token in place of the placeholder, with the OAuth beta
// (Claude Code sends it already; a request without it would be refused).
func claudeSubAuth(h http.Header, token string) {
	h.Del("X-Api-Key")
	h.Set("Authorization", "Bearer "+token)
	for _, b := range h.Values("Anthropic-Beta") {
		for _, x := range strings.Split(b, ",") {
			if strings.TrimSpace(x) == claudeOAuthBeta {
				return
			}
		}
	}
	h.Add("Anthropic-Beta", claudeOAuthBeta)
}

// CheckClaudeToken: key is a token `claude setup-token` printed (by its form: Switchboard makes
// no call with it to check, as its only calls go through Claude Code): the prefix, then
// base64url characters only (what it is made of; anything else is a paste gone wrong, and
// would go out in a header).
func CheckClaudeToken(key string) error {
	rest, ok := strings.CutPrefix(key, claudeTokenPrefix)
	if !ok || rest == "" || len(key) > maxClaudeToken || strings.Trim(rest, tokenAlphabet) != "" || key == claudePlaceholder {
		return fmt.Errorf("a Claude subscription takes the token `claude setup-token` prints (it starts %s)", claudeTokenPrefix)
	}
	return nil
}

// tokenAlphabet is what a setup-token is made of after its prefix (base64url); maxClaudeToken
// bounds one (they are about 108 characters).
const (
	tokenAlphabet  = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	maxClaudeToken = 1024
)

// notAClaudeToken refuses a Claude setup-token as another kind's key: it signs in as the
// user's Claude account, and goes to Anthropic only, through Claude Code.
func notAClaudeToken(kind, key string) error {
	if kind != KindClaudeSub && strings.HasPrefix(strings.TrimSpace(key), claudeTokenPrefix) {
		return errors.New("that's a Claude setup-token: add it as a Claude subscription (Anthropic → Claude subscription), not as an API key")
	}
	return nil
}

// claudeSubModels are the models a subscription's chats can pick: those of the pinned Claude
// Code (claudecode.Version), by the full ids it sends (the gateway checks a request names the
// chat's model, and an alias like "sonnet" would reach it as the id). Moved with the pin
// (scripts/bump-claude-code). The context windows are the API's, not checked against a plan.
func claudeSubModels() ([]string, map[string]store.Caps) {
	yes := true
	all := []string{"low", "medium", "high", "xhigh", "max"}
	names := []string{"claude-opus-5-6", "claude-sonnet-5-6", "claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5", "claude-fable-5-2"}
	window := map[string]int{"claude-opus-5-6": 400_000, "claude-sonnet-5-6": 400_000} // 400k of their 1M: the user's choice
	caps := map[string]store.Caps{}
	for _, n := range names {
		caps[n] = store.Caps{Tools: &yes, Vision: &yes, Reason: &yes, Label: claudeLabel(n), Context: cmp.Or(window[n], 200_000), Efforts: all}
	}
	return names, caps
}

// claudeLabel is a model id as Anthropic's model list names it (claude-opus-5-6 → "Claude Opus
// 5.6"), so a subscription's models read as an API account's do.
func claudeLabel(id string) string {
	var words, version []string
	for _, t := range strings.Split(id, "-") {
		if t == "" {
			continue
		}
		if t[0] >= '0' && t[0] <= '9' {
			version = append(version, t)
		} else {
			words = append(words, strings.ToUpper(t[:1])+t[1:])
		}
	}
	return strings.TrimSpace(strings.Join(words, " ") + " " + strings.Join(version, "."))
}

// claudeSubEnv is the environment of every chat while a subscription is set up (none of it
// secret): Claude Code signed in with the placeholder, with no traffic but its model requests
// (CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC: else it calls Anthropic directly, around the
// gateway), no updates of its own, and the binary OpenCode runs.
func claudeSubEnv() []string {
	return []string{
		"CLAUDE_CODE_OAUTH_TOKEN=" + claudePlaceholder,
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"DISABLE_AUTOUPDATER=1",
		"DISABLE_UPDATES=1",
		"OPENCODE_CLAUDE_PATH=" + claudecode.Binary,
	}
}

// agentProvider is OpenCode's provider entry for a kind that runs on one of OpenCode's built-in
// providers (k.agent), and its id: Claude Agent takes the gateway's address without the version
// path (Claude Code adds /v1/messages) and the chat's models as configured ones. They have no
// output limit: OpenCode 2.6 makes it Claude Code's max_tokens, and Claude Code fails a reply
// that passes it (without one it asks for the model's own, as before).
func agentProvider(k providerKind, base string, models map[string]any) (string, map[string]any) {
	for _, m := range models {
		if entry, ok := m.(map[string]any); ok {
			if limit, ok := entry["limit"].(map[string]int); ok {
				delete(limit, "output")
			}
		}
	}
	return k.agent, map[string]any{"options": map[string]any{"baseURL": base}, "models": models}
}

// claudeWanted: a Claude subscription is set up, so chats get Claude Code (chatSpec). An
// error is "can't tell" (a busy database), never "none": callers don't act on it.
func (e *Engine) claudeWanted() (bool, error) {
	on, err := e.st.HasProviderKind(KindClaudeSub)
	if err != nil {
		return false, fmt.Errorf("can't tell whether a Claude subscription is set up: %w", err)
	}
	return on, nil
}

// claudeRetry is how long a machine that couldn't have Claude Code keeps its chats' containers
// without it before an idle one is restarted to try again (staleImage), rather than at
// every message.
const claudeRetry = time.Hour

// noteClaudeStart records whether a chat's container on machine got Claude Code when its start
// asked for it (wanted: ChatSpec.Claude, as the start read it, not whether a subscription is
// set up now): its label (the one it started with) lacks the mark when it didn't.
func (e *Engine) noteClaudeStart(machine, label string, wanted bool) {
	if machine == "" {
		machine = store.LocalMachine
	}
	if label == "" || !wanted {
		return
	}
	if strings.HasSuffix(label, claudeMark()) {
		e.claudeFails.Delete(machine)
	} else {
		e.claudeFails.Store(machine, time.Now())
	}
}

// claudeMissingAccepted: a container labelled img, where cur is wanted, differs only by Claude
// Code's mark on a machine that failed to get it within claudeRetry: left as it is.
func (e *Engine) claudeMissingAccepted(machine, img, cur string) bool {
	if machine == "" {
		machine = store.LocalMachine
	}
	if img+claudeMark() != cur {
		return false
	}
	return e.claudeFailedRecently(machine)
}

// claudeFailedRecently: machine started a chat without Claude Code, though asked, within
// claudeRetry (one rule for the restart check and the consult checks).
func (e *Engine) claudeFailedRecently(machine string) bool {
	at, ok := e.claudeFails.Load(cmp.Or(machine, store.LocalMachine))
	return ok && time.Since(at.(time.Time)) < claudeRetry
}

// MountClaude gives a start that asks for Claude Code its folder, downloading it first when
// the machine hasn't it. When it can't be had (no network to npm, a CPU it isn't made for), a
// chat whose own model is the subscription's doesn't start; any other starts without it, its
// label without Claude Code's mark, so it is renewed (and the download tried again) at a later
// message (staleImage).
func MountClaude(ctx context.Context, in *claudecode.Installer, spec *ChatSpec, paths *ChatPaths) error {
	if !spec.Claude {
		return nil
	}
	if err := in.Ensure(ctx, nil); err != nil {
		if spec.ClaudeModel {
			return err
		}
		log.Printf("Claude Code for %s: %v (it starts without it)", spec.ThreadID, err)
		spec.Claude = false
		spec.ImageID = strings.TrimSuffix(spec.ImageID, claudeMark())
		return nil
	}
	paths.Claude = in.Dir()
	return nil
}

func claudeMark() string { return "/claude-" + claudecode.Version() }

// withClaudeMark adds Claude Code's version to a container's image label when it has Claude
// Code (on), so staleImage restarts a chat's idle container when a subscription is added or
// removed, or the pin moves, as it does for a new image (runnerrenew.go). "" stays "" (can't tell).
func withClaudeMark(image string, on bool) string {
	if image == "" || !on {
		return image
	}
	return image + claudeMark()
}

// WarmClaude downloads Claude Code on this server in the background (a subscription was just
// added), so the first chat on it doesn't wait for the download. Machines download it at their
// first such chat.
func (e *Engine) WarmClaude() {
	if NoClaudeDownload { // (tests: claudecode's TestPinnedBinaryOffline downloads it, when asked)
		return
	}
	e.claude.ForgetFailure() // (added again, perhaps after fixing what failed: try now)
	e.goBG(func() {
		ctx, cancel := context.WithTimeout(e.bgCtx, 30*time.Minute)
		defer cancel()
		if err := e.claude.Ensure(ctx, nil); err != nil {
			log.Printf("Claude Code: %v", err)
		} else {
			e.claudeFails.Delete(store.LocalMachine) // (this server has it now: its chats may restart into it)
		}
	})
}

// claudeSubAddress checks a subscription is at Anthropic's own address before the gateway
// sends its token (a variable: the gateway's test points one at its mock).
var claudeSubAddress = AtVendor

// NoClaudeDownload keeps WarmClaude from downloading Claude Code (set by tests; not
// testing.Testing(), which would link package testing into swbctl).
var NoClaudeDownload bool

// syncClaudeModels lists the pinned Claude Code's models under every subscription (no call is
// made: they're the pin's). At start: a Switchboard update may have moved the pin.
func (e *Engine) syncClaudeModels() {
	ps, err := e.st.Providers()
	if err != nil {
		log.Printf("Claude subscription models: %v", err)
		return
	}
	names, caps := claudeSubModels()
	for _, p := range ps {
		if p.Kind == KindClaudeSub {
			if err := e.st.SyncModels(p.ID, names, caps); err != nil {
				log.Printf("Claude subscription models of %s: %v", p.ID, err)
			}
		}
	}
}

// isClaudeSub: the model is a Claude subscription's.
func isClaudeSub(st *store.Store, modelID string) bool {
	m, err := st.Model(modelID)
	if err != nil {
		return false
	}
	kind, err := st.ProviderKind(m.ProviderID) // (its kind only: no key unsealed, at every idle message)
	return err == nil && kind == KindClaudeSub
}

// claudeForConsult: asking a consult on a subscription's model is refused up front only when
// its host's container runs without Claude Code because the download failed on its machine
// (it isn't restarted for it then: claudeMissingAccepted). A container that merely predates
// the subscription is restarted with it when the asker's message comes, if idle; a busy one
// is caught when the consult starts (claudeMissingFor).
func (e *Engine) claudeForConsult(host *store.Thread, modelID string) error {
	if !isClaudeSub(e.st, modelID) {
		return nil
	}
	rt := e.liveRuntime(host.ID)
	if rt == nil || !e.containerRunning(rt) || !e.lacksClaude(rt) {
		return nil
	}
	if e.claudeFailedRecently(rt.machine) {
		return errors.New(claudeNotDownloaded)
	}
	return nil
}

const claudeNotDownloaded = "this chat's container has no Claude Code (it couldn't be downloaded on its machine), so a Claude subscription's model can't be consulted in it; it tries again within the hour, or ask a model of an API key"

// claudeMissingFor: why a consult on modelID can't run in container rt ("" when it can).
func (e *Engine) claudeMissingFor(modelID string, rt *threadRT) string {
	if !isClaudeSub(e.st, modelID) || !e.lacksClaude(rt) {
		return ""
	}
	if e.claudeFailedRecently(rt.machine) {
		return claudeNotDownloaded
	}
	return "the chat's container started before the Claude subscription was set up, so it has no Claude Code yet: it restarts with it at its next message, once idle; ask again then"
}

// lacksClaude: container rt is known to have started without Claude Code (its label has no
// mark of any version: one on the previous pin still has it; an unknown or empty label can't
// tell).
func (e *Engine) lacksClaude(rt *threadRT) bool {
	img, known := rt.imageMark()
	return known && img != "" && !strings.Contains(img, "/claude-")
}
