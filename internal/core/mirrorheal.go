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
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// mirrorChecks is shared by both scripts: look prints what's wrong with the repository in the
// current directory (nothing: it's sound); deep also reads every object.
const mirrorChecks = `
# stopped <exit code> <stderr>: git was killed or had no memory, which says nothing about the repository
stopped() { [ "$1" -gt 128 ] || grep -qiE 'out of memory|cannot allocate|malloc' "$2"; }
sure() { [ ! -e /tmp/unsure ] || { echo "git was stopped, or ran out of memory" >&2; exit 3; }; }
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
  elif [ -z "$nohead" ] && cut -d' ' -f2 /tmp/refs | grep '^refs/heads/' | grep -qv '^refs/heads/sb/'; then echo "its HEAD names a branch it doesn't have"; return
  fi
  for i in objects/pack/*.idx; do
    [ -e "$i" ] || continue
    [ -s "$i" ] && [ -s "${i%.idx}.pack" ] || { echo "a pack of its objects is incomplete"; return; }
  done
}
deep() {
  bad=$(look); [ -z "$bad" ] || { echo "$bad"; return; }
  [ -s /tmp/refs ] || return 0
  rc=0; $G rev-list --objects --all --quiet >/dev/null 2>/tmp/e || rc=$?
  if [ $rc -ne 0 ]; then
    if stopped $rc /tmp/e; then : > /tmp/unsure; else echo "objects are missing: $(tail -n 1 /tmp/e)"; fi
    return
  fi
  $G fsck --full --no-dangling --no-reflogs --no-progress >/tmp/o 2>&1 || :
  if damaged /tmp/o | grep -q .; then echo "objects are damaged: $(grep -m 1 -E 'corrupt|mismatch|unable|packfile|inflate' /tmp/o)"; fi
}
# damaged: the object files fsck's output names, and the packs that don't verify
damaged() {
  grep -oE 'objects/[0-9a-f]{2}/[0-9a-f]{38,62}' "$1" | sort -u
  for p in objects/pack/*.pack; do
    [ -e "$p" ] || continue
    rc=0; $G -c pack.threads=1 -c core.bigFileThreshold=50m index-pack --verify "$p" >/dev/null 2>/tmp/v || rc=$?
    [ $rc -eq 0 ] || stopped $rc /tmp/v || echo "$p"
  done
}
`

// mirrorCheckScript: "BAD <repo> <what>" for each repository that isn't sound, then DONE. Mode
// "up" is deep for the upstream copies in /up, whose HEAD is the remote's.
const mirrorCheckScript = `mode="$1"; shift
G="` + gitSafe + `" at=/sb/repos nohead=""
if [ "$mode" = up ]; then
  mode=deep nohead=1 at=/up
  printf '[safe]\n\tdirectory = *\n' > ` + fetchSafe + `
  G="env ` + gitSafeEnv + ` GIT_CONFIG_GLOBAL=` + fetchSafe + ` ` + gitSafeArgs + `"
fi
` + mirrorChecks + `
for repo in "$@"; do
  cd "$at/$repo.git" 2>/dev/null || { echo "BAD $repo it can't be opened"; continue; }
  bad=$($mode); sure; [ -z "$bad" ] || echo "BAD $repo $(printf %s "$bad" | tr '\n' ' ')"
done
echo DONE`

// mirrorRepairScript repairs one mirror in place, the only one it sees: <repo> <branches HEAD
// may name, best first> {<ref> <recorded tip>}. /up is the upstream copy (an empty directory
// when there's none). "LOST <ref> <sha>": a recorded tip, or a published branch, whose commits
// are gone; "BACK <ref> <sha>": a branch gone back to its recorded tip from a commit that's
// gone; then "SOUND", or "BAD <what>". Ending any other way says nothing about the mirror. What
// it takes out of use is kept in the mirror's sb-damaged.
const mirrorRepairScript = `set -e
repo="$1"; def="$2"; shift 2
cd "/sb/repos/$repo.git"
G="` + gitSafe + `" nohead=""
` + gitFetch + mirrorChecks + `
# a mirror has no links; one an agent planted would lead what follows elsewhere
find . -type l -exec rm -f {} +
chmod -R u+rwX . 2>/dev/null || :
[ -d sb-damaged ] || rm -f sb-damaged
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
for d in objects objects/pack objects/info refs refs/heads refs/tags refs/heads/sb; do [ ! -e $d ] || [ -d $d ] || aside $d; done
mkdir -p objects/pack objects/info refs/heads refs/tags
rm -rf hooks objects/info/alternates
if [ "$fmt" = sha256 ]; then printf '[core]\n\trepositoryformatversion = 1\n\tbare = true\n[extensions]\n\tobjectformat = sha256\n'
else printf '[core]\n\trepositoryformatversion = 0\n\tbare = true\n'; fi > /tmp/config
[ -f config ] || rm -rf config
rm -rf config.sb-new; cp /tmp/config config.sb-new; mv -f config.sb-new config
case "$(head -c 300 HEAD 2>/dev/null)" in "ref: refs/heads/"*) bad="" ;; *) bad=1 ;; esac
if [ -n "$bad" ]; then b="${def%% *}"; rm -rf HEAD; echo "ref: refs/heads/${b:-main}" > HEAD; fi
if [ -f packed-refs ] && ! $G for-each-ref >/dev/null 2>&1; then
  cp packed-refs /tmp/packed; aside packed-refs
  grep -E '^([0-9a-f]{40}|[0-9a-f]{64}) refs/[^ ]+$' /tmp/packed > packed-refs || :
fi
: > /tmp/good
# whole <sha>: everything it needs is here (what one before it needed isn't walked again)
whole() {
  [ -n "$1" ] || return 1
  rc=0; { echo "$1"; sed 's/^/^/' /tmp/good; } | $G rev-list --objects --quiet --stdin >/dev/null 2>/tmp/w || rc=$?
  if [ $rc -ne 0 ]; then
    if stopped $rc /tmp/w; then : > /tmp/unsure; sure; fi
    return 1
  fi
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
complete() { # what the mirror itself names is all here (upstream's newer commits aren't missed)
  $G for-each-ref --format='%(objectname)' >/tmp/have 2>/tmp/e && [ ! -s /tmp/e ] || return 1
  $G rev-parse -q --verify 'HEAD^{commit}' >/dev/null 2>&1 || return 1
  while [ $# -ge 2 ]; do whole "$2" || return 1; shift 2; done
  while read -r sha; do whole "$sha" || return 1; done < /tmp/have
}
if [ -n "$up" ] && ! complete "$@"; then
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
  raw=$($G rev-parse -q --verify "$ref" 2>/dev/null) || raw=""
  if [ "$cur" = "$want" ] || { [ "$ref" != refs/heads/sb/main ] && whole "$cur" && $G merge-base --is-ancestor "$want" "$cur" 2>/dev/null; }; then whole "$cur" && continue; fi
  if whole "$want"; then
    put "$ref" "$want"
    [ "$ref" = refs/heads/sb/main ] || [ -z "$raw" ] || [ "$raw" = "$want" ] || echo "BACK $ref $raw"
  else echo "LOST $ref $want"; fi
done
# the other branches: upstream's follow it, agents' stay
find refs -type f ! -name '*.lock' | while read -r f; do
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
# HEAD: the branch it names, else the best there is
head=$($G symbolic-ref HEAD 2>/dev/null) || head=""
if ! $G rev-parse -q --verify 'HEAD^{commit}' >/dev/null 2>&1; then
  any=$($G for-each-ref --format='%(refname)' refs/heads | grep -v '^refs/heads/sb/' | head -n 1) || :
  for b in "${head#refs/heads/}" $def main master "${any#refs/heads/}"; do
    [ -n "$b" ] || continue
    if ! $G rev-parse -q --verify "refs/heads/$b^{commit}" >/dev/null 2>&1 && [ -n "$up" ]; then
      new=$($U rev-parse -q --verify "refs/heads/$b") || new=""
      if whole "$new"; then put "refs/heads/$b" "$new"; fi
    fi
    if $G rev-parse -q --verify "refs/heads/$b^{commit}" >/dev/null 2>&1; then $G symbolic-ref HEAD "refs/heads/$b"; break; fi
  done
fi
bad=$(deep); sure; if [ -n "$bad" ]; then echo "BAD $(printf %s "$bad" | tr '\n' ' ')"; else echo SOUND; fi`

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
	_, err = gitContainerFor(ctx, image, reposDir, repo, empty+":/in:ro", mirrorDropScript, append([]string{repo}, refs...)...)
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
	return checkRepos(ctx, image, reposDir, empty, mode, repos)
}

// CheckUpstream reads a repository's upstream copy whole, and says what's wrong with it ("":
// it's sound).
func CheckUpstream(ctx context.Context, image, reposDir, upstreamDir, repo string) (string, error) {
	bad, err := checkRepos(ctx, image, reposDir, upstreamDir, "up", []string{repo})
	return bad[repo], err
}

func checkRepos(ctx context.Context, image, reposDir, up, mode string, repos []string) (map[string]string, error) {
	out, err := GitContainer(ctx, image, reposDir, false, up, "/up:ro", mirrorCheckScript, append([]string{mode}, repos...)...)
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

// MirrorRepair is how a repair in place ended.
type MirrorRepair struct {
	Lost []RecordedRef // branches whose commits neither the mirror nor upstream has
	Back []RecordedRef // branches that went back to their recorded tips, from these lost commits
	Bad  string        // what's still wrong ("": it's sound)
}

// RepairMirror repairs a mirror in place from the upstream copy up ("" or absent: none). heads
// are the branches its HEAD may name, best first. An error says nothing about the mirror.
func RepairMirror(ctx context.Context, image, reposDir, up, repo string, heads []string, recorded []RecordedRef) (rep MirrorRepair, err error) {
	if up == "" || !exists(filepath.Join(up, "HEAD")) {
		empty, done, err := emptyDir()
		if err != nil {
			return rep, err
		}
		defer done()
		up = empty
	}
	args := []string{repo, strings.Join(heads, " ")}
	for _, r := range recorded {
		args = append(args, r.Ref, r.SHA)
	}
	out, err := gitContainerFor(ctx, image, reposDir, repo, up+":/up:ro", mirrorRepairScript, args...)
	if err != nil {
		return rep, errors.New(cleanGitOutput(err.Error()))
	}
	ended := false
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		switch {
		case line == "SOUND":
			ended = true
		case strings.HasPrefix(line, "BAD "):
			ended, rep.Bad = true, cleanGitOutput(line[4:])
		case len(f) == 3 && f[0] == "BACK" && ValidRef(f[1]):
			rep.Back = append(rep.Back, RecordedRef{f[1], f[2]})
		case len(f) == 3 && f[0] == "LOST" && ValidRef(f[1]):
			if r := (RecordedRef{f[1], strings.TrimPrefix(f[2], "-")}); !slices.ContainsFunc(rep.Lost, func(l RecordedRef) bool { return l.Ref == r.Ref }) {
				rep.Lost = append(rep.Lost, r)
			}
		}
	}
	if !ended {
		return MirrorRepair{}, errors.New("the repair ended early")
	}
	return rep, nil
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

// mirrorWhole: a directory whose HEAD names a branch, whatever its name (read as files, never
// with git).
func mirrorWhole(m string) bool {
	if fi, err := os.Lstat(m); err != nil || !fi.IsDir() {
		return false
	}
	b, err := readSmall(filepath.Join(m, "HEAD"), 300)
	branch, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "ref: refs/heads/")
	return err == nil && ok && branch != "" && !strings.ContainsFunc(branch, func(r rune) bool { return r <= ' ' || r == 0x7f })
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
			if known || len(e.recordedRefs(p, r.Name)) > 0 {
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

// refNames lists branches for a message, with their commits.
func refNames(refs []RecordedRef) []string {
	var names []string
	for _, l := range refs {
		n := strings.TrimPrefix(l.Ref, "refs/heads/")
		if len(l.SHA) > 10 {
			n += " (" + l.SHA[:10] + ")"
		}
		names = append(names, n)
	}
	return names
}

// errMirrorLost: work the server knows of is in neither the mirror nor the upstream copy.
// state: "missing" or "damaged".
func errMirrorLost(repo, state string, lost []RecordedRef) error {
	names := refNames(lost)
	more := ""
	if len(names) > 5 {
		more = fmt.Sprintf(" and %d more", len(names)-5)
		names = names[:5]
	}
	return fmt.Errorf("the shared copy of %s is %s and can't be made whole again without losing work that isn't on its remote: %s%s. "+
		"Restore the repository from a backup, or, to go on without that work, remove it from the project and add it again", repo, state, strings.Join(names, ", "), more)
}

// ensureMirrors makes sure every repository of the project has a sound mirror: one that isn't
// there is made (a clone of the host-only upstream copy, or a fresh seeded repository), a
// damaged one is repaired. Chats starting together wait for one check, one seed, one repair.
func (e *Engine) ensureMirrors(ctx context.Context, p *store.Project) error {
	_, err := e.healMirrors(ctx, p)
	return err
}

// upstreamLook is what a look at a repository's upstream copy came to.
type upstreamLook struct {
	did string // how it was mended
	err error  // it isn't sound, and couldn't be mended
}

// healMirrors is ensureMirrors; it also answers how the upstream copies it had to read were.
func (e *Engine) healMirrors(ctx context.Context, p *store.Project) (map[string]upstreamLook, error) {
	var suspect []store.Repo
	for _, r := range ProjectRepos(p) {
		if !e.mirrorSound(p, r.Name) {
			suspect = append(suspect, r)
		}
	}
	if len(suspect) == 0 {
		return nil, nil
	}
	l := e.lock("make-mirrors:" + p.ID)
	if err := lockCtx(ctx, l); err != nil {
		return nil, err
	}
	defer l.Unlock()
	if err := mkdirChatReads(e.reposDir(p.ID)); err != nil { // (git runs there as the chat's user)
		return nil, err
	}
	var look, deep []string
	repos, ups := map[string]store.Repo{}, map[string]upstreamLook{}
	heal := func(r store.Repo) error {
		if _, done := ups[r.Name]; !done && r.URL != "" {
			ups[r.Name] = e.soundUpstream(ctx, p, r)
		}
		return e.healMirror(ctx, p, r, ups[r.Name].err)
	}
	for _, r := range suspect {
		if e.mirrorSound(p, r.Name) || !e.repoSavedNow(p.ID, r.Name) {
			continue // (a start this one waited for saw to it; or it left the project meanwhile)
		}
		repos[r.Name] = r
		if !mirrorWhole(e.mirrorPath(p.ID, r.Name)) {
			if err := heal(r); err != nil {
				return ups, err
			}
			continue
		}
		if _, ok := e.mirrorSuspect.Load(mirrorKey(p.ID, r.Name)); ok {
			deep = append(deep, r.Name)
			if r.URL != "" { // (a clone reads both copies)
				if ups[r.Name] = e.soundUpstream(ctx, p, r); ups[r.Name].err != nil {
					log.Printf("project %s: %v", p.ID, ups[r.Name].err)
				}
			}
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
			if ctx.Err() != nil {
				return ups, context.Cause(ctx)
			}
			// (a chat that then can't clone doesn't start either: setupfailed.go)
			log.Printf("project %s: looking at the shared copies of its repositories: %v", p.ID, err)
			continue
		}
		for _, name := range c.names {
			if bad[name] == "" {
				continue
			}
			if err := heal(repos[name]); err != nil {
				return ups, err
			}
		}
	}
	return ups, nil
}

// lockCtx takes the lock, or gives up with ctx (a stopped or deleted chat doesn't wait for
// another one's repair).
func lockCtx(ctx context.Context, l *sync.Mutex) error {
	for !l.TryLock() {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-time.After(100 * time.Millisecond):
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
		if deep {
			e.mirrorSuspect.Delete(key)
		}
		e.noteMirror(p, n, "ok", "")
	}
	return bad, nil
}

// healMirror makes a missing mirror and repairs a damaged one. What it can't do without
// losing recorded work it refuses. upErr: the upstream copy can't be used.
func (e *Engine) healMirror(ctx context.Context, p *store.Project, r store.Repo, upErr error) (err error) {
	bl := e.lock("base:" + p.ID) // (sb/main stays put meanwhile: base.go)
	if err := lockCtx(ctx, bl); err != nil {
		return err
	}
	defer bl.Unlock()
	l := e.lock("mirror:" + p.ID + "/" + r.Name)
	if err := lockCtx(ctx, l); err != nil {
		return err
	}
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
		case ctx.Err() != nil: // (cut short: nothing new is known)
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
	if missing {
		if upErr != nil {
			return upErr
		}
		if err := e.rebuildable(p, r, "missing", recorded); err != nil {
			return err
		}
		if err := e.buildMirror(ctx, p, r, m, recorded, nil); err != nil {
			return err
		}
		if len(recorded) > 0 {
			did = "it was missing, and was made again from the remote"
			log.Printf("project %s: the shared copy of %s: %s", p.ID, r.Name, did)
		}
		return nil
	}
	up, why := "", "it isn't a directory"
	if r.URL != "" && upErr == nil {
		up = e.upstreamPath(p.ID, r.Name)
	}
	if fi.IsDir() {
		image, _, err := e.EnsureBaseImage(ctx, func(string) {})
		if err != nil {
			return err
		}
		rep, err := RepairMirror(ctx, image, e.reposDir(p.ID), up, r.Name, headBranches(up, r), recorded)
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if err == nil && len(rep.Lost) > 0 {
			err = errMirrorLost(r.Name, "damaged", rep.Lost)
			if upErr != nil {
				err = fmt.Errorf("%w. (%w)", err, upErr)
			}
			return err
		}
		if err != nil {
			return fmt.Errorf("the shared copy of %s is damaged, and its repair was cut short: %v", r.Name, err)
		}
		if rep.Bad == "" {
			did = "it was damaged, and was repaired" + wentBack(rep.Back)
			log.Printf("project %s: the shared copy of %s: %s", p.ID, r.Name, did)
			return nil
		}
		why = rep.Bad
	}
	log.Printf("project %s: the shared copy of %s couldn't be repaired in place: %s", p.ID, r.Name, why)
	// Beyond repair: made anew, the old one kept aside. Its branches the server has no record
	// of count too; what they have beyond their recorded tips is named.
	var back []RecordedRef
	for ref, sha := range ReadRefs(m) {
		if !strings.HasPrefix(ref, "refs/heads/sb/") {
			continue
		}
		switch i := slices.IndexFunc(recorded, func(x RecordedRef) bool { return x.Ref == ref }); {
		case i < 0:
			recorded = append(recorded, RecordedRef{ref, sha})
		case recorded[i].SHA != sha && ref != "refs/heads/"+mainBranch:
			back = append(back, RecordedRef{ref, sha})
		}
	}
	if r.URL == "" {
		return fmt.Errorf("the shared copy of %s is damaged (%s) and it has no remote to make it again from. Restore the repository from a backup", r.Name, why)
	}
	if upErr != nil {
		return fmt.Errorf("the shared copy of %s is damaged (%s): %w", r.Name, why, upErr)
	}
	if err := e.rebuildable(p, r, "damaged", recorded); err != nil {
		return err
	}
	if fi.IsDir() {
		if err := MirrorFree(ctx, m); err != nil {
			return fmt.Errorf("the shared copy of %s is damaged (%s): %w", r.Name, why, err)
		}
	}
	aside := ""
	err = e.buildMirror(ctx, p, r, m, recorded, func() (err error) {
		if aside, err = SetDamagedAside(m, e.removedDir(p.ID), e.images.BaseTag()); err != nil {
			return fmt.Errorf("the shared copy of %s is damaged (%s), and moving it aside failed: %v", r.Name, why, err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	did = "it was beyond repair, and was made again from the remote; the old one is kept in the project's removed folder" + wentBack(back)
	log.Printf("project %s: the shared copy of %s was beyond repair (%s): moved to %s and made again%s", p.ID, r.Name, why, aside, wentBack(back))
	return nil
}

// wentBack names the branches a repair put back to their recorded tips.
func wentBack(refs []RecordedRef) string {
	if len(refs) == 0 {
		return ""
	}
	return ". These branches went back to the last commit recorded for them, and are published again from their chats' workspaces: " + strings.Join(refNames(refs), ", ")
}

// headBranches are the branches a mirror's HEAD may name, best first: upstream's default and
// the project's.
func headBranches(up string, r store.Repo) (names []string) {
	if up != "" {
		names = append(names, defaultBranch(up))
	}
	names = append(names, r.Branch)
	return slices.DeleteFunc(names, func(b string) bool { return b == "" })
}

// SetDamagedAside moves a mirror beyond repair to the removed folder. The first one kept there
// (it holds the branches from before) and the latest stay; an agent could make them at will.
func SetDamagedAside(m, removed, image string) (string, error) {
	if err := os.MkdirAll(removed, 0o700); err != nil {
		return "", err
	}
	kept := filepath.Join(removed, filepath.Base(m)+".damaged-")
	dest := fmt.Sprintf("%s%d", kept, time.Now().UnixNano())
	if err := os.Rename(m, dest); err != nil {
		return "", err
	}
	if old, _ := filepath.Glob(kept + "*"); len(old) > 2 {
		slices.Sort(old)
		for _, d := range old[1 : len(old)-1] {
			_ = RemoveTree(d, image)
		}
	}
	return dest, nil
}

// rebuildable refuses a new mirror that would lack recorded work: only what the upstream copy
// has comes back with it.
func (e *Engine) rebuildable(p *store.Project, r store.Repo, state string, recorded []RecordedRef) error {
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
		return errMirrorLost(r.Name, state, lost)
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

// soundUpstream makes sure the host's own copy of the remote is there and whole: a damaged one
// is cloned again (its directory stays: chats mount it).
func (e *Engine) soundUpstream(ctx context.Context, p *store.Project, r store.Repo) (look upstreamLook) {
	up := e.upstreamPath(p.ID, r.Name)
	l := e.lock("upstream:" + up) // (as refreshUpstream, which may clone it too)
	if err := lockCtx(ctx, l); err != nil {
		return upstreamLook{err: err}
	}
	defer l.Unlock()
	if !exists(filepath.Join(up, "HEAD")) {
		return upstreamLook{err: e.ensureUpstream(ctx, p, r)}
	}
	image, _, err := e.EnsureBaseImage(ctx, func(string) {})
	if err != nil {
		return upstreamLook{err: err}
	}
	bad, err := CheckUpstream(ctx, image, e.reposDir(p.ID), e.upstreamDir(p.ID), r.Name)
	if ctx.Err() != nil {
		return upstreamLook{err: context.Cause(ctx)}
	}
	if err != nil {
		return upstreamLook{err: fmt.Errorf("the server's copy of %s's remote couldn't be checked: %w", r.Name, err)}
	}
	if bad == "" {
		return look
	}
	log.Printf("project %s: the upstream copy of %s is damaged (%s), cloning it again", p.ID, r.Name, bad)
	if err := e.recloneUpstream(ctx, p, r, up); err != nil {
		return upstreamLook{err: fmt.Errorf("the server's copy of %s's remote is damaged (%s), and cloning it again failed: %s", r.Name, bad, redactURL(gitReason(err)))}
	}
	return upstreamLook{did: "the server's copy of its remote was damaged, and was cloned again"}
}

func (e *Engine) recloneUpstream(ctx context.Context, p *store.Project, r store.Repo, up string) error {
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
		return err
	}
	// (HEAD goes first and comes last: a copy cut short in between is cloned again)
	if err := os.RemoveAll(filepath.Join(up, "HEAD")); err != nil {
		return err
	}
	for _, name := range []string{"config", "packed-refs", "refs", "objects", "HEAD"} {
		if err := os.RemoveAll(filepath.Join(up, name)); err != nil {
			return err
		}
		if err := os.Rename(filepath.Join(tmp, "x", name), filepath.Join(up, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// forgetMirrors drops what's known of the mirrors whose key has this prefix (mirrorKey).
func (e *Engine) forgetMirrors(prefix string) {
	for _, m := range []*sync.Map{&e.mirrorPrints, &e.mirrorSuspect, &e.mirrorStates} {
		m.Range(func(k, _ any) bool {
			if strings.HasPrefix(k.(string), prefix) {
				m.Delete(k)
			}
			return true
		})
	}
}

// ResyncResult is how a Resync ended.
type ResyncResult struct {
	MirrorState
	Problems []string `json:"problems,omitempty"` // what went wrong beside it: the remote, a machine's copy
}

// ResyncRepo checks a repository's mirror thoroughly and repairs it, for the user: the same
// repair a chat's start makes. The remote is fetched first, and the machines that have copies
// of the project's repositories look at theirs.
func (e *Engine) ResyncRepo(ctx context.Context, projectID, repo string) (res ResyncResult, err error) {
	p, err := e.st.Project(projectID)
	if err != nil {
		return res, err
	}
	r, err := findRepo(p, repo)
	if err != nil {
		return res, err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Minute) // (an app closed meanwhile doesn't leave it half done)
	defer cancel()
	if r.URL != "" {
		up := e.upstreamPath(p.ID, r.Name)
		upstreamFetched.Delete(up)
		upstreamFailed.Delete(up)
		if !e.refreshOneUpstream(ctx, p, r, "") {
			if f, ok := upstreamFailed.Load(up); ok {
				res.Problems = append(res.Problems, f.(upstreamFailure).msg)
			}
		}
	}
	e.mirrorSuspect.Store(mirrorKey(p.ID, r.Name), true)
	one := *p
	one.Repos = []store.Repo{r}
	ups, err := e.healMirrors(ctx, &one)
	if err != nil {
		return res, err
	}
	if up := ups[r.Name]; up.err != nil {
		res.Problems = append(res.Problems, up.err.Error())
	}
	if _, still := e.mirrorSuspect.Load(mirrorKey(p.ID, r.Name)); still {
		return res, fmt.Errorf("the shared copy of %s couldn't be checked: see the server's log", r.Name)
	}
	e.guardRefs(ctx, p)
	res.MirrorState = e.MirrorStates(p)[r.Name]
	if up := ups[r.Name].did; up != "" {
		res.Message = strings.TrimPrefix(res.Message+". "+up, ". ")
	}
	res.Problems = append(res.Problems, e.resyncMachines(ctx, p, r.Name)...)
	return res, nil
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
