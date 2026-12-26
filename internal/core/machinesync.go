package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Repositories with chats on machines: this control plane's copies stay the source of
// truth. Before a turn a machine fetches the project's branches it lacks (a bundle, plus the
// list of branch tips); after a turn it sends its chat's branch back. As everywhere, host git
// never runs in an agent-writable repository: branch tips are read from the ref files, and
// bundles are made and applied by git in a network-less container that sees only the
// project's repositories.

var refNameRe = lazyRegexp(`^refs/heads/[A-Za-z0-9][A-Za-z0-9._/-]{0,199}$`)

// ValidRef and ValidSHA check names and object ids that cross between machines. A ref is
// also one git takes (git check-ref-format): a name it refuses would fail every sync.
func ValidRef(ref string) bool {
	if !refNameRe.MatchString(ref) || strings.Contains(ref, "..") || strings.Contains(ref, "//") ||
		strings.Contains(ref, "/.") || strings.HasSuffix(ref, "/") || strings.HasSuffix(ref, ".") {
		return false
	}
	for c := range strings.SplitSeq(ref, "/") {
		if strings.HasSuffix(c, ".lock") {
			return false
		}
	}
	return true
}
func ValidSHA(s string) bool { return shaRe.MatchString(s) }

// bundleSlots bounds the bundles being made or applied at once (each can be large).
var bundleSlots = make(chan struct{}, 3)

// ReadRefs lists a bare repository's branches by reading its ref files, never with git (the
// repository may be agent-written). Anything odd (symlinks, special files, oversized files,
// names or ids that don't look right) is skipped. Loose refs win over packed ones.
// ReadHead is the branch a bare repository's HEAD names ("refs/heads/main"; "" when it names
// none, or a ref that isn't well formed), read as a file: git never runs in a copy agents can
// write.
func ReadHead(dir string) string {
	b, err := readSmall(filepath.Join(dir, "HEAD"), 300)
	if err != nil {
		return ""
	}
	ref, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "ref: ")
	if !ok || !strings.HasPrefix(ref, "refs/heads/") || !ValidRef(ref) {
		return ""
	}
	return ref
}

func ReadRefs(dir string) map[string]string {
	refs, _ := readRefs(dir)
	return refs
}

// readRefs is ReadRefs; whole: nothing was left out (a ref that can't be read, or too many).
func readRefs(dir string) (refs map[string]string, whole bool) {
	const max = 5000
	refs, whole = map[string]string{}, true
	b, err := readSmall(filepath.Join(dir, "packed-refs"), 64<<20)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		whole = false
	}
	for _, line := range strings.Split(string(b), "\n") {
		if sha, ref, ok := strings.Cut(strings.TrimSpace(line), " "); ok && ValidRef(ref) && ValidSHA(sha) {
			if len(refs) >= max {
				whole = false
				break
			}
			refs[ref] = sha
		}
	}
	heads := filepath.Join(dir, "refs", "heads")
	_ = filepath.WalkDir(heads, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			whole = whole && p == heads && errors.Is(err, os.ErrNotExist) // (no copy yet)
			return nil
		}
		if d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(heads, p)
		ref := "refs/heads/" + filepath.ToSlash(rel)
		if !ValidRef(ref) {
			return nil
		}
		b, err := readSmall(p, 200)
		if sha := strings.TrimSpace(string(b)); err == nil && ValidSHA(sha) && len(refs) < max {
			refs[ref] = sha
		} else {
			whole = false
		}
		return nil
	})
	return refs, whole
}

// ReadTagTips lists what a bare repository's tags point at, read from its ref files like
// ReadRefs (never with git): each tag's id and, for an annotated tag, the commit it peels to.
// Only ids are returned, so a tag's name needs no checking beyond being a tag's.
func ReadTagTips(dir string) []string {
	const max = 20000
	seen := map[string]bool{}
	var out []string
	add := func(sha string) {
		if ValidSHA(sha) && !seen[sha] && len(out) < max {
			seen[sha] = true
			out = append(out, sha)
		}
	}
	if b, err := readSmall(filepath.Join(dir, "packed-refs"), 64<<20); err == nil {
		tag := false // (a "^<id>" line peels the ref on the line before it)
		for _, line := range strings.Split(string(b), "\n") {
			line = strings.TrimSpace(line)
			if peeled, ok := strings.CutPrefix(line, "^"); ok {
				if tag {
					add(peeled)
				}
				continue
			}
			sha, ref, ok := strings.Cut(line, " ")
			tag = ok && strings.HasPrefix(ref, "refs/tags/")
			if tag {
				add(sha)
			}
		}
	}
	tags := filepath.Join(dir, "refs", "tags")
	_ = filepath.WalkDir(tags, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || len(out) >= max {
			return nil
		}
		if b, err := readSmall(p, 200); err == nil {
			add(strings.TrimSpace(string(b)))
		}
		return nil
	})
	return out
}

// readSmall reads a regular file of at most max bytes without following a symlink or
// blocking on a FIFO.
func readSmall(path string, max int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > max {
		return nil, errors.New("not a small regular file")
	}
	return io.ReadAll(io.LimitReader(f, max))
}

func (e *Engine) projectRepo(p *store.Project, name string) (store.Repo, error) {
	for _, r := range ProjectRepos(p) {
		if r.Name == name {
			return r, nil
		}
	}
	return store.Repo{}, fmt.Errorf("no repository %q in this project", name)
}

// spoolDir holds bundles in transit (on disk: they can be large).
func (e *Engine) spoolDir() string { return filepath.Join(e.cfg.DataDir, "tmp") }

// serveBundle answers a machine's fetch: the branch tips (X-Sb-Refs), the default branch
// (X-Sb-Default: the copy's HEAD, which the machine's copy takes), and a bundle of the commits it lacks. When it has every tip
// already, the body is empty and nothing runs.
func (e *Engine) serveBundle(w http.ResponseWriter, r *http.Request, p *store.Project, repo string, haves []string, upstream bool) {
	if _, err := e.projectRepo(p, repo); err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	have := map[string]bool{}
	var not []string
	for _, h := range haves {
		if ValidSHA(h) && len(not) < 5000 && !have[h] {
			have[h] = true
			not = append(not, "^"+h)
		}
	}
	dir, def := filepath.Join(e.reposDir(p.ID), repo+".git"), ""
	if upstream {
		dir = e.upstreamPath(p.ID, repo)
		if exists(dir) {
			def = defaultBranch(dir) // host-only copy: git is fine here
		}
	} else { // (agents write this one: its HEAD is read as a file)
		if !mirrorWhole(dir) { // (an empty branch list would pass for a repository with nothing in it)
			http.Error(w, "the server's shared copy of "+repo+" is missing or damaged: resync it in Project settings", http.StatusConflict)
			return
		}
		def = strings.TrimPrefix(ReadHead(dir), "refs/heads/")
	}
	refs := ReadRefs(dir)
	rj, _ := json.Marshal(refs)
	w.Header().Set("X-Sb-Refs", string(rj))
	w.Header().Set("X-Sb-Default", def)
	w.Header().Set("Content-Type", "application/octet-stream")
	behind := false
	for _, sha := range refs {
		behind = behind || !have[sha]
	}
	if !behind {
		w.WriteHeader(http.StatusOK)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	select {
	case bundleSlots <- struct{}{}:
		defer func() { <-bundleSlots }()
	case <-ctx.Done():
		return
	}
	out, err := os.MkdirTemp(e.spoolDir(), "bundle-")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer os.RemoveAll(out)
	if err := chatOwns(projectOwner(e.reposDir(p.ID)), out); err != nil { // (git writes it as the chat's user: chatuser.go)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := os.WriteFile(filepath.Join(out, "not"), []byte(strings.Join(not, "\n")+"\n"), 0o644); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if upstream {
		args := append([]string{"bundle", "create", filepath.Join(out, "x.bundle"), "--ignore-missing", "--branches"}, not...)
		if o, err := gitEnvCtx(ctx, dir, nil, args...); err != nil && !strings.Contains(o, "empty bundle") {
			http.Error(w, "couldn't bundle "+repo, http.StatusInternalServerError)
			return
		}
	} else {
		image, _, err := e.EnsureBaseImage(ctx, func(string) {})
		if err == nil {
			_, err = GitContainer(ctx, image, e.reposDir(p.ID), false, out, "/out", exportBranchesScript, repo)
		}
		if err != nil {
			http.Error(w, "couldn't read "+repo+": "+err.Error(), http.StatusInternalServerError)
			return
		}
	}
	f, err := OpenRegular(filepath.Join(out, "x.bundle"))
	if err != nil { // nothing new after all
		w.WriteHeader(http.StatusOK)
		return
	}
	defer f.Close()
	_, _ = io.Copy(w, f)
}

// OpenRegular opens a file a git container wrote into a directory handed to it (a bundle),
// only when it is a regular file: a link put there instead is never followed (the directory
// is the container's user's, and this process may be root).
func OpenRegular(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	return f, nil
}

// The container scripts. A hostile repository config can't make git run anything or reach
// anywhere: no network; no system or user config; hooks, fsmonitor, signatures, diff
// drivers, alternate-ref commands and automatic gc off; every protocol off (so a promisor
// remote can't fetch, and run its upload-pack or an ext:: command, for an object an agent
// made a branch point at); replace refs and grafts ignored, as is the commit-graph; objects
// checked, and tags never followed. Fetches (which need the file protocol) go through
// gitFetch.
//
// The protocols are off by the environment, not by config: git reads protocol.<name>.allow
// before protocol.allow, so a repository's own [protocol "file"] allow = always would win
// over -c protocol.allow=never. GIT_ALLOW_PROTOCOL, when set, is the whole list (empty:
// none), whatever any config says. GIT_NO_LAZY_FETCH (git 2.39.4 and later) also stops a
// promisor fetch before any transport is chosen.
const (
	gitSafeEnv = `GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null GIT_NO_REPLACE_OBJECTS=1 GIT_GRAFT_FILE=/nonexistent GIT_TERMINAL_PROMPT=0 ` +
		`GIT_ALLOW_PROTOCOL= GIT_NO_LAZY_FETCH=1`
	gitSafeArgs = `git -c protocol.allow=never -c core.fsmonitor=false -c core.hooksPath=/dev/null -c transfer.fsckObjects=true ` +
		`-c core.commitGraph=false -c log.showSignature=false -c gpg.program=false -c core.alternateRefsCommand= ` +
		`-c diff.external= -c core.attributesFile=/dev/null -c gc.auto=0 -c maintenance.auto=false`
	gitSafe = `env ` + gitSafeEnv + ` ` + gitSafeArgs
	// gitSafeFetch is gitSafe with only the file protocol on (for a clean repository's fetch).
	gitSafeFetch = `env ` + gitSafeEnv + ` GIT_ALLOW_PROTOCOL=file ` + gitSafeArgs + ` -c protocol.file.allow=always`
	// gitSafeFetchAny is gitSafeFetch for a source another user owns: the host-only upstream
	// copy (/up), which is this process's while git runs as the chats' user where the two
	// differ (a root install: chatuser.go). Git's upload-pack refuses a repository of another
	// user's ("dubious ownership") unless safe.directory allows it, and reads that only from
	// a system or user config file, never from -c or the environment of the fetch that
	// started it: the fetch's user config is a file with that one setting (fetchSafe, written
	// by fetch). What upload-pack would run from a repository's config it takes from those
	// files only too (uploadpack.packObjectsHook), so the source's config stays unread for
	// anything that runs.
	gitSafeFetchAny = `env ` + gitSafeEnv + ` GIT_CONFIG_GLOBAL=` + fetchSafe + ` GIT_ALLOW_PROTOCOL=file ` + gitSafeArgs + ` -c protocol.file.allow=always`
	fetchSafe       = `/tmp/fetch.gitconfig`

	// gitFetch defines fetch, run in a mirror: fetch <source> <refspec>... brings the objects
	// into the mirror's object store through a clean repository in /tmp, whose refs the
	// refspecs update, so none of the mirror's config (its remotes, promisors, url
	// rewrites) applies while the file protocol is on; fetched <ref> is the commit a ref
	// there points at. The mirror's refs are then moved with update-ref, the commit there.
	// The mirror's branch tips that it has are refs there too (refs/have/*), so a fetch
	// asks for and checks only what's new.
	gitFetch = `fetch() {
  fr=/tmp/fetch.git; rm -rf "$fr" ` + fetchSafe + `
  printf '[safe]\n\tdirectory = *\n' > ` + fetchSafe + `
  ` + gitSafe + ` init -q --bare --object-format="$(` + gitSafe + ` rev-parse --show-object-format)" "$fr" >/dev/null
  ` + gitSafe + ` for-each-ref --format='%(objectname)' refs/heads 2>/dev/null |
    GIT_DIR="$fr" GIT_OBJECT_DIRECTORY="$PWD/objects" ` + gitSafe + ` cat-file --batch-check='%(objectname) %(objecttype)' 2>/dev/null |
    awk '$2 == "commit" && $1 ~ /^[0-9a-f]+$/ { print $1 " refs/have/" NR }' > "$fr/packed-refs" || :
  GIT_DIR="$fr" GIT_OBJECT_DIRECTORY="$PWD/objects" ` + gitSafeFetchAny + ` fetch -q --no-tags --no-write-fetch-head "$@"
}
fetched() { GIT_DIR=/tmp/fetch.git GIT_OBJECT_DIRECTORY="$PWD/objects" ` + gitSafe + ` rev-parse -q --verify "$1^{commit}" 2>/dev/null || true; }
`

	// exportBranchesScript bundles a mirror's branches, minus what the machine has (/out/not).
	exportBranchesScript = `set -e
cd "/sb/repos/$1.git" 2>/dev/null || exit 0
` + gitSafe + ` bundle create /out/x.bundle --ignore-missing --branches --stdin < /out/not 2>/tmp/err || grep -q "empty bundle" /tmp/err`

	// importBranchScript applies a chat's branch sent by its machine: only that branch moves.
	importBranchScript = `set -e
repo="$1"; ref="$2"; tip="$3"
cd "/sb/repos/$repo.git"
G="` + gitSafe + `"
` + gitFetch + `
if [ -s /in/x.bundle ]; then
  $G bundle verify -q /in/x.bundle >/dev/null 2>&1 || { echo "BAD_BUNDLE" >&2; exit 3; }
  fetch /in/x.bundle "+$ref:$ref"
fi
$G cat-file -e "$tip^{commit}" 2>/dev/null || { echo "NO_COMMIT" >&2; exit 4; }
$G update-ref "$ref" "$tip"`

	// MachineImportScript is the machine's side of a sync: the bundle's commits, then each
	// branch tip listed in /in/refs ("sha ref" lines, checked by the machine), except the
	// branches in /in/skip (its running chats' own, which it owns while they run), and the
	// default branch in /in/head (checked by the machine; empty: HEAD stays). "SKIPPED <ref>":
	// a tip whose commit neither the bundle nor the copy has.
	MachineImportScript = `set -e
repo="$1"
mkdir -p /sb/repos && cd /sb/repos
[ -d "$repo.git" ] || ` + gitSafe + ` init -q --bare "$repo.git"
cd "$repo.git"
G="` + gitSafe + `"
` + gitFetch + `
if [ -s /in/x.bundle ]; then
  $G bundle verify -q /in/x.bundle >/dev/null 2>&1 || { echo "BAD_BUNDLE" >&2; exit 3; }
  fetch /in/x.bundle '+refs/heads/*:refs/sb-sync/*'
fi
while read -r sha ref; do
  grep -qxF "$ref" /in/skip && continue
  if $G cat-file -e "$sha^{commit}" 2>/dev/null; then $G update-ref "$ref" "$sha" || true; else echo "SKIPPED $ref"; fi
done < /in/refs
[ ! -s /in/head ] || $G symbolic-ref HEAD "$(cat /in/head)" || true
$G for-each-ref --format='%(refname)' refs/sb-sync | while read -r r; do $G update-ref -d "$r"; done`

	// MachineSeedScript gives a machine's copy (made if new) the commits of its upstream copy
	// (/up, read-only: the machine's own, never agent-written), through the clean repository
	// as every fetch here, and prints the upstream tips the copy now has: the control plane
	// leaves those out of the copy's bundle, so history the two copies share crosses the
	// network once.
	MachineSeedScript = `set -e
repo="$1"
mkdir -p /sb/repos && cd /sb/repos
[ -d "$repo.git" ] || ` + gitSafe + ` init -q --bare "$repo.git"
cd "$repo.git"
G="` + gitSafe + `"
` + gitFetch + `
fetch /up '+refs/heads/*:refs/up/*'
GIT_DIR=/tmp/fetch.git GIT_OBJECT_DIRECTORY="$PWD/objects" $G for-each-ref --format='%(objectname)' refs/up |
  while read -r sha; do $G cat-file -e "$sha^{commit}" 2>/dev/null && echo "$sha" || :; done`

	// MachineExportScript bundles a chat's branch for the control plane, minus the commits
	// it has (/out/not), and prints the branch tip.
	MachineExportScript = `set -e
repo="$1"; ref="$2"
cd "/sb/repos/$repo.git" 2>/dev/null || { echo "NO_BRANCH" >&2; exit 3; }
G="` + gitSafe + `"
tip=$($G rev-parse -q --verify "$ref^{commit}") || { echo "NO_BRANCH" >&2; exit 3; }
echo "$tip"
$G bundle create /out/x.bundle --ignore-missing "$ref" --stdin < /out/not 2>/tmp/err || grep -q "empty bundle" /tmp/err`
)

// importBranch takes a chat's branch from its machine: the bundle (if any new commits) is
// verified and fetched into this copy, and only the chat's own branch moves (to tip).
func (e *Engine) importBranch(ctx context.Context, t *store.Thread, repo, tip string, body io.Reader) error {
	p, err := e.st.Project(t.ProjectID)
	if err != nil {
		return err
	}
	r, err := e.projectRepo(p, repo)
	if err != nil {
		return err
	}
	ref := "refs/heads/" + t.Branch
	if !ValidSHA(tip) || !ValidRef(ref) {
		return fmt.Errorf("bad branch tip")
	}
	one := *p // (another repository's damage doesn't keep this one's work out)
	one.Repos = []store.Repo{r}
	if err := e.ensureMirrors(ctx, &one); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	select {
	case bundleSlots <- struct{}{}:
		defer func() { <-bundleSlots }()
	case <-ctx.Done():
		return ctx.Err()
	}
	in, err := os.MkdirTemp(e.spoolDir(), "import-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(in)
	if err := chatOwns(projectOwner(e.reposDir(p.ID)), in); err != nil { // (git reads it as the chat's user: chatuser.go)
		return err
	}
	f, err := os.OpenFile(filepath.Join(in, "x.bundle"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	image, _, err := e.EnsureBaseImage(ctx, func(string) {})
	if err != nil {
		return err
	}
	l := e.lock("mirror:" + p.ID + "/" + repo)
	l.Lock()
	defer l.Unlock()
	_, err = GitContainer(ctx, image, e.reposDir(p.ID), true, in, "/in:ro", importBranchScript, repo, ref, tip)
	switch {
	case err == nil:
		return nil
	case strings.Contains(err.Error(), "BAD_BUNDLE"):
		return fmt.Errorf("the machine sent a damaged bundle")
	case strings.Contains(err.Error(), "NO_COMMIT"):
		return fmt.Errorf("the branch's commit is missing")
	}
	return fmt.Errorf("couldn't take the branch: %v", err)
}

// GitContainer runs a script in a network-less container over a repositories directory
// (mounted read-write when rw), with dir mounted at mountAt. It returns stdout.
func GitContainer(ctx context.Context, image string, reposDir string, rw bool, dir, mountAt, script string, args ...string) (string, error) {
	return GitContainerMounts(ctx, image, reposDir, rw, []string{dir + ":" + mountAt}, script, args...)
}

// GitContainerMounts is GitContainer with any mounts ("host:container[:ro]").
func GitContainerMounts(ctx context.Context, image string, reposDir string, rw bool, mounts []string, script string, args ...string) (string, error) {
	mode := ":ro"
	if rw {
		mode = ""
	}
	return gitContainer(ctx, image, reposDir, append([]string{reposDir + ":/sb/repos" + mode}, mounts...), script, args...)
}

// gitContainerFor is GitContainerMounts, writable, with one repository's mirror the only one
// there: a link an agent planted in it leads to no other.
func gitContainerFor(ctx context.Context, image, reposDir, repo, mount, script string, args ...string) (string, error) {
	return gitContainer(ctx, image, reposDir, []string{filepath.Join(reposDir, repo+".git") + ":/sb/repos/" + repo + ".git", mount}, script, args...)
}

func gitContainer(ctx context.Context, image, reposDir string, mounts []string, script string, args ...string) (string, error) {
	owner, done := gitRuns(reposDir) // (as the project's chats: chatuser.go)
	defer done()
	name := "switchboard-git-" + randomHex(8)
	cmd := []string{"run", "--rm", "--name", name, "--pull=never", "--network", "none", "--user", owner.RunAs(),
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--pids-limit", "256", "--memory", "1g",
		"--label", "switchboard=1", "-e", "HOME=/tmp", "-e", "GIT_ALLOW_PROTOCOL=", "-e", "GIT_NO_LAZY_FETCH=1"}
	for _, m := range mounts {
		cmd = append(cmd, "-v", m)
	}
	cmd = append(cmd, image, "sh", "-c", script, "sh")
	// Given up, its container goes too, before the caller's locks do: killing "docker run" alone
	// would leave it writing. (Removed until the command ends: it may only be on its way.)
	run, kill := context.WithCancel(context.WithoutCancel(ctx))
	defer kill()
	ended := make(chan struct{})
	go func() {
		select {
		case <-ended:
			return
		case <-ctx.Done():
		}
		for range 60 {
			_, _ = docker(run, "rm", "-f", name)
			select {
			case <-ended:
				return
			case <-time.After(500 * time.Millisecond):
			}
		}
		kill() // (Docker doesn't answer)
	}()
	out, err := docker(run, append(cmd, args...)...)
	close(ended)
	if err != nil && ctx.Err() != nil {
		return out, context.Cause(ctx)
	}
	return out, err
}
