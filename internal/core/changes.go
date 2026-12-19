package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// RepoChanges is what a chat committed on its branch in one repository, compared with the
// point where the branch left the repository's default branch.
type RepoChanges struct {
	Repo      string       `json:"repo"`
	Branch    string       `json:"branch"`
	Head      string       `json:"head"` // the branch's tip commit (what review comments anchor to)
	Base      string       `json:"base"` // the default branch it is compared with
	Commits   []string     `json:"commits"`
	Files     []FileChange `json:"files"`
	Truncated bool         `json:"truncated"`
	Error     string       `json:"error,omitempty"` // e.g. nothing committed yet
	// How lines moved from each review comment's commit to Head: commit -> path -> the
	// changed ranges (git diff -U0 commit Head). A commit missing here couldn't be mapped.
	lineMaps map[string]map[string][]lineHunk
}

type FileChange struct {
	Path    string `json:"path"`
	Added   int    `json:"added"`   // -1 for binary files
	Removed int    `json:"removed"` // -1 for binary files
	Patch   string `json:"patch"`   // this file's part of the diff, from its first hunk
}

const maxPatch = 512 << 10

// changesTmp is the check container's /tmp: the view repository holds the objects fetched
// into it (only the chat's new ones when there's an upstream copy; all of a local-only
// repository's otherwise: a 90 MB pack, 4,000 commits, reads in about 2 s; 0.3 s with an upstream copy).
const changesTmp = "1g"

// notPlainBranch: a branch whose ref is a symbolic ref, a link or a reftable's (plainRef).
const notPlainBranch = "This branch isn't a plain commit; Switchboard won't show or push it."

// Changes reads a chat's branch in every repository of its project. Like the push export,
// git runs in a throwaway container with no network that sees the project's repositories
// read-only, so nothing an agent did to the mirror reaches host git. The output is only
// ever shown as text.
func (e *Engine) Changes(ctx context.Context, threadID string) (out []RepoChanges, err error) {
	t, err := e.st.Thread(threadID)
	if err != nil {
		return nil, err
	}
	p, err := e.st.Project(t.ProjectID)
	if err != nil {
		return nil, err
	}
	if t.Branch == "" || !branchNameRe.MatchString(t.Branch) || strings.Contains(t.Branch, "..") || leanChat(t) {
		return []RepoChanges{}, nil // the chat hasn't started a container yet, or has no checkout
	}
	image, _, err := e.EnsureBaseImage(ctx, func(string) {})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	out = []RepoChanges{}
	if strings.Contains(e.projectDir(p.ID), ":") { // (docker run -v can't name it)
		return nil, fmt.Errorf("the changes can't be read: Switchboard's data directory %s has a ':' in its path, which Docker can't mount", e.cfg.DataDir)
	}
	only, _ := runRepos(t, p) // (a chat limited to some repositories has none in the others)
	comments, _ := e.st.ReviewComments(t.ID)
	key := e.changesKey(t, p, only, comments)
	if out, ok := e.changesMemo.get(t.ID, key, e.now()); ok {
		return out, nil
	}
	defer func() {
		if err == nil { // (keyed as things stand after it: reanchorReviews moved the comments to the tip)
			comments, _ := e.st.ReviewComments(t.ID)
			e.changesMemo.put(t.ID, e.changesKey(t, p, only, comments), out, e.now())
		}
	}()
	for _, r := range ProjectRepos(p) {
		if only != nil && !only[r.Name] {
			continue
		}
		// The base is the default branch's commit in the host-only upstream copy, so an
		// agent moving the mirror's branches can't hide its changes. Without an upstream,
		// the mirror's default branch is all there is.
		base, baseSHA := r.Branch, ""
		if r.URL != "" {
			up := e.upstreamPath(p.ID, r.Name)
			if base == "" {
				base = defaultBranch(up)
			}
			if base != "" {
				baseSHA, _ = git(up, "rev-parse", "-q", "--verify", "refs/heads/"+base+"^{commit}")
			}
		}
		if base != "" && (!branchNameRe.MatchString(base) || strings.Contains(base, "..")) {
			base = ""
		}
		if !shaRe.MatchString(baseSHA) {
			baseSHA = ""
		}
		rc := RepoChanges{Repo: r.Name, Branch: t.Branch, Base: base, Commits: []string{}, Files: []FileChange{}}
		mirror := e.mirrorPath(p.ID, r.Name)
		want, err := dirID(mirror)
		if errors.Is(err, fs.ErrNotExist) {
			rc.Error = "Nothing committed yet."
			out = append(out, rc)
			continue
		} else if err != nil { // (a link an agent left in its place: never followed)
			rc.Error = "Couldn't read the changes."
			out = append(out, rc)
			continue
		}
		// Only this repository's mirror is mounted, read-only, and only its upstream copy: a
		// mirror's alternates or commondir can't lead to another repository's. No container
		// can change the mirror's directory entry (none mounts the mirrors' parent
		// read-write), and the container says which directory it got (MOUNT dev:ino), which
		// must be the one looked at here. The separator, a line an agent can't put into a
		// commit or file, comes on stdin: nothing in the container can read it from the
		// command line.
		args := []string{"--user", projectOwner(e.reposDir(p.ID)).RunAs(), "--read-only",
			"--memory", "2g", "--tmpfs", "/tmp:rw,size=" + changesTmp + ",mode=1777", // (/tmp counts as memory)
			"-v", mirror + ":/sb/repos/" + r.Name + ".git:ro"}
		if up := e.upstreamPath(p.ID, r.Name); r.URL != "" && exists(up) {
			args = append(args, "-v", up+":/sb/up/"+r.Name+".git:ro")
		}
		b := make([]byte, 16)
		_, _ = rand.Read(b)
		sep := "SB-" + hex.EncodeToString(b)
		res, err := checkContainer(ctx, 120*time.Second, "sb-check-"+hex.EncodeToString(b[:8]), sep+"\n", 64<<20,
			append(args, image, "sh", "-c", changesScript, "sh", r.Name, "refs/heads/"+t.Branch, base, baseSHA, strconv.Itoa(maxPatch),
				strings.Join(reviewCommits(comments, r.Name), " "))...)
		if err != nil {
			switch {
			case strings.Contains(err.Error(), "NOT_PLAIN"):
				rc.Error = notPlainBranch
			case strings.Contains(err.Error(), "NO_BRANCH"):
				rc.Error = "Nothing committed yet."
			default:
				rc.Error = "Couldn't read the changes."
				log.Printf("changes of %s in %s: %v", t.ID, r.Name, err)
			}
			out = append(out, rc)
			continue
		}
		if first, _, _ := strings.Cut(res, "\n"); first != "MOUNT "+want {
			rc.Error = "Couldn't read the changes."
			log.Printf("changes of %s in %s: the container got another directory than the mirror (%q)", t.ID, r.Name, first)
			out = append(out, rc)
			continue
		}
		parseChanges(res, sep, &rc)
		out = append(out, rc)
	}
	e.reanchorReviews(t.ID, out) // review comments follow their code to the new tip
	return out, nil
}

// The script reads the separator from stdin, then prints four sections (the tip, commits,
// numstat, patch), each after a line holding it, then one per review comment commit ($6,
// checked shas): how its lines moved to the tip ("map <sha>" and git diff -U0), or "nomap
// <sha>". Renames show as a deletion and an addition, so every file has one path.
//
// The mirror is agent-written, config, refs and objects alike, so git never runs in it, and
// nothing shown is read from its object files unchecked (git doesn't re-hash a stored object
// when it reads it: one file holding another's bytes would change the diff). The branch, the
// default branch and HEAD are read from the mirror's files, as commit ids (plainRef). A clean
// repository in /tmp borrows the mirror's objects and has refs at those ids; a second one,
// the view, fetches them from it, and a fetch hashes every object it receives (and checks it:
// fsckObjects), so the view holds only objects that are what their ids say. When there's a
// host-only upstream copy (/sb/up, read-only), the view borrows its objects and has the
// default branch's commit from there: only the chat's new objects are fetched, and the base
// side of the diff is upstream's own. Nothing the mirror's config, attributes, hooks,
// promisor remotes, replace refs or grafts say applies, so no program it names runs
// (gpg.program for a signed commit, a diff driver, a filter, an upload-pack) and no change is
// hidden. The protocols are off (by the environment) but for the one fetch, from the clean
// repository.
const changesScript = `set -e
IFS= read -r sep
repo="$1"; ref="$2"; def="$3"; basesha="$4"; max="$5"; maps="$6"
export ` + gitSafeEnv + ` GIT_OPTIONAL_LOCKS=0 GIT_ATTR_NOSYSTEM=1
m="/sb/repos/$repo.git"
[ ! -L "$m" ] || { echo LINKED >&2; exit 3; }
[ -d "$m/objects" ] && [ ! -L "$m/objects" ] || { echo NO_BRANCH >&2; exit 3; }
echo "MOUNT $(stat -c %d:%i "$m")"
` + plainRef + `
tip=$(plain "$m" "$ref")
case "$tip" in NOT_PLAIN) echo NOT_PLAIN >&2; exit 3 ;; "") echo NO_BRANCH >&2; exit 3 ;; esac
fmt=sha1; [ ${#tip} -eq 64 ] && fmt=sha256
G="` + gitSafeArgs + ` -c core.quotePath=false"
# the source: a clean repository with the mirror's objects, and refs at the ids read above
s=/tmp/src.git
$G init -q --bare --object-format=$fmt "$s" >/dev/null
echo "$m/objects" > "$s/objects/info/alternates"
for kv in core.commitGraph=false core.multiPackIndex=false pack.useBitmaps=false pack.useSparse=false uploadpack.allowFilter=false; do
  $G config -f "$s/config" "${kv%%=*}" "${kv#*=}"
done
S="$G --git-dir=$s"
[ "$($S cat-file -t "$tip" 2>/dev/null)" = commit ] || { echo NO_BRANCH >&2; exit 3; }
$S update-ref refs/x/tip "$tip"
up=""
if [ -d "/sb/up/$repo.git/objects" ] && [ ! -L "/sb/up/$repo.git" ]; then up="/sb/up/$repo.git/objects"; fi
# the view: only objects a fetch hashed, and the upstream copy's
v=/tmp/view.git
$G init -q --bare --object-format=$fmt "$v" >/dev/null
V="$G --git-dir=$v"
other=""
if [ -n "$up" ] && hex "$basesha"; then
  echo "$up" > "$v/objects/info/alternates"
  if $V update-ref refs/have/base "$basesha" 2>/dev/null; then other="$basesha"; fi
fi
if [ -z "$other" ]; then
  if [ -z "$def" ] && [ -f "$m/HEAD" ] && [ ! -L "$m/HEAD" ]; then
    IFS= read -r h < "$m/HEAD" || :
    case "$h" in "ref: refs/heads/"*) def=${h#ref: refs/heads/} ;; esac
  fi
  case "$def" in *..*|*[!A-Za-z0-9._/-]*) def="" ;; esac
  o=""; [ -z "$def" ] || o=$(plain "$m" "refs/heads/$def")
  if hex "$o" && [ "$($S cat-file -t "$o" 2>/dev/null)" = commit ]; then $S update-ref refs/x/other "$o"; other="$o"; fi
fi
n=0
for c in $maps; do
  if hex "$c" && [ "$($S cat-file -t "$c" 2>/dev/null)" = commit ]; then n=$((n+1)); $S update-ref "refs/x/m$n" "$c"; fi
done
GIT_DIR="$v" ` + gitSafeFetch + ` -c fetch.fsckObjects=true -c core.alternateRefsCommand=true \
  fetch -q --no-tags --no-write-fetch-head "$s" '+refs/x/*:refs/x/*' 2>/tmp/err || { head -c 2000 /tmp/err >&2; echo BAD_OBJECTS >&2; exit 4; }
[ "$($V rev-parse -q --verify refs/x/tip)" = "$tip" ] || { echo BAD_OBJECTS >&2; exit 4; }
base=""
[ -n "$other" ] && base=$($V merge-base "$tip" "$other" 2>/dev/null || true)
[ -n "$base" ] || base=$($V hash-object -t tree /dev/null)
D="$V diff --no-ext-diff --no-textconv --no-renames"
echo "$sep"
echo "$tip"
echo "$sep"
{ $V log --format='%h %s' -n 50 "$base..$tip" 2>/dev/null || $V log --format='%h %s' -n 50 "$tip"; } | cut -c1-200
echo "$sep"
$D --numstat "$base" "$tip" | head -n 2000
echo "$sep"
$D --no-color "$base" "$tip" | head -c "$max"
echo
for c in $maps; do
  echo "$sep"
  if hex "$c" && [ "$($V cat-file -t "$c" 2>/dev/null)" = commit ]; then
    echo "map $c"
    $D -U0 --no-color "$c" "$tip" | head -c "$max" || true
    echo
  else
    echo "nomap $c"
  fi
done
echo "$sep"`

// plainRef defines hex <value> (a commit id's form) and plain <repo> <ref>: the commit id
// <ref> holds in <repo>'s files, read without git (a loose ref, else packed-refs, as git
// reads them); "" when there's no such ref, and NOT_PLAIN when it isn't a plain id: a
// symbolic ref, a link anywhere on its path, something other than a file, or a repository
// whose refs git keeps in a reftable. Changes shows, and the stage export takes, only a plain
// one, so what's shown is what's pushed.
const plainRef = `hex() { case "$1" in ""|*[!0-9a-f]*) return 1 ;; esac; [ ${#1} -eq 40 ] || [ ${#1} -eq 64 ]; }
plain() {
  d=$1; p=""; v=""
  for c in $(printf %s "$2" | tr / ' '); do
    p="${p:+$p/}$c"
    if [ -L "$d/$p" ]; then echo NOT_PLAIN; return 0; fi
  done
  if [ -e "$d/$2" ]; then
    if [ -f "$d/$2" ]; then IFS= read -r v < "$d/$2" || :; fi
    if hex "$v"; then echo "$v"; else echo NOT_PLAIN; fi
  elif [ -e "$d/reftable" ] || [ -L "$d/reftable" ]; then echo NOT_PLAIN
  elif [ -f "$d/packed-refs" ] && [ ! -L "$d/packed-refs" ]; then
    v=$(awk -v r="$2" '$2 == r && $1 !~ /^[#^]/ { print $1; exit }' "$d/packed-refs")
    if hex "$v"; then echo "$v"; fi
  fi
  return 0
}`

// parseChanges reads the script's sections; the separator only counts as a whole line.
func parseChanges(out, sep string, rc *RepoChanges) {
	lines := strings.Split(out, "\n")
	var sections [][]string
	for _, l := range lines {
		if l == sep {
			sections = append(sections, nil)
		} else if len(sections) > 0 {
			sections[len(sections)-1] = append(sections[len(sections)-1], l)
		}
	}
	if len(sections) < 5 { // four sections, the line maps and the end marker
		rc.Error = "Couldn't read the changes."
		return
	}
	for _, m := range sections[4 : len(sections)-1] {
		if len(m) > 0 && strings.HasPrefix(m[0], "map ") && shaRe.MatchString(m[0][4:]) {
			if rc.lineMaps == nil {
				rc.lineMaps = map[string]map[string][]lineHunk{}
			}
			rc.lineMaps[m[0][4:]] = parseLineMap(m[1:])
		}
	}
	if len(sections[0]) > 0 && shaRe.MatchString(sections[0][0]) {
		rc.Head = sections[0][0]
	}
	sections = sections[1:]
	for _, l := range sections[0] {
		if l != "" {
			rc.Commits = append(rc.Commits, l)
		}
	}
	for _, l := range sections[1] {
		f := strings.SplitN(l, "\t", 3)
		if len(f) != 3 {
			continue
		}
		a, errA := strconv.Atoi(f[0])
		d, errD := strconv.Atoi(f[1])
		if errA != nil || errD != nil { // "-" for binary files
			a, d = -1, -1
		}
		rc.Files = append(rc.Files, FileChange{Path: f[2], Added: a, Removed: d})
	}
	// Each patch section goes to the file its header names, not by position: a type change
	// (a file becoming a link or a submodule) is one numstat line but two sections, which
	// would shift every later file's patch onto the wrong file and drop the last one's.
	patch := strings.Join(sections[2], "\n")
	rc.Truncated = len(patch) >= maxPatch
	bodies := map[string]string{}
	for _, p := range strings.Split("\n"+patch, "\ndiff --git ")[1:] {
		hdr, rest, _ := strings.Cut(p, "\n")
		path, ok := patchPath(hdr)
		if !ok {
			continue
		}
		body := ""
		if at := strings.Index("\n"+rest, "\n@@"); at >= 0 {
			body = rest[at:]
		} // (else binary, or a mode change only)
		if body = strings.TrimRight(body, "\n"); body != "" {
			if bodies[path] != "" {
				body = bodies[path] + "\n" + body
			}
			bodies[path] = body
		}
	}
	for i := range rc.Files {
		rc.Files[i].Patch = strings.ToValidUTF8(bodies[rc.Files[i].Path], "\uFFFD")
	}
}

// patchPath is the path a "diff --git" header names, spelled as numstat spells it (quoted,
// "x\ty", when git quotes it). Without renames both sides name the same path.
func patchPath(hdr string) (string, bool) {
	if strings.HasPrefix(hdr, `"a/`) { // "a/x" "b/x"
		half := (len(hdr) - 1) / 2
		if len(hdr)%2 == 1 && hdr[half] == ' ' && hdr[:half] == `"a/`+hdr[half+4:] && strings.HasPrefix(hdr[half+1:], `"b/`) {
			return `"` + hdr[3:half], true
		}
		return "", false
	}
	if strings.HasPrefix(hdr, "a/") { // a/x b/x
		n := (len(hdr) - 5) / 2
		if len(hdr) >= 5 && len(hdr)%2 == 1 && hdr[2+n:5+n] == " b/" && hdr[2:2+n] == hdr[5+n:] {
			return hdr[2 : 2+n], true
		}
	}
	return "", false
}

// dirID is a directory's "device:inode" as a container sees it (dockerDev), Lstat'd: a link is
// an error, never followed.
func dirID(path string) (string, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.IsDir() || !ok {
		return "", fmt.Errorf("%s isn't a directory", path)
	}
	return fmt.Sprintf("%d:%d", dockerDev(uint64(st.Dev)), st.Ino), nil
}

// changesMemo: each chat's last answer of Changes, while what it was read from is unchanged
// (changesKey). The apps read a chat's changes when it's opened and when its turn ends, and
// each read starts a container per repository: opening a chat again, or a second app, costs
// nothing then. An answer is kept at most changesMemoFor (an agent's mirror can move in the
// middle of a turn; its turn's end publishes, which changes the key).
type changesMemo struct {
	mu  sync.Mutex
	gen map[string]uint64 // chat → its publishes (published)
	m   map[string]changesAnswer
}

type changesAnswer struct {
	key string
	at  time.Time
	out []RepoChanges
}

const changesMemoFor = 10 * time.Minute

func (c *changesMemo) get(id, key string, now time.Time) ([]RepoChanges, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	a, ok := c.m[id]
	if !ok || a.key != key || now.Sub(a.at) > changesMemoFor {
		return nil, false
	}
	return a.out, true
}

func (c *changesMemo) put(id, key string, out []RepoChanges, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]changesAnswer{}
	}
	for k, a := range c.m { // (bounded: old answers go)
		if now.Sub(a.at) > changesMemoFor {
			delete(c.m, k)
		}
	}
	c.m[id] = changesAnswer{key: key, at: now, out: out}
}

// published: the chat's branch moved (its runner published): its answer is old.
func (c *changesMemo) published(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen == nil {
		c.gen = map[string]uint64{}
	}
	c.gen[id]++
	delete(c.m, id)
}

func (c *changesMemo) forget(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.m, id)
	delete(c.gen, id)
}

// changesKey: what a chat's changes are read from, as far as the host can tell without
// running git in the agent-written mirror: its publishes, its branch, each repository's base
// (the host-only upstream copy's default branch commit), the mirror's directory, and the
// commits its review comments are anchored at.
func (e *Engine) changesKey(t *store.Thread, p *store.Project, only map[string]bool, comments []store.ReviewComment) string {
	e.changesMemo.mu.Lock()
	gen := e.changesMemo.gen[t.ID]
	e.changesMemo.mu.Unlock()
	var b strings.Builder
	fmt.Fprintf(&b, "%d|%s", gen, t.Branch)
	for _, r := range ProjectRepos(p) {
		if only != nil && !only[r.Name] {
			continue
		}
		baseSHA := ""
		if r.URL != "" {
			up := e.upstreamPath(p.ID, r.Name)
			base := r.Branch
			if base == "" {
				base = defaultBranch(up)
			}
			if base != "" {
				baseSHA, _ = git(up, "rev-parse", "-q", "--verify", "refs/heads/"+base+"^{commit}")
			}
		}
		mirror := e.mirrorPath(p.ID, r.Name)
		id, _ := dirID(mirror)
		fmt.Fprintf(&b, "|%s:%s:%s:%s", r.Name, baseSHA, id, strings.Join(reviewCommits(comments, r.Name), ","))
		// A push to the mirror (the runner's publish, or an agent's own mid-turn) replaces the
		// branch's ref file or packed-refs. Only their metadata is read (lstat: no link is
		// followed, nothing in them is read): a hint that the answer is old, never content.
		for _, f := range []string{filepath.Join(mirror, "refs", "heads", filepath.FromSlash(t.Branch)), filepath.Join(mirror, "packed-refs")} {
			if fi, err := os.Lstat(f); err == nil {
				fmt.Fprintf(&b, ":%d.%d", fi.ModTime().UnixNano(), fi.Size())
				if st, ok := fi.Sys().(*syscall.Stat_t); ok {
					fmt.Fprintf(&b, ".%d", st.Ino)
				}
			}
		}
	}
	return b.String()
}
