package core

import (
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// otherGroup makes chats "another user" without root: this user's uid with a supplementary
// group of its own, which it may chown to. Skips where the user has none.
func otherGroup(t *testing.T) int {
	t.Helper()
	groups, _ := os.Getgroups()
	for _, g := range groups {
		if g != os.Getgid() {
			SetChatUser(os.Getuid(), g)
			t.Cleanup(func() { SetChatUser(os.Getuid(), os.Getgid()) })
			return g
		}
	}
	t.Skip("this user has no second group to hand files to")
	return 0
}

func gidOf(t *testing.T, p string) int {
	t.Helper()
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	return int(fi.Sys().(*syscall.Stat_t).Gid)
}

func TestResolveChatUserNotRoot(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("as root it looks up sb-chat")
	}
	uid, gid := ResolveChatUser()
	if uid != os.Getuid() || gid != os.Getgid() {
		t.Fatalf("got %d:%d, want this user's", uid, gid)
	}
}

func TestChatSameUserChangesNothing(t *testing.T) {
	SetChatUser(os.Getuid(), os.Getgid())
	dir := t.TempDir()
	d := filepath.Join(dir, "d")
	if err := os.Mkdir(d, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := chatReads(d); err != nil {
		t.Fatal(err)
	}
	if err := chatOwnsTree(procOwner(), d, d+".owner"); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(d); fi.Mode().Perm() != 0o700 {
		t.Fatalf("mode changed to %v", fi.Mode().Perm())
	}
	if _, err := os.Stat(d + ".owner"); err == nil {
		t.Fatal("a marker was written though nothing was handed over")
	}
}

func TestChatOwnsTree(t *testing.T) {
	g := otherGroup(t)
	o := chatTarget()
	dir := t.TempDir()
	tree := filepath.Join(dir, "work")
	outside := filepath.Join(dir, "outside")
	if err := os.WriteFile(outside, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"a/b", "c"} {
		if err := os.MkdirAll(filepath.Join(tree, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(tree, "a/b/f"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(tree, "c/link")); err != nil { // (left by an agent)
		t.Fatal(err)
	}
	if err := os.Symlink(dir, filepath.Join(tree, "c/up")); err != nil { // (a link to a directory outside)
		t.Fatal(err)
	}
	marker := tree + ".owner"
	if err := chatOwnsTree(o, tree, marker); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"", "a", "a/b", "a/b/f", "c", "c/link", "c/up"} {
		if got := gidOf(t, filepath.Join(tree, p)); got != g {
			t.Errorf("%s: group %d, want %d", p, got, g)
		}
	}
	if gidOf(t, outside) == g || gidOf(t, dir) == g {
		t.Fatal("a link was followed: something outside the tree was handed over")
	}
	// once per owner: a second call doesn't walk again
	if err := os.Lchown(filepath.Join(tree, "a/b/f"), os.Getuid(), os.Getgid()); err != nil {
		t.Fatal(err)
	}
	if err := chatOwnsTree(o, tree, marker); err != nil {
		t.Fatal(err)
	}
	if got := gidOf(t, filepath.Join(tree, "a/b/f")); got != os.Getgid() {
		t.Fatal("walked again though the marker says it's done")
	}
	// back to this process's user (the chat user went away): the marker's owner's files are taken
	if err := chatOwnsTree(procOwner(), tree, marker); err != nil {
		t.Fatal(err)
	}
	if got := gidOf(t, filepath.Join(tree, "a")); got != os.Getgid() {
		t.Fatal("handing back left a directory")
	}
	if _, m := readMarker(marker); m != procOwner() {
		t.Fatalf("marker %v, want this process's user", m)
	}
	// a missing tree is nothing to do
	if err := chatOwnsTree(o, filepath.Join(dir, "none"), filepath.Join(dir, "none.owner")); err != nil {
		t.Fatal(err)
	}
}

// A chat swaps a directory for a link to outside while the walk is in it: the walk can't
// follow it out (os.Root), and fails rather than hand over what's outside.
func TestOwnTreeSwappedDirectory(t *testing.T) {
	g := otherGroup(t)
	dir := t.TempDir()
	tree := filepath.Join(dir, "work")
	victim := filepath.Join(dir, "victim")
	for _, d := range []string{filepath.Join(tree, "a", "b"), filepath.Join(victim, "b")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{filepath.Join(tree, "a", "b", "f"), filepath.Join(victim, "b", "f")} {
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ownTreeHook = func(rel string) {
		if rel == filepath.Join("a", "b", "f") {
			ownTreeHook = nil
			if err := os.Rename(filepath.Join(tree, "a"), filepath.Join(tree, "a-moved")); err != nil {
				t.Error(err)
			}
			if err := os.Symlink(victim, filepath.Join(tree, "a")); err != nil {
				t.Error(err)
			}
		}
	}
	t.Cleanup(func() { ownTreeHook = nil })
	_ = ownTree(tree, chatTarget(), -1) // (an error, or nothing outside changed)
	for _, p := range []string{victim, filepath.Join(victim, "b"), filepath.Join(victim, "b", "f")} {
		if gidOf(t, p) == g {
			t.Fatalf("%s outside the tree was handed over", p)
		}
	}
}

// A project whose files an older (root) install's chats wrote keeps that user while one of
// its older containers runs or starts, then is handed over once, with its caches.
func TestClaimProject(t *testing.T) {
	g := otherGroup(t)
	dir := t.TempDir()
	repos, cache := filepath.Join(dir, "repos"), filepath.Join(dir, "cache")
	for _, d := range []string{filepath.Join(repos, "app.git", "objects"), filepath.Join(cache, "npm")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if projectOwner(repos) != procOwner() {
		t.Fatal("a project from before isn't its old user's")
	}
	busy := true
	running := func() (bool, error) { return busy, nil }
	o, done, err := ClaimProject(repos, []string{cache}, running)
	if err != nil || o != procOwner() {
		t.Fatalf("with an older container running: %v %v, want the old user", o, err)
	}
	busy = false
	o2, done2, err := ClaimProject(repos, []string{cache}, running)
	if err != nil || o2 != procOwner() {
		t.Fatalf("with an older start under way: %v %v, want the old user", o2, err)
	}
	done2()
	if gidOf(t, filepath.Join(repos, "app.git", "objects")) == g {
		t.Fatal("handed over while an older start was under way")
	}
	done()
	done() // (once only)
	o, done, err = ClaimProject(repos, []string{cache}, running)
	if err != nil || o != chatTarget() {
		t.Fatalf("nothing older running: %v %v, want the chat user", o, err)
	}
	done()
	for _, p := range []string{repos, filepath.Join(repos, "app.git", "objects"), cache, filepath.Join(cache, "npm")} {
		if gidOf(t, p) != g {
			t.Errorf("%s wasn't handed over", p)
		}
	}
	if projectOwner(repos) != chatTarget() {
		t.Fatal("the project isn't the chat user's after the hand-over")
	}
	// a new project is the chat user's from the start
	fresh := filepath.Join(dir, "fresh", "repos")
	if o, _, err := ClaimProject(fresh, nil, func() (bool, error) { t.Fatal("asked about containers"); return false, nil }); err != nil || o != chatTarget() {
		t.Fatalf("a new project: %v %v", o, err)
	}
	if _, m := readMarker(fresh + ".owner"); m != chatTarget() {
		t.Fatal("a new project's copies have no marker")
	}
}

func TestThreadOwner(t *testing.T) {
	otherGroup(t)
	dir := t.TempDir()
	if threadOwner(filepath.Join(dir, "none")) != chatTarget() {
		t.Fatal("a chat without a workspace yet isn't the chat user's")
	}
	if threadOwner(dir) != procOwner() {
		t.Fatal("a workspace from before isn't its old user's")
	}
	if err := chatOwns(chatTarget(), dir); err != nil {
		t.Fatal(err)
	}
	if threadOwner(dir) != chatTarget() {
		t.Fatal("a handed-over workspace isn't the chat user's")
	}
}

func TestChatReads(t *testing.T) {
	otherGroup(t)
	dir := t.TempDir()
	base := filepath.Join(dir, "cfg")
	if err := os.Mkdir(base, 0o700); err != nil {
		t.Fatal(err)
	}
	// mkdirChatReads opens what it makes, not the parent that was there
	if err := mkdirChatReads(filepath.Join(base, "consult", "c1", "oc")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"consult", "consult/c1", "consult/c1/oc"} {
		if fi, _ := os.Stat(filepath.Join(base, p)); fi.Mode().Perm() != 0o755 {
			t.Errorf("%s: %v, want 0755", p, fi.Mode().Perm())
		}
	}
	if fi, _ := os.Stat(base); fi.Mode().Perm() != 0o700 {
		t.Fatalf("the existing parent changed to %v", fi.Mode().Perm())
	}
	// and a directory that was there (from before chats had their own user) is opened itself
	old := filepath.Join(base, "upstream")
	if err := os.Mkdir(old, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := mkdirChatReads(old); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(old); fi.Mode().Perm() != 0o755 {
		t.Errorf("a directory from before: %v, want 0755", fi.Mode().Perm())
	}
	if fi, _ := os.Stat(base); fi.Mode().Perm() != 0o700 {
		t.Fatalf("its parent changed to %v", fi.Mode().Perm())
	}
	// chatReadsTree: every directory of a tree this user owns
	mem := filepath.Join(dir, "memory")
	if err := os.MkdirAll(filepath.Join(mem, "notes", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mem, "notes", "x", "n.md"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := chatReadsTree(mem); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"", "notes", "notes/x"} {
		if fi, _ := os.Stat(filepath.Join(mem, p)); fi.Mode().Perm() != 0o755 {
			t.Errorf("%s: %v, want 0755", p, fi.Mode().Perm())
		}
	}
	if fi, _ := os.Stat(filepath.Join(mem, "notes", "x", "n.md")); fi.Mode().Perm() != 0o600 {
		t.Fatal("a file's mode was changed (only directories are opened)")
	}
}

// writeChatFiles hands the chat's files to the user it runs as (paths.Owner).
func TestWriteChatFilesHandsOver(t *testing.T) {
	g := otherGroup(t)
	dir := t.TempDir()
	paths := ChatPaths{Work: filepath.Join(dir, "t", "work"), Home: filepath.Join(dir, "t", "home"), Cfg: filepath.Join(dir, "t", "cfg"),
		Upstream: filepath.Join(dir, "p", "upstream"), Secrets: filepath.Join(dir, "s", "t1"), EnvFile: filepath.Join(dir, "s", "t1.env"),
		Cache: filepath.Join(dir, "p", "cache")}
	if err := os.MkdirAll(filepath.Join(paths.Work, "old"), 0o700); err != nil { // from when chats ran as this user
		t.Fatal(err)
	}
	paths.Owner = chatTarget()
	spec := &ChatSpec{ThreadID: "t1", ProjectID: "p1", Config: map[string]string{"AGENTS.md": "x"}, StartSecrets: map[string]string{"TOKEN": "s"}}
	if err := writeChatFiles(spec, paths); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{paths.Work, filepath.Join(paths.Work, "old"), paths.Home, filepath.Join(paths.Home, ".config"),
		filepath.Join(paths.Home, ".config", "opencode"), paths.Secrets, filepath.Join(paths.Secrets, "TOKEN"), paths.Cache} {
		if got := gidOf(t, p); got != g {
			t.Errorf("%s: group %d, want the chat's %d", p, got, g)
		}
	}
	for _, p := range []string{paths.Cfg, paths.Upstream} {
		if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o755 {
			t.Errorf("%s: %v, want 0755 (the chat reads it)", p, fi.Mode().Perm())
		}
	}
}

// A chat's sockets made for the chats' user go back to this process's user when its project's
// older chats still run as that (the start's ClaimProject said so after they were made).
func TestOwnSocketsHandsBack(t *testing.T) {
	g := otherGroup(t)
	dir := t.TempDir()
	sock := filepath.Join(dir, "gw.sock")
	if err := os.WriteFile(sock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ownSockets(dir, Owner{os.Getuid(), g}); err != nil {
		t.Fatal(err)
	}
	if gidOf(t, sock) != g || gidOf(t, dir) != g {
		t.Fatal("not handed to the chats' user")
	}
	if err := ownSockets(dir, procOwner()); err != nil {
		t.Fatal(err)
	}
	if gidOf(t, sock) != os.Getgid() || gidOf(t, dir) != os.Getgid() {
		t.Fatal("not handed back to this process's user")
	}
}

// A hand-over cut short (here: one of the trees can't be walked) isn't taken for done: the
// project stays its old user's, so the next start hands all of it over again. The marker
// beside the copies, which decides, is written last.
func TestClaimProjectCutShort(t *testing.T) {
	g := otherGroup(t)
	dir := t.TempDir()
	repos, cache := filepath.Join(dir, "repos"), filepath.Join(dir, "cache")
	if err := os.MkdirAll(filepath.Join(repos, "app.git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cache, nil, 0o600); err != nil { // (not a directory: its walk fails)
		t.Fatal(err)
	}
	idle := func() (bool, error) { return false, nil }
	if o, _, err := ClaimProject(repos, []string{cache}, idle); err == nil || o != procOwner() {
		t.Fatalf("a hand-over that failed: %v %v, want an error and the old user", o, err)
	}
	if projectOwner(repos) != procOwner() {
		t.Fatal("the project counts as handed over though its caches weren't")
	}
	if err := os.Remove(cache); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cache, "npm"), 0o700); err != nil {
		t.Fatal(err)
	}
	if o, _, err := ClaimProject(repos, []string{cache}, idle); err != nil || o != chatTarget() {
		t.Fatalf("the next start: %v %v, want the chat user", o, err)
	}
	for _, p := range []string{filepath.Join(repos, "app.git"), filepath.Join(cache, "npm")} {
		if gidOf(t, p) != g {
			t.Errorf("%s wasn't handed over", p)
		}
	}
}

// A git container that runs in a project's copies as its older user holds the hand-over off
// until it ended: what it writes meanwhile would stay the old user's.
func TestGitRunsHoldsTheHandOver(t *testing.T) {
	otherGroup(t)
	dir := t.TempDir()
	repos := filepath.Join(dir, "repos")
	if err := os.MkdirAll(filepath.Join(repos, "app.git"), 0o700); err != nil {
		t.Fatal(err)
	}
	idle := func() (bool, error) { return false, nil }
	o, done := gitRuns(repos + "/") // (however the path is written)
	if o != procOwner() {
		t.Fatalf("git in a project from before runs as %v, want its old user", o)
	}
	if o, d, err := ClaimProject(repos, nil, idle); err != nil || o != procOwner() {
		t.Fatalf("handed over (%v, %v) while git ran as the old user", o, err)
	} else {
		d()
	}
	done()
	done() // (once only)
	if o, _, err := ClaimProject(repos, nil, idle); err != nil || o != chatTarget() {
		t.Fatalf("after it ended: %v %v, want the chat user", o, err)
	}
	if o, done := gitRuns(repos); o != chatTarget() {
		t.Fatalf("git in a handed-over project runs as %v", o)
	} else {
		done()
	}
}

// useradd is tried again when it fails (the account files are locked while another program
// changes them), and a group of the user's name that is there already is used.
func TestEnsureChatUserTriesAgain(t *testing.T) {
	if _, err := user.Lookup(ChatUserName); err == nil {
		t.Skip("this computer has the " + ChatUserName + " user")
	}
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	script := "#!/bin/sh\necho \"$*\" >> " + calls + "\necho 'cannot lock /etc/passwd; try again later.' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "useradd"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	wait := ensureUserWait
	ensureUserWait = 0
	t.Cleanup(func() { ensureUserWait = wait })
	err := EnsureChatUser()
	if err == nil || !strings.Contains(err.Error(), "cannot lock") {
		t.Fatalf("got %v, want useradd's own words", err)
	}
	b, _ := os.ReadFile(calls)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != ensureUserTries {
		t.Fatalf("useradd ran %d times, want %d", len(lines), ensureUserTries)
	}
	for _, want := range []string{"--system", "--no-create-home", "--shell /usr/sbin/nologin", ChatUserName} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("useradd %s: no %s", lines[0], want)
		}
	}
	if _, err := user.LookupGroup(ChatUserName); err != nil && !strings.Contains(lines[0], "--user-group") {
		t.Errorf("useradd %s: no group of its own", lines[0])
	}
}

// A bundle is opened only when it is a regular file: a link in its place is not followed.
func TestOpenRegular(t *testing.T) {
	dir := t.TempDir()
	secret, bundle, link := filepath.Join(dir, "secret"), filepath.Join(dir, "x.bundle"), filepath.Join(dir, "link.bundle")
	for _, p := range []string{secret, bundle} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(secret, link); err != nil {
		t.Fatal(err)
	}
	f, err := OpenRegular(bundle)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	for _, p := range []string{link, dir, filepath.Join(dir, "none")} {
		if f, err := OpenRegular(p); err == nil {
			f.Close()
			t.Errorf("%s was opened", p)
		}
	}
}

// The checkouts a lean chat's workspace held are set aside in a folder the chat's user can
// read: the look for unsaved work in them runs as that user, and a folder of this process's
// alone made it call every checkout unsaved.
func TestSetAsideCheckoutsAreTheChats(t *testing.T) {
	g := otherGroup(t)
	work := filepath.Join(t.TempDir(), "work")
	if err := os.MkdirAll(filepath.Join(work, "app", ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := chatOwns(chatTarget(), work); err != nil {
		t.Fatal(err)
	}
	if _, err := setAsideCheckouts(work, ""); err != nil {
		t.Fatal(err)
	}
	aside := work + "-before-lean"
	if _, err := os.Stat(filepath.Join(aside, "app", ".git")); err != nil {
		t.Fatalf("the checkout wasn't set aside: %v", err)
	}
	if gidOf(t, aside) != g {
		t.Fatal("the folder the checkouts were set aside in isn't the chat's user's")
	}
}
