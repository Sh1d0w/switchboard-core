package core

import (
	"encoding/json"
	"slices"
	"sync"
	"time"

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

// maskKey names a set of forms: a project's own (Engine.mask) or a ServerMask scope's.
type maskKey struct {
	server bool
	key    string
}

// maskRetire: how long a server credential that was removed or replaced is still masked. The
// log is cleaned a moment after it is written, and a line written just before a secret was
// deleted must not be cleaned without it; a replaced key may also still work at its vendor.
const maskRetire = 10 * time.Minute

// maskEntry is one set of forms.
type maskEntry struct {
	vals    []string  // what to mask: built, and the retired forms still held
	built   []string  // as they were read from the credentials
	expires time.Time // when a retired form leaves vals (zero: none is held)
}

// maskCache holds the forms the masks mask, made at one credVersion and made again once the
// credentials change.
type maskCache struct {
	mu    sync.Mutex
	ver   credVersion
	forms map[maskKey]maskEntry // made at ver
	// stale: the forms last made before ver, used while the credentials can't be read (a
	// failed read is never kept as "no secrets")
	stale map[maskKey]maskEntry
	// retired: a ServerMask scope's forms that left its credentials, and until when each is
	// still masked
	retired map[maskKey]map[string]time.Time
}

// get returns the forms cached under k, made with build when they aren't there. The version is
// read before build reads the credentials, so a change made meanwhile has them made again on
// the next call. When build fails nothing is cached: the forms made last come back, and ok is
// false when there are none (the caller then has nothing to mask with). build runs outside the
// cache's lock (it reads the database): two callers may build the same forms at once.
func (c *maskCache) get(e *Engine, k maskKey, build func() ([]string, error)) (vals []string, ok bool) {
	now := time.Now()
	c.mu.Lock()
	if v := (credVersion{e.st.CredentialsVersion(), tokensMinted.Load()}); v != c.ver || c.forms == nil {
		if c.stale == nil {
			c.stale, c.retired = map[maskKey]maskEntry{}, map[maskKey]map[string]time.Time{}
		}
		for k, ent := range c.forms {
			c.stale[k] = ent
		}
		c.ver, c.forms = v, map[maskKey]maskEntry{}
	}
	if ent, ok := c.forms[k]; ok {
		if ent.expires.IsZero() || now.Before(ent.expires) {
			c.mu.Unlock()
			return ent.vals, true
		}
		c.stale[k] = ent // (a retired form is due: made again without it)
		delete(c.forms, k)
	}
	ver := c.ver
	c.mu.Unlock()

	built, err := build()

	c.mu.Lock()
	defer c.mu.Unlock()
	prev, had := c.stale[k]
	if err != nil {
		return prev.vals, had
	}
	ent := maskEntry{vals: built, built: built}
	if k.server {
		ret := c.retired[k]
		if had {
			for _, v := range prev.built {
				if _, found := slices.BinarySearchFunc(built, v, compareForms); !found {
					if ret == nil {
						ret = map[string]time.Time{}
						c.retired[k] = ret
					}
					if _, held := ret[v]; !held {
						ret[v] = now.Add(maskRetire)
					}
				}
			}
		}
		var held []string
		for v, until := range ret {
			if !now.Before(until) {
				delete(ret, v)
				continue
			}
			held = append(held, v)
			if ent.expires.IsZero() || until.Before(ent.expires) {
				ent.expires = until
			}
		}
		if len(held) > 0 {
			ent.vals = sortForms(append(held, built...))
		}
	}
	if c.ver == ver { // (not when the credentials changed meanwhile: the next call reads them again)
		c.forms[k] = ent
		delete(c.stale, k)
	}
	return ent.vals, true
}

// forget drops what is held of a project that is gone (the log's own scope, AllProjects, keeps
// its secrets masked for maskRetire).
func (c *maskCache) forget(projectID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, k := range []maskKey{{false, projectID}, {true, projectID}} {
		delete(c.forms, k)
		delete(c.stale, k)
		delete(c.retired, k)
	}
}

// serverForms: what ServerMask masks for a scope (a project id, AllProjects, or "" for none of
// the projects' own secrets), longest first; ok is false when the credentials couldn't be read
// and none were read before.
func (e *Engine) serverForms(scope string) (vals []string, ok bool) {
	return e.masks.get(e, maskKey{true, scope}, func() ([]string, error) {
		all, err := e.st.AllSecrets()
		if err != nil {
			return nil, err
		}
		var secs []store.Secret
		for _, x := range all { // (every project's registry logins: the server pulls with them)
			if scope == AllProjects || x.Scope == store.ScopeRegistry {
				secs = append(secs, x)
			}
		}
		if scope != "" && scope != AllProjects {
			own, err := e.st.Secrets(scope)
			if err != nil {
				return nil, err
			}
			secs = append(secs, own...)
		}
		server, err := e.serverCredentialForms()
		if err != nil {
			return nil, err
		}
		return sortForms(append(secretsForms(secs), server...)), nil
	})
}

// serverCredentialForms: the forms of the server's own credentials (registry logins aside).
func (e *Engine) serverCredentialForms() ([]string, error) {
	var vals []string
	add := func(vs ...string) {
		for _, v := range vs {
			vals = append(vals, secretForms(v)...)
		}
	}
	ps, err := e.st.Providers()
	if err != nil {
		return nil, err
	}
	for _, p := range ps {
		add(p.APIKey)
		if p.Kind == KindChatGPTPlan {
			t, err := e.st.PlanTokens(p.ID)
			if err != nil {
				return nil, err
			}
			add(t.Refresh)
		}
	}
	cs, err := e.st.Connections()
	if err != nil {
		return nil, err
	}
	for _, c := range cs {
		add(connectionSecretValues(c.Secret)...)
	}
	add(installationTokens()...)
	ms, err := e.st.McpServers()
	if err != nil {
		return nil, err
	}
	for i := range ms {
		cred, client := readCred(&ms[i]), readClient(&ms[i])
		add(cred.Access, cred.Refresh, cred.Value, client.Secret)
	}
	b, err := e.st.BackupConfig()
	if err != nil {
		return nil, err
	}
	if b != nil {
		add(b.AccessKey, b.SecretKey, b.Key)
	}
	ss, err := e.st.SealedSettings()
	if err != nil {
		return nil, err
	}
	for _, v := range ss {
		add(v)
	}
	// (the sealed settings by name too: without a vault key, a development server, they
	// aren't told apart from the other settings)
	for _, k := range []string{webSecretKey, searxngSecretKey} {
		v, err := e.st.SealedSetting(k)
		if err != nil {
			return nil, err
		}
		add(v)
	}
	// the server's own keys: what chats' note keys and the built images' marks are made from
	add(e.st.Setting(noteKeySetting), e.st.Setting(imageMarkSetting))
	return vals, nil
}

// maskWithheld stands for text that couldn't be masked: the credentials couldn't be read (the
// database failed), so nothing of the text is shown rather than all of it.
const maskWithheld = "(withheld: the server's credentials couldn't be read to mask this)"

// ServerMask masks text read on the server's side: the scope's project secrets (a project id;
// AllProjects for every project's; "" for none) and every server credential, as they are now.
// Mask before clipping, so a cut can't leave part of a secret behind. When the credentials can't
// be read, and never were, the text is withheld (maskWithheld).
func (e *Engine) ServerMask(scope string) func(string) string {
	vals, ok := e.serverForms(scope)
	if !ok {
		return func(s string) string {
			if s == "" {
				return s
			}
			return maskWithheld
		}
	}
	return func(s string) string { return maskString(s, vals) }
}

// ServerMaskJSON is ServerMask for a JSON payload: the values in its strings (never its keys).
// A payload that isn't JSON comes back as a JSON string of its text, masked.
func (e *Engine) ServerMaskJSON(scope string) func(json.RawMessage) json.RawMessage {
	mask := e.ServerMask(scope)
	vals, ok := e.serverForms(scope)
	return func(raw json.RawMessage) json.RawMessage {
		switch {
		case !json.Valid(raw):
			b, _ := json.Marshal(mask(string(raw)))
			return b
		case !ok:
			return MapJSONStrings(raw, mask)
		}
		return maskPayload(raw, vals)
	}
}
