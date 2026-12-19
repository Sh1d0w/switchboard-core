package core

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ChatUserName is the system user chats run as where Switchboard itself runs as root: the
// control plane or machine agent makes it at start (EnsureChatUser). Elsewhere chats run as
// the user Switchboard runs as.
const ChatUserName = "sb-chat"

// Owner is a uid and gid: who a chat's container, and the git containers that write what
// chats write, run as.
type Owner struct{ UID, GID int }

// Flag is o as uid:gid (the switchboard.user label, a tree's owner marker).
func (o Owner) Flag() string { return fmt.Sprintf("%d:%d", o.UID, o.GID) }

func procOwner() Owner { return Owner{os.Getuid(), os.Getgid()} }

// chatUser is who chats run as on this host. Set once at start (SetChatUser); by default this
// process's user. A project whose chats ran as root before (an older install) keeps that
// until none of its old containers runs here (projectOwner, ClaimProject).
var chatUser = struct {
	sync.RWMutex
	o   Owner
	set bool
}{}

// SetChatUser sets who chats run as (ResolveChatUser's answer).
func SetChatUser(uid, gid int) {
	chatUser.Lock()
	chatUser.o, chatUser.set = Owner{uid, gid}, true
	chatUser.Unlock()
}

// ChatUser is the uid and gid chats run as.
func ChatUser() (uid, gid int) {
	o := chatTarget()
	return o.UID, o.GID
}

// ChatTarget is who chats run as on this host once a project's files are theirs (ChatUser).
func ChatTarget() Owner { return chatTarget() }

func chatTarget() Owner {
	chatUser.RLock()
	defer chatUser.RUnlock()
	if !chatUser.set {
		return procOwner()
	}
	return chatUser.o
}

// ResolveChatUser picks who chats run as: this process's user, or, when that is root, the
// sb-chat system user (made here if missing: EnsureChatUser), so an agent is never uid 0 on
// the host's files. Where that user can't be made, chats run as root, still without
// capabilities, and the log says why.
func ResolveChatUser() (uid, gid int) {
	if os.Getuid() != 0 {
		return os.Getuid(), os.Getgid()
	}
	if err := EnsureChatUser(); err != nil {
		log.Printf("chats run as root: %v", err)
		return 0, 0
	}
	u, err := user.Lookup(ChatUserName)
	if err != nil {
		log.Printf("chats run as root: %v", err)
		return 0, 0
	}
	uid, err1 := strconv.Atoi(u.Uid)
	gid, err2 := strconv.Atoi(u.Gid)
	if err1 != nil || err2 != nil || uid == 0 || gid == 0 {
		log.Printf("chats run as root: the %s user is not a plain user (uid %s, gid %s)", ChatUserName, u.Uid, u.Gid)
		return 0, 0
	}
	return uid, gid
}

// EnsureChatUser makes the sb-chat system user (no login, no home, its own group) when it
// isn't there. Only as root. A group of that name left without its user is taken as its
// group; a useradd that failed (the account files are locked while another program changes
// them: a control plane and a machine agent starting together) is tried again.
func EnsureChatUser() error {
	if _, err := user.Lookup(ChatUserName); err == nil {
		return nil
	}
	bin, err := exec.LookPath("useradd")
	if err != nil {
		for _, p := range []string{"/usr/sbin/useradd", "/sbin/useradd"} { // (a service's PATH may be minimal)
			if _, err := os.Stat(p); err == nil {
				bin = p
			}
		}
		if bin == "" {
			return fmt.Errorf("there is no %s user, and no useradd to make it", ChatUserName)
		}
	}
	var last error
	for try := 0; try < ensureUserTries; try++ {
		if try > 0 {
			time.Sleep(ensureUserWait)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		out, err := exec.CommandContext(ctx, bin, chatUserArgs()...).CombinedOutput()
		cancel()
		if _, lerr := user.Lookup(ChatUserName); lerr == nil { // (made, here or meanwhile)
			if err == nil {
				log.Printf("made the %s system user: chats run as it, not as root", ChatUserName)
			}
			return nil
		}
		if err == nil {
			err = errors.New("useradd made no such user")
		}
		last = fmt.Errorf("making the %s user: %v: %s", ChatUserName, err, strings.TrimSpace(string(out)))
	}
	return last
}

// ensureUserTries and ensureUserWait: how often and how far apart useradd is tried (tests
// shorten the wait).
var ensureUserTries, ensureUserWait = 3, 2 * time.Second

// chatUserArgs is useradd's command line for the sb-chat user: a system account with no
// home, no login shell and no password, in a group of its own (the one of its name when that
// is there already: useradd refuses to make a second).
func chatUserArgs() []string {
	args := []string{"--system", "--no-create-home", "--home-dir", "/nonexistent", "--shell", "/usr/sbin/nologin"}
	if _, err := user.LookupGroup(ChatUserName); err == nil {
		args = append(args, "--gid", ChatUserName)
	} else {
		args = append(args, "--user-group")
	}
	return append(args, ChatUserName)
}

// chatIsOther: chats run as another user than this process, so what they write must be
// handed to them and what they read opened to them.
func chatIsOther() bool { return chatTarget() != procOwner() }

// chatOwns hands paths this process just made to o (each one, not what's in it; links are
// not followed). Nothing to do when o is this process's user.
func chatOwns(o Owner, paths ...string) error {
	if o == procOwner() {
		return nil
	}
	for _, p := range paths {
		if err := os.Lchown(p, o.UID, o.GID); err != nil {
			return err
		}
	}
	return nil
}

// chatReads opens directories this process owns for the chat user to read and traverse
// (0755; they sit in this process's own 0700 data or runtime directory, which no other user
// of the computer can enter, and are mounted only into their chats' containers).
func chatReads(dirs ...string) error {
	if !chatIsOther() {
		return nil
	}
	for _, d := range dirs {
		fi, err := os.Lstat(d)
		if err != nil {
			return err
		}
		if !fi.IsDir() {
			return fmt.Errorf("%s is not a directory", d)
		}
		if fi.Mode().Perm() != 0o755 {
			if err := os.Chmod(d, 0o755); err != nil {
				return err
			}
		}
	}
	return nil
}

// mkdirChatReads is os.MkdirAll(dir, 0o700) whose directory the chat user may read
// (chatReads): dir itself, also when it was there (one from before chats had a user of their
// own is 0700 still, and a project whose chats all run on machines never passes
// writeChatFiles here, which opens a chat's), and the parents it made; not parents that
// were there.
func mkdirChatReads(dir string) error {
	dir = filepath.Clean(dir)
	var made []string
	for d := filepath.Dir(dir); ; d = filepath.Dir(d) {
		if _, err := os.Lstat(d); err == nil || d == filepath.Dir(d) {
			break
		}
		made = append(made, d)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return chatReads(append(made, dir)...)
}

// chatOwnsTree hands a tree to o, once per owner: the files a chat (or its git) made while
// chats ran as another user (root, on a root install before sb-chat). A marker beside the tree
// records whom it was handed to, so the walk happens again only when that changes. Only what
// this process's user, root or the marker's previous owner owns is changed (nothing another
// user put there: a container's own uids), and the walk can't leave the tree (ownTree).
func chatOwnsTree(o Owner, dir, marker string) error {
	prev, done := readMarker(marker)
	if done == o || o == procOwner() && !done.set() {
		return nil
	}
	if err := ownTree(dir, o, prev); err != nil {
		return err
	}
	return writeMarker(marker, o)
}

func (o Owner) set() bool { return o != Owner{-1, -1} }

// readMarker is a tree's handed-over marker: its owner (Owner{-1,-1}: none), and that
// owner's uid as a previous owner whose files may be taken over (-1: none).
func readMarker(marker string) (prev int, o Owner) {
	o = Owner{-1, -1}
	b, err := os.ReadFile(marker)
	if err != nil {
		return -1, o
	}
	u, g, ok := strings.Cut(strings.TrimSpace(string(b)), ":")
	uid, err1 := strconv.Atoi(u)
	gid, err2 := strconv.Atoi(g)
	if !ok || err1 != nil || err2 != nil || uid < 0 || gid < 0 {
		return -1, o
	}
	return uid, Owner{uid, gid}
}

func writeMarker(marker string, o Owner) error {
	return os.WriteFile(marker, []byte(o.Flag()+"\n"), 0o600)
}

// ownTreeHook, when set (by a test), is called before each entry is handed over.
var ownTreeHook func(rel string)

// ownTree hands what this process's user, root or prev (-1: none) owns in dir to o. The walk
// goes through an os.Root of dir: a chat that swaps a directory for a link while it runs can't
// lead it outside the tree, and links are changed themselves, never followed. It stays on
// dir's filesystem.
func ownTree(dir string, o Owner, prev int) error {
	top, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !top.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	dev := top.Sys().(*syscall.Stat_t).Dev
	me := os.Getuid()
	take := func(name string, fi fs.FileInfo) error {
		if ownTreeHook != nil {
			ownTreeHook(name)
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			return nil
		}
		if u := int(st.Uid); u != me && u != 0 && u != prev || int(st.Uid) == o.UID && int(st.Gid) == o.GID {
			return nil // (another user's, a container's own uid; or already o's)
		}
		if err := root.Lchown(name, o.UID, o.GID); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	var walk func(rel string) error
	walk = func(rel string) error {
		f, err := root.Open(rel)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) { // (gone meanwhile)
				return nil
			}
			return err
		}
		names, err := f.Readdirnames(-1)
		f.Close()
		if err != nil {
			return err
		}
		for _, n := range names {
			p := filepath.Join(rel, n)
			fi, err := root.Lstat(p)
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				return err
			}
			if fi.IsDir() {
				if fi.Sys().(*syscall.Stat_t).Dev != dev {
					continue // (a mount inside: not ours to change)
				}
				if err := walk(p); err != nil {
					return err
				}
			}
			if err := take(p, fi); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk("."); err != nil {
		return err
	}
	return take(".", top)
}

// chatReadsTree opens a tree this process writes and chats only read (a project's memory)
// to the chat user: its directories become 0755 (chatReads); files are written 0644.
func chatReadsTree(dir string) error {
	if !chatIsOther() {
		return nil
	}
	me := os.Getuid()
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !d.IsDir() {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != me || fi.Mode().Perm() == 0o755 {
			return nil
		}
		return os.Chmod(p, 0o755)
	})
}

// projectOwner is who a project's chats, and the git containers in its copies of the
// repositories, run as on this host: the chat user once the project's files were handed to
// it (ClaimProject's marker beside reposDir; a project that has no copies yet is the chat
// user's), and before that whoever owns reposDir (this process's user, root on an older root
// install, as its chats ran then).
func projectOwner(reposDir string) Owner {
	o := chatTarget()
	if o == procOwner() {
		return o
	}
	if _, m := readMarker(reposDir + ".owner"); m == o {
		return o
	}
	fi, err := os.Lstat(reposDir)
	if errors.Is(err, fs.ErrNotExist) {
		return o
	}
	if err != nil {
		return procOwner()
	}
	st := fi.Sys().(*syscall.Stat_t)
	if old := (Owner{int(st.Uid), int(st.Gid)}); old == procOwner() || old.UID == 0 {
		return old
	}
	return o
}

// claims keeps ClaimProject's checks and walks one at a time per project, and counts the
// starts under way that run as a project's older user (their containers aren't there yet for
// projectRunsOther to see) and the git containers that do (gitRuns).
var claims = struct {
	sync.Mutex
	locks   map[string]*sync.Mutex
	pending map[string]int
}{locks: map[string]*sync.Mutex{}, pending: map[string]int{}}

func claimLock(reposDir string) *sync.Mutex {
	claims.Lock()
	defer claims.Unlock()
	l := claims.locks[reposDir]
	if l == nil {
		l = &sync.Mutex{}
		claims.locks[reposDir] = l
	}
	return l
}

// ClaimProject hands a project's shared files on this host (reposDir, its copies of the
// repositories, and the other trees in dirs: its package caches) to the chat user, when they
// are still another user's (an older root install's) and none of the project's containers
// that run as that user is up or starting (othersRunning): a chat starting meanwhile runs as
// them too, so a busy older chat of the project never finds its files taken away. It answers
// who the starting chat runs as, and done, to call once its container was made (or its
// start failed).
func ClaimProject(reposDir string, dirs []string, othersRunning func() (bool, error)) (o Owner, done func(), err error) {
	reposDir = filepath.Clean(reposDir)
	l := claimLock(reposDir)
	l.Lock()
	defer l.Unlock()
	done = func() {}
	o = chatTarget()
	cur := projectOwner(reposDir)
	if cur == o {
		if o != procOwner() {
			if err := mkdirChatReads(reposDir); err != nil {
				return o, done, err
			}
			if _, m := readMarker(reposDir + ".owner"); m != o {
				if err := writeMarker(reposDir+".owner", o); err != nil {
					return o, done, err
				}
			}
		}
		return o, done, nil
	}
	claims.Lock()
	starting := claims.pending[reposDir] > 0
	claims.Unlock()
	busy, err := othersRunning()
	if err == nil && !busy && !starting {
		// The copies go last: their marker is what says the project was handed over
		// (projectOwner), so a hand-over cut short (an error, a crash) is done again from
		// the start, not taken for done with the caches still the old user's.
		for _, d := range append(slices.Clone(dirs), reposDir) {
			if err = chatOwnsTree(o, d, d+".owner"); err != nil {
				err = fmt.Errorf("handing %s to the chats' user: %v", d, err)
				break
			}
		}
		if err == nil {
			if err = chatReads(reposDir); err == nil {
				log.Printf("%s: handed to uid %d (the chats' user)", reposDir, o.UID)
				return o, done, nil
			}
		}
	}
	if err != nil {
		return cur, done, err
	}
	return cur, claimPending(reposDir), nil
}

// threadOwner is who a chat's container runs as: the owner of its workspace, handed to the
// project's owner when the chat started (this process's user or root otherwise: as it ran
// before).
func threadOwner(work string) Owner {
	fi, err := os.Lstat(work)
	if err != nil {
		return chatTarget()
	}
	st := fi.Sys().(*syscall.Stat_t)
	// (uid 0 only where this process is root: elsewhere a workspace Docker made as root is
	// no reason to run anything as root, and couldn't be handed sockets anyway)
	if o := (Owner{int(st.Uid), int(st.Gid)}); o == chatTarget() || o == procOwner() || o.UID == 0 && os.Getuid() == 0 {
		return o
	}
	return chatTarget()
}

// gitRuns is who a git container over a project's copies of the repositories runs as
// (projectOwner), and done, to call when it ended. It waits for a hand-over of the project
// under way, and one that runs as the project's older user holds the next hand-over off
// until it ended (as an older chat's start does: ClaimProject), so what it writes isn't
// left behind as the old user's in a tree already handed over.
func gitRuns(reposDir string) (o Owner, done func()) {
	if !chatIsOther() {
		return procOwner(), func() {}
	}
	reposDir = filepath.Clean(reposDir)
	l := claimLock(reposDir)
	l.Lock()
	defer l.Unlock()
	if o = projectOwner(reposDir); o == chatTarget() {
		return o, func() {}
	}
	return o, claimPending(reposDir)
}

// claimPending counts one more start or git container that runs as a project's older user;
// the function it returns takes it off again (once).
func claimPending(reposDir string) func() {
	claims.Lock()
	claims.pending[reposDir]++
	claims.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			claims.Lock()
			if claims.pending[reposDir]--; claims.pending[reposDir] <= 0 {
				delete(claims.pending, reposDir)
			}
			claims.Unlock()
		})
	}
}

// ThreadOwner and ProjectOwner are threadOwner and projectOwner, for the machine agent.
func ThreadOwner(work string) Owner      { return threadOwner(work) }
func ProjectOwner(reposDir string) Owner { return projectOwner(reposDir) }

// ChatOwns, ChatReads, ChatOwnsTree, MkdirChatReads and ChatReadsTree are chatOwns,
// chatReads, chatOwnsTree, mkdirChatReads and chatReadsTree for the machine agent.
func ChatOwns(o Owner, paths ...string) error        { return chatOwns(o, paths...) }
func ChatReads(dirs ...string) error                 { return chatReads(dirs...) }
func ChatOwnsTree(o Owner, dir, marker string) error { return chatOwnsTree(o, dir, marker) }
func MkdirChatReads(dir string) error                { return mkdirChatReads(dir) }
func ChatReadsTree(dir string) error                 { return chatReadsTree(dir) }
