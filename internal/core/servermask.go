package core

import (
	"encoding/json"
	"sync"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// ---------- the server's masks: what text from anywhere on the server must not show ----------

// A project's mask (Engine.mask) covers that project's secrets, in its own events. Text read on
// the server's side (its own log, and what Operator reads) can hold more: another project's
// secrets, or a credential of the server's own. ServerMask covers a scope's project secrets and
// every server credential: providers' keys, connections' secrets and installation tokens,
// connected tools' client secrets and tokens, registry passwords, the backup keys and the
// sealed settings (the web search key). Each is masked in the forms secretForms makes, before
// anything is clipped (maskAtCuts covers only the runner's own cut marks). Masking is a safety
// net, not a guarantee: ScrubSecrets (scrub.go) goes on top for the secrets nobody registered.

// AllProjects is ServerMask's scope for text that may come from any project (the server's own
// log): every project's secrets.
const AllProjects = "*"

// credVersion is the version of the credentials the masks are made from: the store's, and how
// many installation tokens were made (they're held in memory only).
type credVersion struct{ store, tokens uint64 }

// maskCache holds the forms the masks mask, made at one credVersion and made again once the
// credentials change.
type maskCache struct {
	mu       sync.Mutex
	ver      credVersion
	projects map[string][]string // project -> its secrets' forms (Engine.mask)
	server   map[string][]string // ServerMask's scope -> its forms
}

// get returns the forms cached under key (a project's or a ServerMask scope's), made with build
// when they aren't there. The version is read before build reads the credentials, so a change
// made meanwhile has them made again on the next call.
func (c *maskCache) get(e *Engine, server bool, key string, build func() []string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if v := (credVersion{e.st.CredentialsVersion(), tokensMinted.Load()}); v != c.ver || c.projects == nil {
		c.ver, c.projects, c.server = v, map[string][]string{}, map[string][]string{}
	}
	m := c.projects
	if server {
		m = c.server
	}
	if vals, ok := m[key]; ok {
		return vals
	}
	vals := build()
	m[key] = vals
	return vals
}

// serverForms: what ServerMask masks for a scope (a project id, AllProjects, or "" for none of
// the projects' own secrets), longest first.
func (e *Engine) serverForms(scope string) []string {
	return e.masks.get(e, true, scope, func() []string {
		all, _ := e.st.AllSecrets()
		var secs []store.Secret
		for _, x := range all { // (every project's registry logins: the server pulls with them)
			if scope == AllProjects || x.Scope == store.ScopeRegistry {
				secs = append(secs, x)
			}
		}
		if scope != "" && scope != AllProjects {
			own, _ := e.st.Secrets(scope)
			secs = append(secs, own...)
		}
		return sortForms(append(secretsForms(secs), e.serverCredentialForms()...))
	})
}

// serverCredentialForms: the forms of the server's own credentials (registry logins aside).
func (e *Engine) serverCredentialForms() []string {
	var vals []string
	add := func(vs ...string) {
		for _, v := range vs {
			vals = append(vals, secretForms(v)...)
		}
	}
	if ps, err := e.st.Providers(); err == nil {
		for _, p := range ps {
			add(p.APIKey)
		}
	}
	if cs, err := e.st.Connections(); err == nil {
		for _, c := range cs {
			add(connectionSecretValues(c.Secret)...)
		}
	}
	add(installationTokens()...)
	if ms, err := e.st.McpServers(); err == nil {
		for i := range ms {
			cred, client := readCred(&ms[i]), readClient(&ms[i])
			add(cred.Access, cred.Refresh, cred.Value, client.Secret)
		}
	}
	if b, err := e.st.BackupConfig(); err == nil && b != nil {
		add(b.AccessKey, b.SecretKey, b.Key)
	}
	if ss, err := e.st.SealedSettings(); err == nil {
		for _, v := range ss {
			add(v)
		}
	}
	return vals
}

// ServerMask masks text read on the server's side: the scope's project secrets (a project id;
// AllProjects for every project's; "" for none) and every server credential, as they are now.
// Mask before clipping, so a cut can't leave part of a secret behind.
func (e *Engine) ServerMask(scope string) func(string) string {
	vals := e.serverForms(scope)
	return func(s string) string { return maskString(s, vals) }
}

// ServerMaskJSON is ServerMask for a JSON payload: the values in its strings (never its keys).
func (e *Engine) ServerMaskJSON(scope string) func(json.RawMessage) json.RawMessage {
	vals := e.serverForms(scope)
	return func(raw json.RawMessage) json.RawMessage { return maskPayload(raw, vals) }
}
