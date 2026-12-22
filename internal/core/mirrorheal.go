package core

// The mirrors chats clone from, checked before a chat starts and repaired when they're
// damaged. Everything here that runs git in a mirror does so in a throwaway container with no
// network (GitContainer); the host only reads its files' names, sizes and refs.
//
// A repair works in place: running chats have the mirror's directory mounted, and one put in
// its place would leave them publishing into the old one. What the host's own upstream copy
// has comes back as a pack, through a clean repository that borrows the mirror's objects;
// sb/main and the chats' branches go back to their recorded tips. A mirror is made anew only
// when it's gone or beyond repair, and never when that would lose recorded work.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// mirrorChecks is shared by both scripts: look prints what's wrong with the repository in the
// current directory (nothing: it's sound); deep also reads every object.
const mirrorChecks = `
look() {
  if [ -L HEAD ] || ! [ -f HEAD ] || ! [ -d objects ] || ! [ -d refs ]; then echo "its HEAD, objects or refs are missing"; return; fi
  $G rev-parse --git-dir >/dev/null 2>/tmp/e || { echo "git can't open it: $(tail -n 1 /tmp/e)"; return; }
  $G for-each-ref --format='%(objectname) %(refname)' >/tmp/refs 2>/tmp/e || { echo "its branches can't be read: $(tail -n 1 /tmp/e)"; return; }
  if [ -s /tmp/e ]; then echo "a branch can't be read: $(tail -n 1 /tmp/e)"; return; fi
  if ! [ -s /tmp/refs ]; then
    [ -z "$(find objects -type f -name '*.pack' | head -n 1)" ] || echo "it has commits but no branches"
    return
  fi
  cut -d' ' -f1 /tmp/refs | sort -u | $G cat-file --batch-check='%(objectname) %(objecttype)' >/tmp/tips 2>/tmp/e || { echo "its commits can't be read: $(tail -n 1 /tmp/e)"; return; }
  miss=$(grep -m 1 ' missing$' /tmp/tips | cut -d' ' -f1)
  if [ -n "$miss" ]; then echo "the commit of $(grep -m 1 "^$miss" /tmp/refs | cut -d' ' -f2) is missing"; return; fi
  # (only chats' branches: a repository that had no commits when they started)
  if $G rev-parse -q --verify 'HEAD^{commit}' >/dev/null 2>&1; then
    $G ls-tree -r HEAD >/dev/null 2>/tmp/e || { echo "its files can't be read: $(tail -n 1 /tmp/e)"; return; }
  elif cut -d' ' -f2 /tmp/refs | grep '^refs/heads/' | grep -qv '^refs/heads/sb/'; then echo "its HEAD names a branch it doesn't have"; return
  fi
  for i in objects/pack/*.idx; do
    [ -e "$i" ] || continue
    [ -s "$i" ] && [ -s "${i%.idx}.pack" ] || { echo "a pack of its objects is incomplete"; return; }
  done
}
deep() {
  bad=$(look); [ -z "$bad" ] || { echo "$bad"; return; }
  [ -s /tmp/refs ] || return 0
  $G rev-list --objects --all --quiet >/dev/null 2>/tmp/e || { echo "objects are missing: $(tail -n 1 /tmp/e)"; return; }
  $G fsck --full --no-dangling --no-reflogs --no-progress >/tmp/o 2>&1 || :
  if damaged /tmp/o | grep -q .; then echo "objects are damaged: $(grep -m 1 -E 'corrupt|mismatch|unable|packfile|inflate' /tmp/o)"; fi
}
# damaged: the object files fsck's output names, and the packs that don't verify
damaged() {
  grep -oE 'objects/[0-9a-f]{2}/[0-9a-f]{38,62}' "$1" | sort -u
  for p in objects/pack/*.pack; do
    [ -e "$p" ] || continue
    rc=0; $G -c pack.threads=1 -c core.bigFileThreshold=50m index-pack --verify "$p" >/dev/null 2>/tmp/v || rc=$?
    # (killed or out of memory: that says nothing about the pack)
    [ $rc -eq 0 ] || [ $rc -gt 128 ] || grep -qi 'memory' /tmp/v || echo "$p"
  done
}
`

// mirrorCheckScript: "BAD <repo> <what>" for each repository that isn't sound, then DONE.
const mirrorCheckScript = `mode="$1"; shift
G="` + gitSafe + `"
` + mirrorChecks + `
for repo in "$@"; do
  cd "/sb/repos/$repo.git" 2>/dev/null || { echo "BAD $repo it can't be opened"; continue; }
  bad=$($mode); [ -z "$bad" ] || echo "BAD $repo $(printf %s "$bad" | tr '\n' ' ')"
done
echo DONE`

// mirrorRepairScript repairs one mirror in place: <repo> <upstream's default branch or "">
// {<ref> <recorded tip>}. /up is the upstream copy (an empty directory when there's none).
// "LOST <ref> <sha>": a recorded tip, or a published branch, whose commits are gone; then
// "SOUND", or "BAD <what>". What it takes out of use is kept in the mirror's sb-damaged.
const mirrorRepairScript = `set -e
repo="$1"; def="$2"; shift 2
cd "/sb/repos/$repo.git"
G="` + gitSafe + `"
` + gitFetch + mirrorChecks + `
ls sb-damaged 2>/dev/null | sort -n | head -n -2 | while read -r old; do rm -rf "sb-damaged/$old"; done
keep="sb-damaged/$(date +%s)"
aside() { mkdir -p "$keep"; mv -f "$1" "$keep/$(printf %s "$1" | tr / _)"; }
printf '[safe]\n\tdirectory = *\n' > ` + fetchSafe + `
U="env GIT_DIR=/up ` + gitSafeEnv + ` GIT_CONFIG_GLOBAL=` + fetchSafe + ` ` + gitSafeArgs + `"
up=""; [ ! -f /up/HEAD ] || up=1
fmt=sha1
if [ -n "$up" ]; then fmt=$($U rev-parse --show-object-format); else fmt=$($G rev-parse --show-object-format 2>/dev/null || echo sha1); fi
# files git needs to open it at all; its config and hooks are an agent's to write, so both start afresh
find . -name '*.lock' -type f -mmin +10 -delete 2>/dev/null || :
[ ! -L objects ] && [ ! -L refs ] || { echo "BAD its objects or refs are a link"; exit 0; }
mkdir -p objects/pack objects/info refs/heads refs/tags
rm -rf hooks objects/info/alternates
if [ "$fmt" = sha256 ]; then printf '[core]\n\trepositoryformatversion = 1\n\tbare = true\n[extensions]\n\tobjectformat = sha256\n'
else printf '[core]\n\trepositoryformatversion = 0\n\tbare = true\n'; fi > /tmp/config
[ -f config ] && [ ! -L config ] || rm -rf config
cp /tmp/config config.sb-new; mv -f config.sb-new config
case "$(head -c 300 HEAD 2>/dev/null)" in "ref: refs/heads/"*) [ ! -L HEAD ] || bad=1 ;; *) bad=1 ;; esac
if [ -n "$bad" ]; then rm -rf HEAD; echo "ref: refs/heads/${def:-main}" > HEAD; fi
if [ -f packed-refs ] && ! $G for-each-ref >/dev/null 2>&1; then
  cp packed-refs /tmp/packed; aside packed-refs
  grep -E '^([0-9a-f]{40}|[0-9a-f]{64}) refs/[^ ]+$' /tmp/packed > packed-refs || :
fi
: > /tmp/good
# whole <sha>: everything it needs is here (what one before it needed isn't walked again)
whole() {
  [ -n "$1" ] || return 1
  { echo "$1"; sed 's/^/^/' /tmp/good; } | $G rev-list --objects --quiet --stdin >/dev/null 2>&1 || return 1
  echo "$1" >> /tmp/good
}
# damaged objects go out of the way (git takes an object from a bad file before a good one)
$G fsck --full --no-dangling --no-reflogs --no-progress >/tmp/o 2>&1 || :
find objects -type f -path 'objects/??/*' -size 0 > /tmp/bad
damaged /tmp/o >> /tmp/bad
for i in objects/pack/*.idx; do [ -e "$i" ] && [ ! -e "${i%.idx}.pack" ] && echo "$i" >> /tmp/bad || :; done
sort -u /tmp/bad | while read -r f; do
  [ -e "$f" ] || continue
  aside "$f"
  case "$f" in *.pack) for x in idx rev bitmap; do [ ! -e "${f%.pack}.$x" ] || aside "${f%.pack}.$x"; done ;; esac
done
rm -f objects/info/commit-graph objects/pack/multi-pack-index*
rm -rf objects/info/commit-graphs
# upstream's objects, whole: a fetch would leave out what the mirror's branches claim to have
clean() { GIT_DIR=/tmp/clean.git GIT_OBJECT_DIRECTORY="$PWD/objects" $G "$@"; }
$G init -q --bare --object-format="$fmt" /tmp/clean.git
need=""
if [ -n "$up" ]; then
  $U for-each-ref --format='%(objectname)' | sort -u > /tmp/uptips
  while read -r sha; do whole "$sha" || { need=1; break; }; done < /tmp/uptips
fi
if [ -n "$need" ]; then
  mkfifo /tmp/pipe
  $U pack-objects --all --stdout -q </dev/null >/tmp/pipe & packer=$!
  clean index-pack --stdin </tmp/pipe >/dev/null
  wait $packer
fi
for p in "$keep"/*.pack; do [ ! -e "$p" ] || clean unpack-objects -r -q < "$p" >/dev/null 2>&1 || :; done
put() { $G update-ref "$1" "$2" 2>/dev/null || { [ ! -f "$1" ] || aside "$1"; $G update-ref "$1" "$2"; }; }
# recorded tips; a chat's branch may be ahead of its own
while [ $# -ge 2 ]; do
  ref="$1"; want="$2"; shift 2
  cur=$($G rev-parse -q --verify "$ref^{commit}" 2>/dev/null) || cur=""
  if [ "$cur" = "$want" ] || { [ "$ref" != refs/heads/sb/main ] && whole "$cur" && $G merge-base --is-ancestor "$want" "$cur" 2>/dev/null; }; then whole "$cur" && continue; fi
  if whole "$want"; then put "$ref" "$want"; else echo "LOST $ref $want"; fi
done
# the other branches: upstream's follow it, agents' stay
find refs/heads -type f | while read -r f; do
  grep -qE '^([0-9a-f]{40}|[0-9a-f]{64})$' "$f" || case "$f" in refs/heads/sb/*) echo "LOST $f -" ;; *) aside "$f" ;; esac
done
$G for-each-ref --format='%(objectname) %(refname)' 2>/dev/null > /tmp/all || :
while read -r sha ref; do
  whole "$sha" && continue
  case "$ref" in refs/heads/sb/*) echo "LOST $ref $sha" ;; *)
    new=""; [ -z "$up" ] || new=$($U rev-parse -q --verify "$ref") || new=""
    if whole "$new"; then put "$ref" "$new"; else $G update-ref -d "$ref"; fi ;;
  esac
done < /tmp/all
# HEAD: the branch it names, else upstream's default, else the project's base
head=$($G symbolic-ref HEAD 2>/dev/null) || head=""
if ! $G rev-parse -q --verify 'HEAD^{commit}' >/dev/null 2>&1; then
  for b in "${head#refs/heads/}" "$def" main master; do
    [ -n "$b" ] || continue
    if ! $G rev-parse -q --verify "refs/heads/$b^{commit}" >/dev/null 2>&1 && [ -n "$up" ]; then
      new=$($U rev-parse -q --verify "refs/heads/$b") || new=""
      if whole "$new"; then put "refs/heads/$b" "$new"; fi
    fi
    if $G rev-parse -q --verify "refs/heads/$b^{commit}" >/dev/null 2>&1; then $G symbolic-ref HEAD "refs/heads/$b"; break; fi
  done
fi
bad=$(deep); if [ -n "$bad" ]; then echo "BAD $(printf %s "$bad" | tr '\n' ' ')"; else echo SOUND; fi`

// mirrorDropScript removes branches whose commits are gone: <repo> <ref>...
const mirrorDropScript = `repo="$1"; shift
cd "/sb/repos/$repo.git" || exit 1
for ref in "$@"; do ` + gitSafe + ` update-ref -d "$ref" 2>/dev/null || :; rm -f "$ref"; done`

// DropMirrorRefs removes branches from a machine's mirror, for its next sync to bring back.
func DropMirrorRefs(ctx context.Context, image, reposDir, repo string, refs []string) error {
	empty, done, err := emptyDir()
	if err != nil {
		return err
	}
	defer done()
	_, err = GitContainer(ctx, image, reposDir, true, empty, "/in:ro", mirrorDropScript, append([]string{repo}, refs...)...)
	return err
}

// errMirrorUnchecked: the check itself couldn't run, which says nothing about the mirrors.
var errMirrorUnchecked = errors.New("the check didn't run")

// CheckMirrors looks at repositories' mirrors in reposDir (deep: every object is read) and
// says what's wrong with each that isn't sound.
func CheckMirrors(ctx context.Context, image, reposDir string, deep bool, repos []string) (map[string]string, error) {
	mode := "look"
	if deep {
		mode = "deep"
	}
	empty, done, err := emptyDir()
	if err != nil {
		return nil, err
	}
	defer done()
	out, err := GitContainer(ctx, image, reposDir, false, empty, "/in:ro", mirrorCheckScript, append([]string{mode}, repos...)...)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errMirrorUnchecked, err)
	}
	lines := strings.Split(out, "\n")
	if lines[len(lines)-1] != "DONE" {
		return nil, errMirrorUnchecked
	}
	bad := map[string]string{}
	for _, line := range lines {
		if rest, ok := strings.CutPrefix(line, "BAD "); ok {
			repo, what, _ := strings.Cut(rest, " ")
			bad[repo] = cleanGitOutput(what)
		}
	}
	return bad, nil
}

// RecordedRef is a branch of a mirror and the commit it's known to have had.
type RecordedRef struct{ Ref, SHA string }

// RepairMirror repairs a mirror in place from the upstream copy up ("" or absent: none). lost
// are the branches whose commits neither has; bad is what's still wrong ("": it's sound).
func RepairMirror(ctx context.Context, image, reposDir, up, repo, def string, recorded []RecordedRef) (lost []RecordedRef, bad string, err error) {
	if up == "" || !exists(filepath.Join(up, "HEAD")) {
		empty, done, err := emptyDir()
		if err != nil {
			return nil, "", err
		}
		defer done()
		up = empty
	}
	args := []string{repo, def}
	for _, r := range recorded {
		args = append(args, r.Ref, r.SHA)
	}
	out, err := GitContainer(ctx, image, reposDir, true, up, "/up:ro", mirrorRepairScript, args...)
	if err != nil {
		return nil, "", errors.New(cleanGitOutput(err.Error()))
	}
	ended := false
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		switch {
		case line == "SOUND":
			ended = true
		case strings.HasPrefix(line, "BAD "):
			ended, bad = true, cleanGitOutput(line[4:])
		case len(f) == 3 && f[0] == "LOST" && ValidRef(f[1]):
			if r := (RecordedRef{f[1], strings.TrimPrefix(f[2], "-")}); !slices.ContainsFunc(lost, func(l RecordedRef) bool { return l.Ref == r.Ref }) {
				lost = append(lost, r)
			}
		}
	}
	if !ended {
		return nil, "", errors.New("the repair ended early")
	}
	return lost, bad, nil
}

// emptyDir is a directory with nothing in it to mount where a script expects one.
func emptyDir() (string, func(), error) {
	d, err := os.MkdirTemp("", "sb-empty-")
	if err != nil {
		return "", nil, err
	}
	return d, func() { _ = os.RemoveAll(d) }, os.Chmod(d, 0o755)
}

// MirrorPrint identifies what a mirror holds as far as the host can tell from its files: a
// mirror found sound isn't looked at again until it changes. "" when it can't be told.
func MirrorPrint(m string) string {
	if !mirrorWhole(m) {
		return ""
	}
	var b strings.Builder
	head, _ := readSmall(filepath.Join(m, "HEAD"), 300)
	fmt.Fprintf(&b, "%s\n", head)
	refs := ReadRefs(m)
	for _, ref := range slices.Sorted(maps.Keys(refs)) {
		fmt.Fprintf(&b, "%s %s\n", refs[ref], ref)
	}
	ents, err := os.ReadDir(filepath.Join(m, "objects", "pack"))
	if err != nil {
		return ""
	}
	for _, en := range ents {
		if fi, err := en.Info(); err == nil {
			fmt.Fprintf(&b, "%s %d %d\n", en.Name(), fi.Size(), fi.ModTime().UnixNano())
		}
	}
	return b.String()
}

// mirrorWhole: a directory whose HEAD names a branch (read as files, never with git).
func mirrorWhole(m string) bool {
	fi, err := os.Lstat(m)
	return err == nil && fi.IsDir() && ReadHead(m) != ""
}

// MirrorState is what's known of a repository's mirror, for the apps.
type MirrorState struct {
	State   string `json:"state"`             // ok, missing or damaged
	Message string `json:"message,omitempty"` // what's wrong, or what a repair did
	Checked int64  `json:"checked,omitempty"` // when (Unix ms)
}

func mirrorKey(projectID, repo string) string { return projectID + "/" + repo }

func (e *Engine) noteMirror(p *store.Project, repo, state, msg string) {
	e.mirrorStates.Store(mirrorKey(p.ID, repo), MirrorState{state, msg, e.now().UnixMilli()})
}

// MirrorStates is the project's mirrors as last checked, with what the files alone show now.
// A repository no chat has needed yet has no mirror, and isn't listed.
func (e *Engine) MirrorStates(p *store.Project) map[string]MirrorState {
	out := map[string]MirrorState{}
	for _, r := range ProjectRepos(p) {
		m := e.mirrorPath(p.ID, r.Name)
		v, _ := e.mirrorStates.Load(mirrorKey(p.ID, r.Name))
		s, known := v.(MirrorState)
		switch _, err := os.Lstat(m); {
		case errors.Is(err, fs.ErrNotExist):
			if known || r.URL != "" && exists(e.upstreamPath(p.ID, r.Name)) || len(e.recordedRefs(p, r.Name)) > 0 {
				if s.State == "" || s.State == "ok" {
					s = MirrorState{State: "missing", Message: "the server's shared copy is gone", Checked: s.Checked}
				}
				out[r.Name] = s
			}
		case !mirrorWhole(m) && s.State != "damaged":
			out[r.Name] = MirrorState{State: "damaged", Message: "its HEAD is missing or damaged", Checked: s.Checked}
		case known:
			out[r.Name] = s
		default:
			out[r.Name] = MirrorState{State: "ok"}
		}
	}
	return out
}

// recordedRefs are the branches of a mirror the server knows the commits of: the project's
// base and what each chat last published (base.go), except a tip still on its way here from
// the machine its chat runs on.
func (e *Engine) recordedRefs(p *store.Project, repo string) []RecordedRef {
	var out []RecordedRef
	if sha := e.st.Setting(baseKey(p, repo)); ValidSHA(sha) {
		out = append(out, RecordedRef{"refs/heads/" + mainBranch, sha})
	}
	threads, _ := e.st.Threads(p.ID)
	for _, t := range threads {
		sha, ref := e.st.Setting("tip:"+t.ID+"/"+repo), "refs/heads/"+t.Branch
		if ValidSHA(sha) && t.Branch != mainBranch && ValidRef(ref) && e.tipCheck(&t) != "syncing" {
			out = append(out, RecordedRef{ref, sha})
		}
	}
	return out
}

// errMirrorLost: work the server knows of is in neither the mirror nor the upstream copy.
func errMirrorLost(repo string, lost []RecordedRef) error {
	var names []string
	for _, l := range lost {
		n := strings.TrimPrefix(l.Ref, "refs/heads/")
		if len(l.SHA) > 10 {
			n += " (" + l.SHA[:10] + ")"
		}
		names = append(names, n)
	}
	more := ""
	if len(names) > 5 {
		more = fmt.Sprintf(" and %d more", len(names)-5)
		names = names[:5]
	}
	return fmt.Errorf("the shared copy of %s is damaged and can't be repaired without losing work that isn't on its remote: %s%s. "+
		"Nothing was replaced. Restore the repository from a backup, or, to go on without that work, remove it from the project and add it again", repo, strings.Join(names, ", "), more)
}

// ensureMirrors makes sure every repository of the project has a sound mirror: one that isn't
// there is made (a clone of the host-only upstream copy, or a fresh seeded repository), a
// damaged one is repaired. Chats starting together wait for one check, one seed, one repair.
func (e *Engine) ensureMirrors(ctx context.Context, p *store.Project) error {
	var suspect []store.Repo
	for _, r := range ProjectRepos(p) {
		if !e.mirrorSound(p, r.Name) {
			suspect = append(suspect, r)
		}
	}
	if len(suspect) == 0 {
		return nil
	}
	l := e.lock("make-mirrors:" + p.ID)
	l.Lock()
	defer l.Unlock()
	if err := mkdirChatReads(e.reposDir(p.ID)); err != nil { // (git runs there as the chat's user)
		return err
	}
	var look, deep []string
	repos := map[string]store.Repo{}
	for _, r := range suspect {
		if e.mirrorSound(p, r.Name) || !e.repoSavedNow(p.ID, r.Name) {
			continue // (a start this one waited for saw to it; or it left the project meanwhile)
		}
		repos[r.Name] = r
		if !mirrorWhole(e.mirrorPath(p.ID, r.Name)) {
			if err := e.healMirror(ctx, p, r); err != nil {
				return err
			}
			continue
		}
		if _, ok := e.mirrorSuspect.Load(mirrorKey(p.ID, r.Name)); ok {
			deep = append(deep, r.Name)
		} else {
			look = append(look, r.Name)
		}
	}
	for _, c := range []struct {
		deep  bool
		names []string
	}{{false, look}, {true, deep}} {
		if len(c.names) == 0 {
			continue
		}
		bad, err := e.checkMirrors(ctx, p, c.deep, c.names)
		if err != nil {
			// (a chat that then can't clone doesn't start either: setupfailed.go)
			log.Printf("project %s: looking at the shared copies of its repositories: %v", p.ID, err)
			continue
		}
		for _, name := range c.names {
			if bad[name] == "" {
				continue
			}
			if err := e.healMirror(ctx, p, repos[name]); err != nil {
				return err
			}
		}
	}
	return nil
}

// mirrorSound: found sound, and unchanged since.
func (e *Engine) mirrorSound(p *store.Project, repo string) bool {
	key := mirrorKey(p.ID, repo)
	if _, ok := e.mirrorSuspect.Load(key); ok {
		return false
	}
	v, ok := e.mirrorPrints.Load(key)
	return ok && v != "" && v == MirrorPrint(e.mirrorPath(p.ID, repo))
}

// checkMirrors checks mirrors and notes how each is.
func (e *Engine) checkMirrors(ctx context.Context, p *store.Project, deep bool, names []string) (map[string]string, error) {
	image, _, err := e.EnsureBaseImage(ctx, func(string) {})
	if err != nil {
		return nil, err
	}
	prints := map[string]string{}
	for _, n := range names {
		prints[n] = MirrorPrint(e.mirrorPath(p.ID, n)) // (before: a change during the check has it looked at again)
	}
	bad, err := CheckMirrors(ctx, image, e.reposDir(p.ID), deep, names)
	if err != nil {
		return nil, err
	}
	for _, n := range names {
		key := mirrorKey(p.ID, n)
		if what := bad[n]; what != "" {
			e.mirrorPrints.Delete(key)
			e.noteMirror(p, n, "damaged", what)
			log.Printf("project %s: the shared copy of %s (%s) is damaged: %s", p.ID, n, e.mirrorPath(p.ID, n), what)
			continue
		}
		e.mirrorPrints.Store(key, prints[n])
		e.mirrorSuspect.Delete(key)
		e.noteMirror(p, n, "ok", "")
	}
	return bad, nil
}

// healMirror makes a missing mirror and repairs a damaged one. What it can't do without
// losing recorded work it refuses, and leaves as it was.
func (e *Engine) healMirror(ctx context.Context, p *store.Project, r store.Repo) (err error) {
	bl := e.lock("base:" + p.ID) // (sb/main stays put meanwhile: base.go)
	bl.Lock()
	defer bl.Unlock()
	l := e.lock("mirror:" + p.ID + "/" + r.Name)
	l.Lock()
	defer l.Unlock()
	if !e.repoSavedNow(p.ID, r.Name) {
		return nil
	}
	m, key := e.mirrorPath(p.ID, r.Name), mirrorKey(p.ID, r.Name)
	fi, serr := os.Lstat(m)
	missing := errors.Is(serr, fs.ErrNotExist)
	did := ""
	defer func() {
		switch {
		case err != nil && missing:
			e.noteMirror(p, r.Name, "missing", err.Error())
		case err != nil:
			e.noteMirror(p, r.Name, "damaged", err.Error())
		default:
			e.mirrorSuspect.Delete(key)
			e.mirrorPrints.Store(key, MirrorPrint(m))
			e.noteMirror(p, r.Name, "ok", did)
		}
	}()
	if serr != nil && !missing {
		return fmt.Errorf("the shared copy of %s: %v", r.Name, serr)
	}
	recorded := e.recordedRefs(p, r.Name)
	if r.URL != "" {
		if err := e.soundUpstream(ctx, p, r, !missing); err != nil {
			return err
		}
	}
	if missing {
		if err := e.rebuildable(p, r, recorded); err != nil {
			return err
		}
		if err := e.buildMirror(ctx, p, r, m, recorded); err != nil {
			return err
		}
		if len(recorded) > 0 {
			did = "it was missing, and was made again from the remote"
			log.Printf("project %s: the shared copy of %s: %s", p.ID, r.Name, did)
		}
		return nil
	}
	var why string
	if fi.IsDir() {
		image, _, err := e.EnsureBaseImage(ctx, func(string) {})
		if err != nil {
			return err
		}
		def := ""
		if r.URL != "" {
			def = defaultBranch(e.upstreamPath(p.ID, r.Name))
		}
		if def != "" && !ValidRef("refs/heads/"+def) {
			def = ""
		}
		lost, bad, err := RepairMirror(ctx, image, e.reposDir(p.ID), e.upstreamPath(p.ID, r.Name), r.Name, def, recorded)
		switch {
		case ctx.Err() != nil:
			return context.Cause(ctx)
		case err == nil && len(lost) > 0:
			return errMirrorLost(r.Name, lost)
		case err == nil && bad == "":
			did = "it was damaged, and was repaired"
			log.Printf("project %s: the shared copy of %s: %s", p.ID, r.Name, did)
			return nil
		case err != nil:
			why = err.Error()
		default:
			why = bad
		}
	} else {
		why = "it isn't a directory"
	}
	log.Printf("project %s: the shared copy of %s couldn't be repaired in place: %s", p.ID, r.Name, why)
	// Beyond repair: made anew, the old one kept aside. Its branches the server has no record
	// of count too.
	for ref, sha := range ReadRefs(m) {
		if strings.HasPrefix(ref, "refs/heads/sb/") && !slices.ContainsFunc(recorded, func(x RecordedRef) bool { return x.Ref == ref }) {
			recorded = append(recorded, RecordedRef{ref, sha})
		}
	}
	if r.URL == "" {
		return fmt.Errorf("the shared copy of %s is damaged (%s) and it has no remote to make it again from. Restore the repository from a backup", r.Name, why)
	}
	if err := e.rebuildable(p, r, recorded); err != nil {
		return err
	}
	if fi.IsDir() {
		if err := MirrorFree(ctx, m); err != nil {
			return fmt.Errorf("the shared copy of %s is damaged (%s): %w", r.Name, why, err)
		}
	}
	aside, err := e.setAside(p.ID, r.Name+".git")
	if err != nil {
		return fmt.Errorf("the shared copy of %s is damaged (%s), and moving it aside failed: %v", r.Name, why, err)
	}
	if err := e.buildMirror(ctx, p, r, m, recorded); err != nil {
		return err
	}
	did = "it was beyond repair, and was made again from the remote; the old one is kept in the project's removed folder"
	log.Printf("project %s: the shared copy of %s was beyond repair (%s): moved to %s and made again", p.ID, r.Name, why, aside)
	return nil
}

// rebuildable refuses a new mirror that would lack recorded work: only what the upstream copy
// has comes back with it.
func (e *Engine) rebuildable(p *store.Project, r store.Repo, recorded []RecordedRef) error {
	var lost []RecordedRef
	for _, x := range recorded {
		if r.URL != "" {
			if _, err := git(e.upstreamPath(p.ID, r.Name), "cat-file", "-e", x.SHA+"^{commit}"); err == nil {
				continue
			}
		}
		lost = append(lost, x)
	}
	if len(lost) > 0 {
		return errMirrorLost(r.Name, lost)
	}
	return nil
}

var mirrorFreeWait = 2 * time.Second // (tests: none)

// MirrorFree waits a moment for the short git containers over the mirrors to end, and refuses
// while a chat has this one mounted: it would go on publishing into the old directory.
func MirrorFree(ctx context.Context, m string) error {
	for try := 0; ; try++ {
		mounted, listed := mountedMirrorSources(ctx)
		if listed && !mirrorMounted(mounted, m) {
			return nil
		}
		if try == 5 || ctx.Err() != nil {
			if !listed {
				return errors.New("it can't be replaced while Docker doesn't answer")
			}
			return errors.New("it can't be replaced while running chats of the project use it. Stop them, then resync it in Project settings → General → Repositories")
		}
		select {
		case <-ctx.Done():
		case <-time.After(mirrorFreeWait):
		}
	}
}

// soundUpstream makes sure the host's own copy of the remote is there and, deep, that nothing
// in it is missing: a damaged one is cloned again (its directory stays: chats mount it).
func (e *Engine) soundUpstream(ctx context.Context, p *store.Project, r store.Repo, deep bool) error {
	up := e.upstreamPath(p.ID, r.Name)
	l := e.lock("upstream:" + up) // (as refreshUpstream, which may clone it too)
	l.Lock()
	defer l.Unlock()
	if err := e.ensureUpstream(ctx, p, r); err != nil {
		return err
	}
	if !deep {
		return nil
	}
	_, err := gitEnvCtx(ctx, up, nil, "rev-list", "--objects", "--all", "--quiet")
	if err == nil || ctx.Err() != nil {
		return context.Cause(ctx)
	}
	log.Printf("project %s: the upstream copy of %s is damaged, cloning it again: %v", p.ID, r.Name, err)
	g, err := e.remoteGit(ctx, r)
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(e.upstreamDir(p.ID), ".again-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if _, err := g.run(ctx, tmp, "clone", "--bare", "--quiet", "--no-local", "--no-recurse-submodules", "--", g.url(), "x"); err != nil {
		return fmt.Errorf("the server's copy of %s's remote is damaged, and cloning it again failed: %s", r.Name, redactURL(gitReason(err)))
	}
	for _, name := range []string{"HEAD", "config", "packed-refs", "refs", "objects"} {
		if err := os.RemoveAll(filepath.Join(up, name)); err != nil {
			return err
		}
		if err := os.Rename(filepath.Join(tmp, "x", name), filepath.Join(up, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// ResyncRepo checks a repository's mirror thoroughly and repairs it, for the user: the same
// repair a chat's start makes. The remote is fetched first, and the machines that have copies
// of the project's repositories look at theirs.
func (e *Engine) ResyncRepo(ctx context.Context, projectID, repo string) (MirrorState, error) {
	p, err := e.st.Project(projectID)
	if err != nil {
		return MirrorState{}, err
	}
	r, err := findRepo(p, repo)
	if err != nil {
		return MirrorState{}, err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Minute) // (an app closed meanwhile doesn't leave it half done)
	defer cancel()
	var notes []string
	if r.URL != "" {
		up := e.upstreamPath(p.ID, r.Name)
		upstreamFetched.Delete(up)
		upstreamFailed.Delete(up)
		if !e.refreshOneUpstream(ctx, p, r, "") {
			if f, ok := upstreamFailed.Load(up); ok {
				notes = append(notes, f.(upstreamFailure).msg)
			}
		}
	}
	e.mirrorSuspect.Store(mirrorKey(p.ID, r.Name), true)
	one := *p
	one.Repos = []store.Repo{r}
	if err := e.ensureMirrors(ctx, &one); err != nil {
		return MirrorState{}, err
	}
	if _, still := e.mirrorSuspect.Load(mirrorKey(p.ID, r.Name)); still {
		return MirrorState{}, fmt.Errorf("the shared copy of %s couldn't be checked: see the server's log", r.Name)
	}
	e.guardRefs(ctx, p)
	s := e.MirrorStates(p)[r.Name]
	if s.Message != "" {
		notes = append([]string{s.Message}, notes...)
	}
	notes = append(notes, e.resyncMachines(ctx, p, r.Name)...)
	s.Message = strings.Join(notes, ". ")
	return s, nil
}

// resyncMachines has every machine online that holds the project's copies check and repair
// its own; it returns what failed.
func (e *Engine) resyncMachines(ctx context.Context, p *store.Project, repo string) (failed []string) {
	ms, err := e.st.Machines()
	if err != nil {
		return nil
	}
	for _, m := range ms {
		if m.ID == store.LocalMachine || !e.machineOnline(m.ID) {
			continue
		}
		if err := e.command(ctx, m.ID, "resync", map[string]string{"project_id": p.ID, "repo": repo}); err != nil {
			failed = append(failed, fmt.Sprintf("On %s it failed: %s", m.Name, cleanGitOutput(err.Error())))
		}
	}
	return failed
}
