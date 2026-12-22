package core

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// stubDNS answers lookups from a table for the test (an unknown name fails to resolve).
func stubDNS(t *testing.T, table map[string][]string) {
	t.Helper()
	old := lookupIP
	lookupIP = func(ctx context.Context, host string) ([]netip.Addr, error) {
		addrs, ok := table[host]
		if !ok {
			return nil, errors.New("no such host")
		}
		var out []netip.Addr
		for _, a := range addrs {
			out = append(out, netip.MustParseAddr(a))
		}
		return out, nil
	}
	forgetDNS()
	t.Cleanup(func() { lookupIP = old; forgetDNS() })
}

// forgetDNS drops what resolvePublic remembers.
func forgetDNS() {
	resolvedHosts.Range(func(k, _ any) bool { resolvedHosts.Delete(k); return true })
}

// policyEngine is a test engine with exactly these settings.
func policyEngine(t *testing.T, pol RepoPolicy) *Engine {
	t.Helper()
	e := newTestEngine(t)
	if _, err := e.SetRepoPolicy(pol); err != nil {
		t.Fatal(err)
	}
	return e
}

func outside(err error) bool {
	var pe *RepoPolicyError
	return errors.As(err, &pe) && pe.Outside
}

// Local repositories: only inside a local folder, with symlinks resolved and no "..", as a
// plain path or file://, and never Switchboard's own data.
func TestRepoPolicyLocalPaths(t *testing.T) {
	root := t.TempDir()
	elsewhere := t.TempDir()
	for _, d := range []string{filepath.Join(root, "app"), filepath.Join(elsewhere, "secret")} {
		if err := os.MkdirAll(filepath.Join(d, ".git"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.Symlink(filepath.Join(elsewhere, "secret"), filepath.Join(root, "escape")) // inside → outside
	_ = os.Symlink(filepath.Join(root, "app"), filepath.Join(elsewhere, "way-in"))    // outside → inside
	_ = os.Symlink(root, filepath.Join(elsewhere, "root-link"))                       // a folder given through a link
	e := policyEngine(t, RepoPolicy{LocalFolders: []string{filepath.Join(elsewhere, "root-link")}})
	ctx := context.Background()
	realApp, _ := filepath.EvalSymlinks(filepath.Join(root, "app"))
	for url, want := range map[string]string{
		filepath.Join(root, "app"):                                  "ok",
		"file://" + filepath.Join(root, "app"):                      "ok",
		"file://localhost" + filepath.Join(root, "app"):             "ok",
		filepath.Join(elsewhere, "way-in"):                          "ok", // what it resolves to is inside
		filepath.Join(elsewhere, "secret"):                          "outside",
		filepath.Join(root, "escape"):                               "outside",
		root + "/../" + filepath.Base(elsewhere) + "/secret":        "refused",
		root + "/app/../../" + filepath.Base(elsewhere) + "/secret": "refused",
		filepath.Join(root, "missing"):                              "refused", // inside, but nothing there
		"file://otherhost" + filepath.Join(root, "app"):             "refused",
		"~/app":       "refused",
		"app":         "refused",
		"./app":       "refused",
		"../app":      "refused",
		"file:app":    "outside", // (git reads it as ssh to a host named file)
		e.cfg.DataDir: "refused",
	} {
		acc, err := e.checkRepo(ctx, store.Repo{Name: "x", URL: url}, checkStrict)
		got := "ok"
		switch {
		case outside(err):
			got = "outside"
		case err != nil:
			got = "refused"
		}
		if got != want {
			t.Errorf("%s: %s (%v), want %s", url, got, err, want)
		}
		if err == nil && (!acc.local || acc.url != realApp) {
			t.Errorf("%s: git would be given %q, want the resolved %q", url, acc.url, realApp)
		}
		if err != nil && want == "outside" && !strings.Contains(err.Error(), RepoOutsideHint) {
			t.Errorf("%s: the message doesn't say what to do: %v", url, err)
		}
	}
	// no local folders: nothing local at all
	none := policyEngine(t, RepoPolicy{})
	if _, err := none.checkRepo(ctx, store.Repo{Name: "x", URL: filepath.Join(root, "app")}, checkStatic); !outside(err) || !strings.Contains(err.Error(), "none are set") {
		t.Errorf("no folders: %v", err)
	}
}

// Remote repositories: https and ssh (and scp-style) to public hosts only, unless listed as
// a private git host; the host is resolved when it's reached, and a lookup failure only
// refuses then.
func TestRepoPolicyHosts(t *testing.T) {
	stubDNS(t, map[string][]string{
		"github.com":          {"140.82.121.3"},
		"gitlab.example.com":  {"2a02:6b8::2:242", "172.65.251.78"},
		"rebind.example.com":  {"192.168.1.10"},
		"mixed.example.com":   {"140.82.121.4", "10.0.0.8"},
		"tailnet.example.com": {"100.101.102.103"},
		"git.corp.example":    {"10.1.2.3"},
		"src.corp.example":    {"10.1.2.4"},
		"ci.lab.example":      {"10.1.2.5"},
		"buildbox":            {"10.1.2.6"},
		"self.lab.example":    {"127.0.0.1"},
	})
	e := policyEngine(t, RepoPolicy{PrivateHosts: []string{"git.corp.example", "*.lab.example", "10.9.9.9", "fd00::9", "buildbox", "127.0.0.1"}})
	ctx := context.Background()
	type want struct{ static, lenient, strict string }
	ok, out, bad := "ok", "outside", "refused"
	for url, w := range map[string]want{
		"https://github.com/a/b.git":            {ok, ok, ok},
		"ssh://git@github.com/a/b.git":          {ok, ok, ok},
		"git@github.com:a/b.git":                {ok, ok, ok},
		"https://gitlab.example.com:8443/a.git": {ok, ok, ok},
		"https://140.82.121.3/a.git":            {ok, ok, ok},
		"https://[2606:4700::1111]/a.git":       {ok, ok, ok},
		"https://10.0.0.5/a.git":                {out, out, out},
		"https://127.0.0.1/a.git":               {out, out, out},
		"https://[::1]/a.git":                   {out, out, out},
		"git@[fd00::1]:a.git":                   {out, out, out},
		"git@[2606:4700::1111]:a.git":           {ok, ok, ok},
		"ssh://git@169.254.169.254/a.git":       {out, out, out},
		"ssh://git@100.100.1.1/a.git":           {out, out, out}, // CGNAT: the tailnet
		"https://git.local/a.git":               {out, out, out},
		"https://git.internal/a.git":            {out, out, out},
		"https://gitserver/a.git":               {out, out, out}, // single label
		"git@localhost:a.git":                   {out, out, out},
		"https://rebind.example.com/a.git":      {ok, out, out}, // a public-looking name with a private address
		"https://mixed.example.com/a.git":       {ok, out, out},
		"https://tailnet.example.com/a.git":     {ok, out, out},
		"https://nxdomain.example.com/a.git":    {ok, ok, bad}, // offline or a typo: refused when reached
		"https://git.corp.example/a.git":        {ok, ok, ok},  // listed
		"https://src.corp.example/a.git":        {ok, out, out},
		"https://ci.lab.example/a.git":          {ok, ok, ok},    // *.lab.example
		"https://self.lab.example/a.git":        {ok, out, out},  // listed, but resolves to this computer
		"https://127.0.0.1/x/a.git":             {out, out, out}, // listed, but this computer
		"https://lab.example/a.git":             {ok, ok, bad},
		"ssh://git@10.9.9.9/a.git":              {ok, ok, ok},
		"git@[fd00::9]:a.git":                   {ok, ok, ok},
		"https://buildbox/a.git":                {ok, ok, ok},
		"http://github.com/a.git":               {bad, bad, bad},
		"git://github.com/a.git":                {bad, bad, bad},
		"ftp://github.com/a.git":                {bad, bad, bad},
		"ext::sh -c touch% /tmp/x":              {bad, bad, bad},
		"-uhttps://github.com/a.git":            {bad, bad, bad},
		"https://%zz/a.git":                     {bad, bad, bad},
		"https://[fe80::1%25eth0]/a.git":        {bad, bad, bad},
		"git@bad_host!:a.git":                   {bad, bad, bad},
		"C:/x":                                  {out, out, out}, // (git reads it as ssh to host c)
		"-u:x":                                  {bad, bad, bad},
		"file://%zz/home/u/repo":                {bad, bad, bad},
		// git and Go must agree on the host: Go ends it at # or ?, git doesn't
		"ssh://1.1.1.1#@10.0.0.1/x":           {bad, bad, bad},
		"ssh://git.corp.example#@127.0.0.1/x": {bad, bad, bad},
		"https://140.82.121.3?@10.0.0.1/x":    {bad, bad, bad},
		"ssh://git@github.com/a%2fb.git":      {bad, bad, bad},
		// names the resolver may read as addresses
		"https://127.1/a.git":      {out, out, out},
		"https://0x7f.0.0.1/a.git": {out, out, out},
		"https://10.0.0.1./a.git":  {out, out, out},
		"https://2130706433/a.git": {out, out, out},
		"https://git.123/a.git":    {out, out, out},
	} {
		for i, how := range []repoCheck{checkStatic, checkLenient, checkStrict} {
			_, err := e.checkRepo(ctx, store.Repo{Name: "x", URL: url}, how)
			got := ok
			switch {
			case outside(err):
				got = out
			case err != nil:
				got = bad
			}
			if exp := []string{w.static, w.lenient, w.strict}[i]; got != exp {
				t.Errorf("%s (check %d): %s (%v), want %s", url, how, got, err, exp)
			}
		}
	}
}

// Every command that reaches a repository runs with the protocol allowlist (file only for an
// allowed local path), no redirects, credential helpers or submodules, the host pinned to
// the address checked, and none of the server user's SSH or git setup.
func TestRemoteGitArgsAndEnv(t *testing.T) {
	stubDNS(t, map[string][]string{"github.com": {"140.82.121.3"}, "v6.example.com": {"2606:4700::1111", "140.82.121.9"}, "git.example.lan": {"10.0.0.3"}})
	t.Setenv("SSH_AUTH_SOCK", "/run/user/1000/agent.sock")
	t.Setenv("GIT_SSH_COMMAND", "ssh -i ~/.ssh/id_ed25519")
	t.Setenv("GIT_SSH", "/usr/bin/ssh")
	t.Setenv("GIT_CONFIG_GLOBAL", "/home/me/.gitconfig")
	t.Setenv("GIT_ALLOW_PROTOCOL", "file:ext")
	t.Setenv("GIT_CONFIG_PARAMETERS", "'credential.helper'='store'")
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "app", ".git"), 0o700)
	t.Setenv("KRB5CCNAME", "FILE:/tmp/krb5cc_1000")
	e := policyEngine(t, RepoPolicy{LocalFolders: []string{root}, PrivateHosts: []string{"git.example.lan"}})
	ctx := context.Background()

	has := func(args []string, kv string) bool {
		for i := 0; i+1 < len(args); i++ {
			if args[i] == "-c" && args[i+1] == kv {
				return true
			}
		}
		return false
	}
	envOf := func(env []string, k string) (string, bool) {
		for _, kv := range env {
			if v, ok := strings.CutPrefix(kv, k+"="); ok {
				return v, true
			}
		}
		return "", false
	}
	for url, c := range map[string]struct {
		file    bool
		resolve string // http.curloptResolve, or ""
		ssh     string // what the ssh command connects to, or ""
	}{
		"https://github.com/a/b.git":          {resolve: "github.com:443:140.82.121.3"},
		"https://v6.example.com:8443/a.git":   {resolve: "v6.example.com:8443:[2606:4700::1111],140.82.121.9"}, // every address checked
		"https://140.82.121.3/a.git":          {},
		"https://git.example.lan/a.git":       {}, // a private host: any address, nothing to pin
		"git@github.com:a/b.git":              {ssh: "-o HostKeyAlias=github.com -o HostName=140.82.121.3"},
		"ssh://git@v6.example.com:2222/a.git": {ssh: "-o HostKeyAlias=v6.example.com -o HostName=2606:4700::1111"},
		"ssh://git@140.82.121.3/a.git":        {ssh: "-o HostKeyAlias=140.82.121.3 -o HostName=140.82.121.3"},
		"git@git.example.lan:a.git":           {ssh: "-o HostKeyAlias=git.example.lan -o HostName=git.example.lan"},
		filepath.Join(root, "app"):            {file: true},
	} {
		g, err := e.remoteGitFor(ctx, store.Repo{Name: "x", URL: url}, []string{"GIT_CONFIG_COUNT=1"})
		if err != nil {
			t.Fatalf("%s: %v", url, err)
		}
		args := g.acc.gitArgs()
		for _, kv := range []string{"protocol.allow=never", "protocol.https.allow=always", "protocol.ssh.allow=always",
			"credential.helper=", "http.followRedirects=false", "submodule.recurse=false", "fetch.recurseSubmodules=false", "core.hooksPath=/dev/null"} {
			if !has(args, kv) {
				t.Errorf("%s: no -c %s in %v", url, kv, args)
			}
		}
		if has(args, "protocol.file.allow=always") != c.file {
			t.Errorf("%s: file protocol allowed = %v", url, !c.file)
		}
		if got := slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "http.curloptResolve=") }); got != (c.resolve != "") ||
			(c.resolve != "" && !has(args, "http.curloptResolve="+c.resolve)) {
			t.Errorf("%s: pin %v, want %q", url, args, c.resolve)
		}
		env := g.env
		for _, k := range []string{"SSH_AUTH_SOCK", "GIT_SSH", "GIT_ALLOW_PROTOCOL", "GIT_CONFIG_PARAMETERS"} {
			if v, ok := envOf(env, k); ok {
				t.Errorf("%s: %s=%s reached git", url, k, v)
			}
		}
		if v, _ := envOf(env, "KRB5CCNAME"); v != "FILE:/dev/null" {
			t.Errorf("%s: the user's Kerberos tickets: %q", url, v)
		}
		if !has(args, "http.emptyAuth=false") {
			t.Errorf("%s: git may authenticate with Negotiate", url)
		}
		if v, _ := envOf(env, "GIT_CONFIG_GLOBAL"); v != "/dev/null" {
			t.Errorf("%s: GIT_CONFIG_GLOBAL=%q", url, v)
		}
		if v, _ := envOf(env, "GIT_CONFIG_NOSYSTEM"); v != "1" {
			t.Errorf("%s: system git config is read", url)
		}
		if v, _ := envOf(env, "HOME"); v != e.gitHome() {
			t.Errorf("%s: HOME=%q (the user's .gitconfig and .netrc)", url, v)
		}
		if v, _ := envOf(env, "GIT_CONFIG_COUNT"); v != "1" {
			t.Errorf("%s: the connection's credentials were dropped", url)
		}
		ssh, _ := envOf(env, "GIT_SSH_COMMAND")
		for _, o := range []string{"-F /dev/null", "-o IdentitiesOnly=yes", "-o IdentityAgent=none", "-o IdentityFile=none",
			"-o PubkeyAuthentication=no", "-o GSSAPIAuthentication=no", "-o BatchMode=yes"} {
			if !strings.Contains(ssh, o) {
				t.Errorf("%s: ssh without %s: %s", url, o, ssh)
			}
		}
		if strings.Contains(ssh, "id_ed25519") || strings.Contains(ssh, "HostName=") != (c.ssh != "") || (c.ssh != "" && !strings.Contains(ssh, c.ssh)) {
			t.Errorf("%s: ssh %q, want %q", url, ssh, c.ssh)
		}
	}
}

// The host git hands ssh is the host the policy checked, for every form that passes (and
// ssh is told to connect to the checked address anyway).
func TestRepoHostMatchesGit(t *testing.T) {
	stubDNS(t, map[string][]string{"github.com": {"140.82.121.3"}, "git.example.lan": {"10.0.0.3"}})
	e := policyEngine(t, RepoPolicy{PrivateHosts: []string{"git.example.lan"}})
	dir := t.TempDir()
	rec, out := filepath.Join(dir, "rec.sh"), filepath.Join(dir, "args")
	if err := os.WriteFile(rec, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > "+out+"\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, url := range []string{"ssh://git@github.com/a/b.git", "ssh://git@github.com:2222/a/b.git", "git@github.com:a/b.git",
		"github.com:a/b.git", "ssh://git@[2606:4700::1111]:22/a.git", "git@[2606:4700::1111]:a.git", "ssh://u@ser@github.com/a.git",
		"git@git.example.lan:x/y.git", "ssh://140.82.121.3/x.git"} {
		g, err := e.remoteGitFor(ctx, store.Repo{Name: "x", URL: url}, nil)
		if err != nil {
			t.Fatalf("%s: %v", url, err)
		}
		_ = os.Remove(out)
		env := append(slices.Clone(g.env), "GIT_SSH_COMMAND="+rec, "GIT_SSH_VARIANT=ssh")
		_, _ = runGit(ctx, dir, env, append(g.acc.gitArgs(), "ls-remote", "--", g.url())...)
		b, err := os.ReadFile(out)
		if err != nil {
			t.Fatalf("%s: git didn't run ssh: %v", url, err)
		}
		args := strings.Split(strings.TrimSpace(string(b)), "\n")
		host := args[len(args)-2] // [options] host command
		host = strings.Trim(host[strings.LastIndex(host, "@")+1:], "[]")
		if !strings.EqualFold(host, g.acc.host) {
			t.Errorf("%s: checked %q, git connects to %q (%v)", url, g.acc.host, host, args)
		}
	}
}

// git itself honours the allowlist: without the file protocol (a path the policy didn't
// pass), a local repository can't be read; with it, it can.
func TestRemoteGitProtocolAllowlist(t *testing.T) {
	e := newTestEngine(t)
	remote := filepath.Join(t.TempDir(), "remote.git")
	if err := seedRepo(t.TempDir(), remote, "app"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	acc := &repoAccess{url: remote}
	g := &remoteGit{acc: acc, env: e.remoteGitEnv(acc, nil)}
	if out, err := g.run(ctx, t.TempDir(), "ls-remote", "--", remote); err == nil || !strings.Contains(out, "not allowed") {
		t.Fatalf("read a local path without the file protocol: %q %v", out, err)
	}
	if out, err := g.run(ctx, t.TempDir(), "ls-remote", "--", "ext::sh -c true"); err == nil {
		t.Fatalf("ext:: transport ran: %q", out)
	}
	acc.local = true
	if out, err := g.run(ctx, t.TempDir(), "ls-remote", "--", remote); err != nil || !strings.Contains(out, "refs/heads/main") {
		t.Fatalf("allowed local path: %q %v", out, err)
	}
}

// An existing project whose repository no longer passes is flagged, not changed: project
// settings say why, its chats refuse to start with the same message, and the copy it already
// has is neither fetched nor pushed to. Allowing it again lets it start.
func TestRepoPolicyFlagsExistingProjects(t *testing.T) {
	e := newTestEngine(t)
	remote := filepath.Join(t.TempDir(), "remote.git")
	if err := seedRepo(t.TempDir(), remote, "app"); err != nil {
		t.Fatal(err)
	}
	p := &store.Project{Name: "demo", Repos: []store.Repo{{Name: "app", URL: remote}}}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	if err := e.ensureMirrors(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if probs := e.RepoProblems(ctx, p); len(probs) != 0 || e.CheckProjectRepos(ctx, p) != nil {
		t.Fatalf("an allowed repository was flagged: %v", probs)
	}
	// the folder is no longer allowed (an upgrade, or the user removed it)
	if _, err := e.SetRepoPolicy(RepoPolicy{}); err != nil {
		t.Fatal(err)
	}
	probs := e.RepoProblems(ctx, p)
	if !strings.Contains(probs["app"], RepoOutsideHint) {
		t.Fatalf("not flagged: %v", probs)
	}
	if err := e.CheckProjectRepos(ctx, p); err == nil || err.Error() != probs["app"] {
		t.Fatalf("a chat would start: %v", err)
	}
	th := &store.Thread{ProjectID: p.ID, Kind: "main", Title: "x"}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	if err := e.startContainer(context.Background(), th.ID, false); err == nil || !strings.Contains(err.Error(), RepoOutsideHint) {
		t.Fatalf("the chat's start wasn't refused: %v", err)
	}
	if err := e.ensureUpstream(ctx, p, p.Repos[0]); !outside(err) {
		t.Fatalf("the existing copy is still used: %v", err)
	}
	if err := e.fetchUpstream(ctx, p, p.Repos[0]); !outside(err) {
		t.Fatalf("fetched: %v", err)
	}
	if _, err := e.remoteGit(ctx, p.Repos[0]); !outside(err) {
		t.Fatalf("would push: %v", err)
	}
	if got, _ := e.st.Project(p.ID); len(got.Repos) != 1 || got.Repos[0].URL != remote {
		t.Fatal("the project was changed")
	}
	// http://, allowed before, is flagged with its own reason
	old := &store.Project{Name: "old", Repos: []store.Repo{{Name: "web", URL: "http://example.com/web.git"}}}
	_ = e.st.CreateProject(old)
	if msg := e.RepoProblems(ctx, old)["web"]; !strings.Contains(msg, "use https://") {
		t.Fatalf("http:// not flagged: %q", msg)
	}
	// allowed again
	allowTestRepos(t, e)
	if probs := e.RepoProblems(ctx, p); len(probs) != 0 || e.CheckProjectRepos(ctx, p) != nil || e.fetchUpstream(ctx, p, p.Repos[0]) != nil {
		t.Fatalf("still flagged once allowed: %v", probs)
	}
}

// A host that resolves to a private address is found when a chat starts; project settings
// show it from then on, until it passes again.
func TestRepoPolicyFlagsResolvedHosts(t *testing.T) {
	dns := map[string][]string{"git.example.com": {"10.0.0.7"}}
	stubDNS(t, dns)
	e := newTestEngine(t)
	p := &store.Project{Name: "demo", Repos: []store.Repo{{Name: "app", URL: "https://git.example.com/app.git"}}}
	_ = e.st.CreateProject(p)
	ctx := context.Background()
	if len(e.RepoProblems(ctx, p)) != 0 {
		t.Fatal("flagged before anything resolved it")
	}
	if err := e.CheckProjectRepos(ctx, p); !outside(err) {
		t.Fatalf("started: %v", err)
	}
	if !strings.Contains(e.RepoProblems(ctx, p)["app"], "10.0.0.7") {
		t.Fatalf("not shown: %v", e.RepoProblems(ctx, p))
	}
	dns["git.example.com"] = []string{"140.82.121.3"}
	forgetDNS()
	if err := e.CheckProjectRepos(ctx, p); err != nil || len(e.RepoProblems(ctx, p)) != 0 {
		t.Fatalf("still flagged: %v %v", err, e.RepoProblems(ctx, p))
	}
}

// Saving a project checks only new or changed repositories: one already flagged doesn't
// block every other change.
func TestCheckNewRepos(t *testing.T) {
	e := newTestEngine(t)
	ctx := context.Background()
	flagged := store.Repo{Name: "web", URL: "http://example.com/web.git"}
	if err := e.CheckNewRepos(ctx, []store.Repo{flagged}, nil); err == nil {
		t.Fatal("a new http:// repository was accepted")
	}
	if err := e.CheckNewRepos(ctx, []store.Repo{flagged, {Name: "seed"}}, []store.Repo{flagged}); err != nil {
		t.Fatalf("an unchanged repository blocked the save: %v", err)
	}
	moved := store.Repo{Name: "web", URL: "https://10.0.0.1/web.git"}
	if err := e.CheckNewRepos(ctx, []store.Repo{moved}, []store.Repo{flagged}); !outside(err) {
		t.Fatalf("a changed URL wasn't checked: %v", err)
	}
}

// The settings: folders are full, existing paths (never / or Switchboard's data); hosts are
// bare names, addresses or *.suffix.
func TestSetRepoPolicy(t *testing.T) {
	e := newTestEngine(t)
	dir := t.TempDir()
	for _, bad := range []RepoPolicy{
		{LocalFolders: []string{"code"}}, {LocalFolders: []string{"/"}}, {LocalFolders: []string{dir + "/../x"}},
		{LocalFolders: []string{filepath.Join(dir, "missing")}}, {LocalFolders: []string{e.cfg.DataDir}},
		{LocalFolders: []string{filepath.Join(e.cfg.DataDir, "projects")}},
		{PrivateHosts: []string{"https://git.example.lan"}}, {PrivateHosts: []string{"git.example.lan/x"}},
		{PrivateHosts: []string{"git example"}}, {PrivateHosts: []string{"fe80::1%eth0"}},
	} {
		if _, err := e.SetRepoPolicy(bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	got, err := e.SetRepoPolicy(RepoPolicy{LocalFolders: []string{dir + "/", " ", dir}, PrivateHosts: []string{"Git.Example.LAN.", "*.corp.example", "[fd00::9]", "10.0.0.2"}})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.LocalFolders, []string{dir}) || !slices.Equal(got.PrivateHosts, []string{"git.example.lan", "*.corp.example", "fd00::9", "10.0.0.2"}) {
		t.Fatalf("saved %+v", got)
	}
	if again := e.RepoPolicy(); !slices.Equal(again.LocalFolders, got.LocalFolders) || !slices.Equal(again.PrivateHosts, got.PrivateHosts) {
		t.Fatalf("read back %+v", again)
	}
}

// On the first start with the policy, the local folders start as the user's home only when
// existing projects use local repositories there; later starts leave them alone.
func TestInitRepoPolicy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	_ = os.MkdirAll(filepath.Join(home, "code", "app", ".git"), 0o700)
	other := t.TempDir()
	_ = os.MkdirAll(filepath.Join(other, "lib", ".git"), 0o700)

	start := func(dir string, repos ...string) RepoPolicy {
		st, err := store.Open(filepath.Join(dir, "db"))
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if len(repos) > 0 {
			p := &store.Project{Name: "p"}
			for i, u := range repos {
				p.Repos = append(p.Repos, store.Repo{Name: "r" + string(rune('a'+i)), URL: u})
			}
			if err := st.CreateProject(p); err != nil {
				t.Fatal(err)
			}
		}
		e, err := New(Config{DataDir: dir, RunDir: filepath.Join(dir, "run"), UID: os.Getuid(), GID: os.Getgid()}, st)
		if err != nil {
			t.Fatal(err)
		}
		defer e.Close() // (before the store closes)
		return e.RepoPolicy()
	}
	if got := start(t.TempDir()); len(got.LocalFolders) != 0 || got.PrivateHosts == nil {
		t.Errorf("no projects: %+v", got)
	}
	if got := start(t.TempDir(), "https://github.com/a/b.git"); len(got.LocalFolders) != 0 {
		t.Errorf("no local repositories: %+v", got)
	}
	if got := start(t.TempDir(), filepath.Join(other, "lib")); len(got.LocalFolders) != 0 {
		t.Errorf("a local repository outside home: %+v", got)
	}
	dir := t.TempDir()
	if got := start(dir, "file://"+filepath.Join(home, "code", "app"), filepath.Join(other, "lib")); !slices.Equal(got.LocalFolders, []string{home}) {
		t.Errorf("a local repository in home: %+v", got)
	}
	// a second start keeps what's saved (here: the user emptied the list)
	st, _ := store.Open(filepath.Join(dir, "db"))
	e, _ := New(Config{DataDir: dir, RunDir: filepath.Join(dir, "run"), UID: os.Getuid(), GID: os.Getgid()}, st)
	_, _ = e.SetRepoPolicy(RepoPolicy{})
	e.Close()
	st.Close()
	if got := start(dir); len(got.LocalFolders) != 0 {
		t.Errorf("the second start filled the list again: %+v", got)
	}
}
