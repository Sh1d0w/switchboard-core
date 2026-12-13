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
// CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1 the only request Claude Code 2.1.332 makes is
// POST /v1/messages to that URL; without it, it calls api.anthropic.com directly (feature flags,
// bootstrap, telemetry) with the placeholder. Not checked live: whether Anthropic takes the
// token from the server's address, the plan's real limit errors, and the model list below.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"testing"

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

var errClaudeSubOwnCalls = errors.New("a Claude subscription's models answer agents only (through Claude Code), not Switchboard's own calls (titles, advisor, model tests)")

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
// no call with it to check, as its only calls go through Claude Code).
func CheckClaudeToken(key string) error {
	if !strings.HasPrefix(key, claudeTokenPrefix) || len(key) <= len(claudeTokenPrefix) || strings.ContainsAny(key, " \t\r\n") {
		return fmt.Errorf("a Claude subscription takes the token `claude setup-token` prints (it starts %s)", claudeTokenPrefix)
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
	names := []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5", "claude-fable-5-2"}
	caps := map[string]store.Caps{}
	for _, n := range names {
		caps[n] = store.Caps{Tools: &yes, Vision: &yes, Reason: &yes, Context: 200_000, Efforts: all}
	}
	return names, caps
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
// path (Claude Code adds /v1/messages) and the chat's models as configured ones.
func agentProvider(k providerKind, base string, models map[string]any) (string, map[string]any) {
	return k.agent, map[string]any{"options": map[string]any{"baseURL": base}, "models": models}
}

// claudeWanted: a Claude subscription is set up, so chats get Claude Code (chatSpec).
func (e *Engine) claudeWanted() bool {
	ps, err := e.st.Providers()
	if err != nil {
		return false
	}
	for _, p := range ps {
		if p.Kind == KindClaudeSub {
			return true
		}
	}
	return false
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
	if testing.Testing() { // (a test binary never downloads it: claudecode's TestPinnedBinaryOffline does, when asked)
		return
	}
	e.goBG(func() {
		if err := e.claude.Ensure(e.bgCtx, nil); err != nil {
			log.Printf("Claude Code: %v", err)
		}
	})
}

// isClaudeSub: the model is a Claude subscription's.
func isClaudeSub(st *store.Store, modelID string) bool {
	m, err := st.Model(modelID)
	if err != nil {
		return false
	}
	pv, err := st.Provider(m.ProviderID)
	return err == nil && pv.Kind == KindClaudeSub
}
