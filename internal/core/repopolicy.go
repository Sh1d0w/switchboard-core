package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Repository URL policy. The server clones and fetches a project's repositories as its own
// user, and a chat then sees what came back, so what a repository URL may name is limited:
//
//   - a local path (plain, or file:///path) only inside a "Local repository folders" entry,
//     symlinks resolved, with no "..", and never inside Switchboard's own data;
//   - https:// and ssh:// (or scp-style user@host:path) only to a public host (no loopback,
//     private, link-local or mesh (CGNAT) address, no .local/.internal or single-label name), or
//     to a host listed in "Private git hosts";
//   - nothing else (http://, git://, transport::address, relative paths).
//
// Every clone, fetch and push of a repository's URL goes through remoteGit: the URL is
// checked again and the host resolved then (and pinned to the address checked, against DNS
// rebinding), and git runs with a protocol allowlist, no SSH agent or keys, no credential
// helpers or user/system git config, no redirects and no submodules. Authenticated access
// is only through connections (GitHub App, GitLab), whose token goes to their host alone.

// settingRepoPolicy holds both lists as one JSON value (saved together; absent until the
// first start with the policy).
const settingRepoPolicy = "repos:policy"

// RepoPolicy is the server's two repository settings.
type RepoPolicy struct {
	LocalFolders []string `json:"local_folders"` // where local repositories may live
	PrivateHosts []string `json:"private_hosts"` // the user's own git servers (host, or *.suffix)
}

// RepoOutsideHint ends every message about a repository the policy doesn't allow.
const RepoOutsideHint = "This repository is outside the allowed folders / hosts: add it in Settings or change it"

// RepoPolicyError: a repository the policy refuses. Outside: allowed folders or hosts would
// let it in (the rest are URLs no setting allows, e.g. http://).
type RepoPolicyError struct {
	Repo    string
	Reason  string
	Outside bool
}

func (e *RepoPolicyError) Error() string {
	if e.Outside {
		return fmt.Sprintf("repository %s: %s. %s.", e.Repo, e.Reason, RepoOutsideHint)
	}
	return fmt.Sprintf("repository %s: %s", e.Repo, e.Reason)
}

// RepoPolicy returns the repository settings.
func (e *Engine) RepoPolicy() RepoPolicy {
	var p RepoPolicy
	_ = json.Unmarshal([]byte(e.st.Setting(settingRepoPolicy)), &p)
	if p.LocalFolders == nil {
		p.LocalFolders = []string{}
	}
	if p.PrivateHosts == nil {
		p.PrivateHosts = []string{}
	}
	return p
}

// SetRepoPolicy checks and saves the repository settings, returning them as saved.
func (e *Engine) SetRepoPolicy(p RepoPolicy) (RepoPolicy, error) {
	folders, hosts := []string{}, []string{}
	for _, f := range p.LocalFolders {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		if !filepath.IsAbs(f) {
			return RepoPolicy{}, fmt.Errorf("local repository folder %q: give the full path (starting with /)", f)
		}
		if slices.Contains(strings.Split(f, "/"), "..") {
			return RepoPolicy{}, fmt.Errorf("local repository folder %q: no .. in the path", f)
		}
		f = filepath.Clean(f)
		if f == "/" {
			return RepoPolicy{}, errors.New("local repository folders: choose a folder, not the whole disk")
		}
		if fi, err := os.Stat(f); err != nil || !fi.IsDir() {
			return RepoPolicy{}, fmt.Errorf("local repository folder %s: no such folder on the server", f)
		}
		if real, err := filepath.EvalSymlinks(f); err == nil && e.dataDirHolds(real) {
			return RepoPolicy{}, fmt.Errorf("local repository folder %s: that is Switchboard's own data", f)
		}
		if !slices.Contains(folders, f) {
			folders = append(folders, f)
		}
	}
	for _, h := range p.PrivateHosts {
		h = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(h), "."))
		if h == "" {
			continue
		}
		h = strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")
		if !validHost(strings.TrimPrefix(h, "*.")) || (strings.HasPrefix(h, "*.") && numericName(h[2:])) {
			return RepoPolicy{}, fmt.Errorf("private git host %q: give just the host name or address, e.g. git.example.lan or *.corp.example", h)
		}
		if !slices.Contains(hosts, h) {
			hosts = append(hosts, h)
		}
	}
	saved := RepoPolicy{LocalFolders: folders, PrivateHosts: hosts}
	b, _ := json.Marshal(saved)
	if err := e.st.SetSetting(settingRepoPolicy, string(b)); err != nil {
		return RepoPolicy{}, err
	}
	return saved, nil
}

// initRepoPolicy runs once, on the first start with the policy: the local folders start
// with the user's home only when existing projects already use local repositories there
// (else they start empty and the settings explain them). Projects whose repositories don't
// pass are flagged, never changed.
func (e *Engine) initRepoPolicy() {
	if e.st.Setting(settingRepoPolicy) != "" {
		return
	}
	projects, perr := e.st.Projects()
	if perr != nil {
		return // (tried again on the next start)
	}
	folders := []string{}
	home, err := os.UserHomeDir()
	realHome, err2 := filepath.EvalSymlinks(home)
	if err == nil && err2 == nil && home != "/" {
		for _, p := range projects {
			for _, r := range p.Repos {
				t, err := parseRepoURL(r.URL)
				if err != nil || !t.local {
					continue
				}
				if real, err := filepath.EvalSymlinks(t.path); err == nil && within(real, realHome) && !e.dataDirHolds(real) {
					folders = []string{filepath.Clean(home)}
				}
			}
		}
	}
	b, _ := json.Marshal(RepoPolicy{LocalFolders: folders, PrivateHosts: []string{}})
	_ = e.st.SetSetting(settingRepoPolicy, string(b))
	if len(folders) > 0 {
		log.Printf("repository policy: local repositories are allowed under %s (existing projects use it); change it in Settings", home)
	}
}

// within: path is root or under it (both cleaned, absolute).
func within(path, root string) bool {
	return path == root || strings.HasPrefix(path, strings.TrimSuffix(root, "/")+"/")
}

func (e *Engine) dataDirHolds(path string) bool {
	d, err := filepath.EvalSymlinks(e.cfg.DataDir)
	if err != nil {
		d = filepath.Clean(e.cfg.DataDir)
	}
	return within(path, d)
}

// ---------- parsing ----------

// repoTarget is what a repository URL names.
type repoTarget struct {
	local  bool
	path   string // local: the absolute path as given
	scheme string // remote: https or ssh (scp-style included)
	host   string // remote: lower case, an IPv6 address without brackets
	port   string // remote: "" for the default
}

var (
	hostLabelRe   = regexp.MustCompile(`^[a-z0-9_]([a-z0-9_-]{0,61}[a-z0-9_])?$`)
	transportAddr = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*::`) // git's transport::address (ext:: runs commands)
)

// validHost: a host name or an IP address (no zone), nothing a shell or URL would read
// differently.
func validHost(h string) bool {
	if a, err := netip.ParseAddr(h); err == nil {
		return a.Zone() == ""
	}
	h = strings.TrimSuffix(h, ".")
	if h == "" || len(h) > 253 {
		return false
	}
	for _, l := range strings.Split(h, ".") {
		if !hostLabelRe.MatchString(l) {
			return false
		}
	}
	return true
}

// parseRepoURL reads a repository URL as git would, refusing every form the policy has no
// place for.
func parseRepoURL(raw string) (repoTarget, error) {
	switch {
	case raw == "":
		return repoTarget{}, errors.New("no URL")
	case strings.ContainsAny(raw, "\x00\r\n\t"):
		return repoTarget{}, errors.New("a URL can't contain control characters")
	case !strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "file:") && strings.ContainsAny(raw, "#?\\%"):
		// (Go's URL parser ends the host at # or ?, git doesn't: ssh://1.1.1.1#@10.0.0.1/x
		// would be checked as one host and reached as another)
		return repoTarget{}, errors.New("a repository address can't contain #, ?, % or \\")
	case strings.HasPrefix(raw, "-"):
		return repoTarget{}, errors.New("a URL can't start with -")
	case strings.HasPrefix(raw, "/"):
		return repoTarget{local: true, path: raw}, nil
	case strings.HasPrefix(raw, "~"):
		return repoTarget{}, errors.New("write the full path (starting with /), not ~")
	case transportAddr.MatchString(raw):
		return repoTarget{}, errors.New("git's transport::address form isn't allowed: use https://, ssh:// or a local path")
	}
	if i := strings.Index(raw, "://"); i >= 0 {
		scheme := strings.ToLower(raw[:i])
		u, err := url.Parse(raw)
		if err != nil {
			return repoTarget{}, errors.New("not a valid URL")
		}
		switch scheme {
		case "file":
			if (u.Host != "" && u.Host != "localhost") || !strings.HasPrefix(u.Path, "/") {
				return repoTarget{}, errors.New("a file:// URL must name a path on the server (file:///path)")
			}
			return repoTarget{local: true, path: u.Path}, nil
		case "https", "ssh":
			host := strings.ToLower(u.Hostname())
			if host == "" || strings.Contains(u.Host, "%") || !validHost(host) {
				return repoTarget{}, errors.New("not a valid host in the URL")
			}
			return repoTarget{scheme: scheme, host: host, port: u.Port()}, nil
		case "http":
			return repoTarget{}, errors.New("http:// isn't allowed (it isn't encrypted): use https://")
		default:
			return repoTarget{}, fmt.Errorf("%s:// isn't allowed: use https://, ssh:// or a local path", scheme)
		}
	}
	// scp-style [user@]host:path, which git reads so when a colon comes before any slash
	var host, path string
	if open := strings.Index(raw, "["); open >= 0 && (open == 0 || raw[open-1] == '@') && !strings.ContainsAny(raw[:open], "/:") {
		end := strings.Index(raw, "]:")
		if end < open {
			return repoTarget{}, errors.New("not a valid repository address")
		}
		host, path = raw[open+1:end], raw[end+2:]
	} else {
		colon, slash := strings.Index(raw, ":"), strings.Index(raw, "/")
		if colon < 0 || (slash >= 0 && slash < colon) {
			return repoTarget{}, errors.New("a relative path: give the full path (starting with /) or an https:// or ssh:// URL")
		}
		hp := raw[:colon]
		host, path = hp[strings.LastIndex(hp, "@")+1:], raw[colon+1:]
	}
	host = strings.ToLower(host)
	if host == "" || path == "" || !validHost(host) {
		return repoTarget{}, errors.New("not a valid repository address (user@host:path)")
	}
	return repoTarget{scheme: "ssh", host: host}, nil
}

// ---------- hosts ----------

// notPublicSuffixes are names that never name a public host.
var notPublicSuffixes = []string{".localhost", ".local", ".localdomain", ".internal", ".lan", ".home.arpa", ".intranet", ".corp", ".home", ".private"}

// hostListed: host is in a private hosts list (exact, or under a *.suffix entry).
func hostListed(host string, list []string) bool {
	host = strings.TrimSuffix(host, ".")
	for _, h := range list {
		if suffix, ok := strings.CutPrefix(h, "*"); ok && strings.HasPrefix(suffix, ".") {
			if strings.HasSuffix(host, suffix) {
				return true
			}
		} else if h == host {
			return true
		}
	}
	return false
}

// hostNotPublic says why a host isn't a public one by its name or address alone ("": it may
// be; resolving decides).
func hostNotPublic(host string) string {
	h := strings.TrimSuffix(host, ".")
	if a, err := netip.ParseAddr(h); err == nil {
		if !publicAddr(a) {
			return host + " is a loopback, private, link-local or mesh (CGNAT) address"
		}
		return ""
	}
	if h == "localhost" || !strings.Contains(h, ".") || numericName(h) {
		return host + " isn't a public host name"
	}
	for _, s := range notPublicSuffixes {
		if strings.HasSuffix(h, s) {
			return host + " is a local network name"
		}
	}
	return ""
}

// numericName: a name the resolver may read as an address in another form (127.1,
// 0x7f.0.0.1, 2130706433), whose last label is a number. No public name ends so.
func numericName(h string) bool {
	last := h[strings.LastIndex(h, ".")+1:]
	if l := strings.ToLower(last); strings.HasPrefix(l, "0x") {
		return true
	}
	return last != "" && strings.Trim(last, "0123456789") == ""
}

// lookupIP resolves a host name (tests replace it).
var lookupIP = func(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

type resolved struct {
	at     time.Time
	addrs  []netip.Addr
	reason string
	err    error
}

// resolvedHosts caches resolvePublic for a short while: one chat's start checks a host a
// few times over (start gate, clone, fetch).
var resolvedHosts sync.Map // host → resolved

// resolvePublic resolves host and returns its addresses to connect to, if every one is
// public. lookupErr: it couldn't be resolved at all.
func resolvePublic(ctx context.Context, host string) (addrs []netip.Addr, reason string, lookupErr error) {
	if a, err := netip.ParseAddr(strings.TrimSuffix(host, ".")); err == nil {
		return []netip.Addr{a}, "", nil // (hostNotPublic checked it)
	}
	if c, ok := resolvedHosts.Load(host); ok && time.Since(c.(resolved).at) < 30*time.Second {
		r := c.(resolved)
		return r.addrs, r.reason, r.err
	}
	lctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	found, err := lookupIP(lctx, host)
	if err == nil && len(found) == 0 {
		err = errors.New("no addresses")
	}
	r := resolved{at: time.Now(), err: err}
	for _, a := range found {
		if a = a.Unmap(); err == nil && !publicAddr(a) {
			r.reason = fmt.Sprintf("%s resolves to %s, a loopback, private, link-local or mesh (CGNAT) address", host, a)
			r.addrs = nil
			break
		} else if !slices.Contains(r.addrs, a) {
			r.addrs = append(r.addrs, a)
		}
	}
	if err != nil {
		r.addrs = nil
	}
	if ctx.Err() == nil { // (a cancelled request says nothing about the host)
		resolvedHosts.Store(host, r)
	}
	return r.addrs, r.reason, r.err
}

// ---------- checking ----------

type repoCheck int

const (
	checkStatic  repoCheck = iota // name and address rules only (no DNS): the project settings' flag
	checkLenient                  // resolve too, but a failed lookup passes: saving a project, starting a chat
	checkStrict                   // resolve, failing closed, and pin the address: every clone, fetch and push
)

// repoAccess is how git may reach a repository that passed the policy.
type repoAccess struct {
	url    string // what git is given: a local repository's resolved path, or the URL
	local  bool
	scheme string
	host   string
	port   string
	pins   []netip.Addr // the checked addresses git must connect to (none: the host is an address, or private)
}

// checkRepo applies the policy to a repository's URL.
func (e *Engine) checkRepo(ctx context.Context, r store.Repo, how repoCheck) (*repoAccess, error) {
	fail := func(outside bool, reason string) (*repoAccess, error) {
		return nil, &RepoPolicyError{Repo: r.Name, Reason: reason, Outside: outside}
	}
	t, err := parseRepoURL(r.URL)
	if err != nil {
		return fail(false, err.Error())
	}
	pol := e.RepoPolicy()
	if t.local {
		path, outside, reason := e.localRepoPath(t.path, pol.LocalFolders)
		if reason != "" {
			return fail(outside, reason)
		}
		return &repoAccess{url: path, local: true}, nil
	}
	a := &repoAccess{url: r.URL, scheme: t.scheme, host: t.host, port: t.port}
	if hostListed(t.host, pol.PrivateHosts) {
		if reason := notTheServer(ctx, t.host, how != checkStatic, how == checkStrict); reason != "" {
			return fail(true, reason)
		}
		return a, nil // the user's own server: any address but this computer's
	}
	if reason := hostNotPublic(t.host); reason != "" {
		return fail(true, reason)
	}
	if how == checkStatic {
		return a, nil
	}
	addrs, reason, lerr := resolvePublic(ctx, t.host)
	switch {
	case reason != "":
		return fail(true, reason)
	case lerr != nil && how == checkStrict:
		return fail(false, fmt.Sprintf("couldn't look up %s: %v", t.host, lerr))
	case lerr == nil && !isAddr(t.host):
		a.pins = addrs
	}
	return a, nil
}

func isAddr(h string) bool { _, err := netip.ParseAddr(strings.TrimSuffix(h, ".")); return err == nil }

// localRepoPath resolves a local repository's path and checks it is inside one of the
// local folders. reason is "" when it is; outside: a folder setting would allow it.
func (e *Engine) localRepoPath(path string, folders []string) (real string, outside bool, reason string) {
	if !filepath.IsAbs(path) {
		return "", false, "give the full path (starting with /)"
	}
	if slices.Contains(strings.Split(path, "/"), "..") {
		return "", false, "a path with .. isn't allowed: give the repository's own path"
	}
	real, err := filepath.EvalSymlinks(path)
	missing := err != nil
	if missing {
		real = filepath.Clean(path) // (still says whether it would be allowed)
	}
	if e.dataDirHolds(real) {
		return "", false, "Switchboard's own data can't be a repository"
	}
	if len(folders) == 0 {
		return "", true, "local repositories are allowed only inside Local repository folders, and none are set"
	}
	inside := false
	for _, f := range folders {
		rf, err := filepath.EvalSymlinks(f)
		if err == nil && within(real, rf) {
			inside = true
			break
		}
	}
	switch {
	case !inside:
		return "", true, path + " isn't inside a local repository folder"
	case missing:
		return "", false, "there's no repository at " + path
	}
	return real, false, ""
}

// ---------- projects ----------

// CheckProjectRepos is the gate before a chat starts: every repository must pass the policy
// now (an existing project's may not, after an upgrade or a change of settings).
func (e *Engine) CheckProjectRepos(ctx context.Context, p *store.Project) error {
	for _, r := range ProjectRepos(p) {
		if r.URL == "" {
			continue
		}
		if err := e.checkFlagged(ctx, p, r); err != nil {
			return err
		}
	}
	return nil
}

// checkFlagged is checkRepo (lenient), remembering a refusal for what the host resolves to.
func (e *Engine) checkFlagged(ctx context.Context, p *store.Project, r store.Repo) error {
	key := p.ID + "\x00" + r.Name
	_, err := e.checkRepo(ctx, r, checkLenient)
	if _, serr := e.checkRepo(ctx, r, checkStatic); err != nil && serr == nil {
		e.repoFlagged.Store(key, err.Error())
	} else {
		e.repoFlagged.Delete(key)
	}
	return err
}

// RepoProblems lists the repositories of a project the policy doesn't allow (name →
// message), for project settings. By name, address and path only, without DNS, except for
// a repository a chat's start refused for what its host resolved to, which is checked
// again (it may have been listed since).
func (e *Engine) RepoProblems(ctx context.Context, p *store.Project) map[string]string {
	out := map[string]string{}
	for _, r := range ProjectRepos(p) {
		if r.URL == "" {
			continue
		}
		_, err := e.checkRepo(ctx, r, checkStatic)
		if _, flagged := e.repoFlagged.Load(p.ID + "\x00" + r.Name); err == nil && flagged {
			err = e.checkFlagged(ctx, p, r)
		}
		if err != nil {
			out[r.Name] = err.Error()
		}
	}
	return out
}

// CheckNewRepos applies the policy when a project is saved, to the repositories that are new
// or whose URL changed (before: the project's repositories until now). One already there
// keeps its flag rather than blocking every other change to the project.
func (e *Engine) CheckNewRepos(ctx context.Context, repos, before []store.Repo) error {
	for _, r := range repos {
		if r.URL == "" || slices.ContainsFunc(before, func(o store.Repo) bool { return o.Name == r.Name && o.URL == r.URL }) {
			continue
		}
		if _, err := e.checkRepo(ctx, r, checkLenient); err != nil {
			return err
		}
	}
	return nil
}

// ---------- running git ----------

// remoteGit runs the git commands that reach one repository's URL (clone, fetch, ls-remote,
// push), after checking it against the policy now.
type remoteGit struct {
	acc *repoAccess
	env []string
}

// remoteGitFor checks r strictly and prepares git to reach it. creds: a connection's
// credentials for its host (gitCredentials), or none.
func (e *Engine) remoteGitFor(ctx context.Context, r store.Repo, creds []string) (*remoteGit, error) {
	acc, err := e.checkRepo(ctx, r, checkStrict)
	if err != nil {
		return nil, err
	}
	return &remoteGit{acc: acc, env: e.remoteGitEnv(acc, creds)}, nil
}

// url is what git is given for the repository.
func (g *remoteGit) url() string { return g.acc.url }

func (g *remoteGit) run(ctx context.Context, dir string, args ...string) (string, error) {
	return runGit(ctx, dir, g.env, append(g.acc.gitArgs(), args...)...)
}

// gitArgs go before the subcommand of every git command that reaches the repository.
func (a *repoAccess) gitArgs() []string {
	args := []string{"-c", "protocol.allow=never", "-c", "protocol.https.allow=always", "-c", "protocol.ssh.allow=always"}
	if a.local {
		args = append(args, "-c", "protocol.file.allow=always")
	}
	args = append(args,
		"-c", "credential.helper=", // (none: the config below is empty anyway)
		"-c", "http.emptyAuth=false", // no Negotiate (Kerberos) with a ticket of the user's
		"-c", "http.followRedirects=false", // a public host can't send git on to an internal one
		"-c", "submodule.recurse=false", "-c", "fetch.recurseSubmodules=false", "-c", "push.recurseSubmodules=no",
		"-c", "core.hooksPath=/dev/null")
	if len(a.pins) > 0 && a.scheme == "https" {
		port := a.port
		if port == "" {
			port = "443"
		}
		var ips []string
		for _, p := range a.pins {
			if p.Is6() {
				ips = append(ips, "["+p.String()+"]")
			} else {
				ips = append(ips, p.String())
			}
		}
		args = append(args, "-c", "http.curloptResolve="+a.host+":"+port+":"+strings.Join(ips, ","))
	}
	return args
}

// remoteGitEnv is the whole environment of such a git command: the server's, without
// anything that would lend it the user's access (SSH agent, git and SSH settings, HOME with
// its git config, credential helpers and .netrc), plus the connection's credentials.
func (e *Engine) remoteGitEnv(a *repoAccess, creds []string) []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "GIT_") || strings.HasPrefix(k, "SSH_") || strings.HasPrefix(k, "KRB5") || k == "HOME" || k == "XDG_CONFIG_HOME" {
			continue
		}
		env = append(env, kv)
	}
	home := e.gitHome()
	env = append(env, "HOME="+home, "XDG_CONFIG_HOME="+home, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"KRB5CCNAME=FILE:/dev/null", // (not the user's default ticket cache)
		"GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=", "SSH_ASKPASS=",
		"GIT_SSH_COMMAND="+e.sshCommandFor(a))
	return append(env, creds...)
}

// gitHome is an empty home for git reaching repositories: nothing of the user's in it.
func (e *Engine) gitHome() string {
	d := filepath.Join(e.cfg.DataDir, "git-home")
	_ = os.MkdirAll(d, 0o700)
	return d
}

// sshCommandFor is ssh with no identity at all (no agent, no key files, no Kerberos, no
// ~/.ssh/config), never prompting, trusting a host key on first use in Switchboard's own
// known_hosts, and connecting to the host or address that was checked, whatever git hands
// it as the host.
func (e *Engine) sshCommandFor(a *repoAccess) string {
	cmd := "ssh -F /dev/null -o IdentitiesOnly=yes -o IdentityAgent=none -o IdentityFile=none" +
		" -o PubkeyAuthentication=no -o GSSAPIAuthentication=no -o HostbasedAuthentication=no" +
		" -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o UpdateHostKeys=no" +
		" -o UserKnownHostsFile=" + shellQuote(filepath.Join(e.cfg.DataDir, "known_hosts"))
	if a.scheme == "ssh" { // (host and addresses are validated: no quoting needed)
		to := a.host
		if len(a.pins) > 0 {
			to = a.pins[0].String()
		}
		cmd += " -o HostKeyAlias=" + a.host + " -o HostName=" + to
	}
	return cmd
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
