package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A chat's container is found by its labels, never by its name alone: another control plane
// on the same Docker (a test restore of a backup, a second server) has the same chat ids,
// and a machine agent on this computer runs containers for the same chats. Each host labels
// its own: switchboard.host is "local@<instance>" for a control plane (its instance id, a
// new one for a restored server) and "machine:<id>" for a machine agent. A host stops,
// removes, reuses or names a container only when the label is its own.

// validThreadID: a chat id as Switchboard makes them (a label's value names directories).
func validThreadID(s string) bool { return threadIDRe.MatchString(s) }

var threadIDRe = lazyRegexp(`^[A-Za-z0-9_]{3,40}$`)

// chatBox is one container labelled for a chat.
type chatBox struct{ ID, Name, Host, State string }

// chatBoxes lists the containers labelled for a chat, on any host.
func chatBoxes(ctx context.Context, threadID string) ([]chatBox, error) {
	out, err := docker(ctx, "ps", "-a", "--filter", "label=switchboard.thread="+threadID,
		"--format", `{{.ID}}|{{.Names}}|{{.Label "switchboard.host"}}|{{.State}}`)
	if err != nil {
		return nil, err
	}
	var boxes []chatBox
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Split(strings.TrimSpace(line), "|"); len(f) == 4 && f[0] != "" {
			boxes = append(boxes, chatBox{ID: f[0], Name: f[1], Host: f[2], State: f[3]})
		}
	}
	return boxes, nil
}

// owns says whether a container is host's. A host also owns one labelled as its containers
// were before (legacyHost) when its /work is this chat's workspace here (work): another
// control plane's, or a twin machine agent's, mounts its own data directory.
func owns(ctx context.Context, b chatBox, host, work string) bool {
	if b.Host == host {
		return true
	}
	if !legacyHost(b.Host, host) || work == "" {
		return false
	}
	src, err := docker(ctx, "container", "inspect", "-f", `{{range .Mounts}}{{if eq .Destination "/work"}}{{.Source}}{{end}}{{end}}`, b.ID)
	return err == nil && src != "" && samePath(src, work)
}

// legacyHost: label is how host's containers were labelled before hosts were labelled per
// instance: "local" or none for a control plane ("local@<instance>"), "machine:<id>" for a
// machine agent ("machine:<id>@<instance>").
func legacyHost(label, host string) bool {
	if strings.HasPrefix(host, store.LocalMachine+"@") {
		return label == "" || label == store.LocalMachine
	}
	if id, _, ok := strings.Cut(host, "@"); ok && strings.HasPrefix(host, "machine:") {
		return label == id
	}
	return false
}

// chatWork is a chat's workspace in a data directory (a control plane's and a machine
// agent's both keep it at threads/<chat>/work); "" for no data directory.
func chatWork(dataDir, threadID string) string {
	if dataDir == "" {
		return ""
	}
	return filepath.Join(dataDir, "threads", threadID, "work")
}

// hostBox is one of host's chat containers, with the runner version it was started with.
type hostBox struct {
	chatBox
	Thread, Runner, Image string
	Project, User         string // its project, and who it runs as (switchboard.user; "": from before that label)
}

// hostChats lists host's chat containers (all: stopped ones too). One labelled as host's
// were before (legacyHost) counts only when it mounts its chat's workspace in dataDir (owns).
func hostChats(ctx context.Context, host, dataDir string, all bool) ([]hostBox, error) {
	args := []string{"ps"}
	if all {
		args = append(args, "-a")
	}
	out, err := docker(ctx, append(args, "--filter", "label=switchboard=1", "--format",
		`{{.ID}}|{{.Names}}|{{.Label "switchboard.host"}}|{{.State}}|{{.Label "switchboard.thread"}}|{{.Label "switchboard.runner"}}|{{.Label "switchboard.image"}}|{{.Label "switchboard.project"}}|{{.Label "switchboard.user"}}`)...)
	if err != nil {
		return nil, err
	}
	var boxes []hostBox
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(strings.TrimSpace(line), "|")
		if len(f) != 9 || f[0] == "" || !validThreadID(f[4]) {
			continue
		}
		b := hostBox{chatBox: chatBox{ID: f[0], Name: f[1], Host: f[2], State: f[3]}, Thread: f[4], Runner: f[5], Image: f[6], Project: f[7], User: f[8]}
		if owns(ctx, b.chatBox, host, chatWork(dataDir, b.Thread)) {
			boxes = append(boxes, b)
		}
	}
	return boxes, nil
}

// samePath: two spellings of one directory (links resolved where they exist).
func samePath(a, b string) bool {
	real := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		return filepath.Clean(p)
	}
	return real(a) == real(b)
}

// ownChatBoxes is host's containers of a chat (one, normally).
func ownChatBoxes(ctx context.Context, threadID, host, work string) ([]chatBox, error) {
	boxes, err := chatBoxes(ctx, threadID)
	if err != nil {
		return nil, err
	}
	var own []chatBox
	for _, b := range boxes {
		if owns(ctx, b, host, work) {
			own = append(own, b)
		}
	}
	return own, nil
}

// removeChatContainer removes host's container of a chat, and no other host's. An error
// means Docker couldn't say which containers there are (a start then stops rather than
// running a second container beside one it couldn't see).
func removeChatContainer(ctx context.Context, threadID, host, work string) error {
	own, err := ownChatBoxes(ctx, threadID, host, work)
	if err != nil {
		return err
	}
	ids := []string{"rm", "-f"}
	for _, b := range own {
		ids = append(ids, b.ID)
	}
	if len(ids) > 2 {
		_, err = docker(ctx, ids...)
	}
	return err
}

// chatExit is how host's exited container of a chat ended: its exit code, whether it ran out
// of memory, and its last 50 lines of output (ok: there was one).
func chatExit(ctx context.Context, threadID, host, work string) (code string, oom bool, tail string, ok bool) {
	own, _ := ownChatBoxes(ctx, threadID, host, work)
	for _, b := range own {
		if b.State != "exited" && b.State != "dead" {
			continue
		}
		st, err := docker(ctx, "container", "inspect", "-f", "{{.State.ExitCode}}|{{.State.OOMKilled}}", b.ID)
		if err != nil {
			continue
		}
		code, o, _ := strings.Cut(st, "|")
		cmd := exec.CommandContext(ctx, "docker", "logs", "--tail", "50", b.ID)
		out, _ := cmd.CombinedOutput() // (its output and errors, interleaved)
		tail := strings.TrimSpace(string(out))
		if len(tail) > 8000 { // (its last lines are what tell)
			tail = tail[len(tail)-8000:]
		}
		return code, o == "true", tail, true
	}
	return "", false, "", false
}

// chatRunning tells whether host's container of a chat runs.
func chatRunning(ctx context.Context, threadID, host, work string) bool {
	own, _ := ownChatBoxes(ctx, threadID, host, work)
	for _, b := range own {
		if b.State == "running" {
			return true
		}
	}
	return false
}

// chatContainerName names host's new container of a chat: sb-<thread>, unless a container of
// another host has that name; then sb-<thread>-<host's suffix>. (Remove host's own first.)
func chatContainerName(ctx context.Context, threadID, host string) string {
	sum := sha256.Sum256([]byte(host))
	plain, own := containerName(threadID), containerName(threadID)+"-"+hex.EncodeToString(sum[:4])
	label, err := docker(ctx, "container", "inspect", "-f", `{{index .Config.Labels "switchboard.host"}}`, plain)
	if err != nil || label == host { // free (or still ours: docker run then says why it can't)
		return plain
	}
	return own
}

// Exported for the machine agent.

func RemoveChatContainer(ctx context.Context, threadID, host, work string) error {
	return removeChatContainer(ctx, threadID, host, work)
}
func ChatContainerName(ctx context.Context, threadID, host string) string {
	return chatContainerName(ctx, threadID, host)
}

// projectRunsOther: a running container of the project on host, other than chat except's,
// runs as another user than o (one from before the switchboard.user label counts: it ran as
// this process's user). Its files stay that user's meanwhile (ClaimProject).
func projectRunsOther(ctx context.Context, host, dataDir, projectID, except string, o Owner) (bool, error) {
	boxes, err := hostChats(ctx, host, dataDir, false)
	if err != nil {
		return false, err
	}
	for _, b := range boxes {
		if b.Project == projectID && b.Thread != except && b.User != o.Flag() {
			return true, nil
		}
	}
	return false, nil
}

// retireOlder removes a chat's running container on host when it runs as another user than
// o. For a chat that is starting, before its project's files are handed to o (ClaimProject):
// its container is replaced anyway, but one of an older runner is still up then, with
// whatever the agent left running in it, and what that wrote while the files changed hands
// would stay its old user's in a tree taken for handed over.
func retireOlder(ctx context.Context, host, dataDir, threadID string, o Owner) error {
	boxes, err := hostChats(ctx, host, dataDir, false)
	if err != nil {
		return err
	}
	for _, b := range boxes {
		if b.Thread == threadID && b.User != o.Flag() {
			return removeChatContainer(ctx, threadID, host, chatWork(dataDir, threadID))
		}
	}
	return nil
}

// ProjectRunsOther is projectRunsOther, for the machine agent.
func ProjectRunsOther(ctx context.Context, host, dataDir, projectID, except string, o Owner) (bool, error) {
	return projectRunsOther(ctx, host, dataDir, projectID, except, o)
}
