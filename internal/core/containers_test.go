package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/backup"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// runAs starts a chat container as a host would (its labels and mounts), on the fake Docker.
func runAs(t *testing.T, host, threadID, projectID, work, name string) {
	t.Helper()
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	paths := ChatPaths{Work: work, Home: "/h", Cfg: "/c", Sock: "/s", Runner: "/r", Memory: "/m", Repos: "/R", Upstream: "/U", Secrets: "/S", EnvFile: "/e", Identity: "/i", Container: name}
	if _, err := docker(context.Background(), containerArgs(&ChatSpec{ThreadID: threadID, ProjectID: projectID}, paths, host, "switchboard/base:test", 1, 1)...); err != nil {
		t.Fatal(err)
	}
}

// A test restore of a backup on the same computer: the restored server (B) has the original's
// (A's) chat and project ids, on the same Docker. B gets a new instance id, and never stops,
// removes, reuses or prunes what A runs: its own container of a chat gets another name, and
// A carries on (and still manages its own).
func TestRestoredServerLeavesTheOriginalsContainers(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	fake := installFakeDocker(t)
	ctx := context.Background()
	src := t.TempDir()
	a, st := plane(t, src)
	p := populate(t, a, st)
	aWork := func(id string) string { return filepath.Join(a.threadDir(id), "work") }
	runAs(t, a.hostLabel(), p.chat, p.project, aWork(p.chat), "")
	runAs(t, a.hostLabel(), p.helper, p.project, aWork(p.helper), "")

	// back up A and restore it as B, which starts while A still runs
	key := backup.NewKey()
	var buf bytes.Buffer
	if _, err := a.WriteBackup(ctx, &buf, key, time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "restored")
	vf, err := a.VaultExport()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RestoreArchive(bytes.NewReader(buf.Bytes()), key, dst, RestoreVault{Raw: []byte(vf.Keys[0].Key)}); err != nil {
		t.Fatal(err)
	}
	if _, err := SwapRestored(dst); err != nil {
		t.Fatal(err)
	}
	b, _ := plane(t, dst)
	if b.instance == a.instance || b.hostLabel() == a.hostLabel() {
		t.Fatalf("the restored server has the original's instance id %s", a.instance)
	}
	b.AfterRestore() // as swbctl serve does on its first start
	b.Restore()
	fake.update(func(s *fakeState) { // the base image the lean main chat runs on
		s.Images = append(s.Images, fakeImage{Ref: b.images.BaseTag(), Labels: map[string]string{"switchboard": "1"}})
	})

	aStill := func(when string) {
		t.Helper()
		for _, id := range []string{p.chat, p.helper} {
			c := fake.box(containerName(id))
			if c == nil || c.Labels["switchboard.host"] != a.hostLabel() || c.State != "running" {
				t.Fatalf("%s: the original's container of %s went or changed: %+v", when, id, c)
			}
		}
	}
	aStill("after the restored server's first start")

	// B starts the main chat: its own container, under a name of its own
	if err := b.startContainer(context.Background(), p.chat, false); err != nil {
		t.Fatal(err)
	}
	aStill("after B started the chat")
	var mine *fakeBox
	for _, c := range fake.state().Boxes {
		if c.Labels["switchboard.thread"] == p.chat && c.Labels["switchboard.host"] == b.hostLabel() {
			mine = &c
		}
	}
	if mine == nil || mine.Name == containerName(p.chat) || !strings.HasPrefix(mine.Name, containerName(p.chat)+"-") {
		t.Fatalf("B's container of the chat: %+v", mine)
	}
	if !slicesHas(mine.Mounts, filepath.Join(b.threadDir(p.chat), "work")) {
		t.Errorf("B's container doesn't mount B's workspace: %+v", mine.Mounts)
	}
	rt, _ := b.runtime(p.chat)
	if !b.containerRunning(rt) {
		t.Error("B doesn't see its own container running")
	}
	// starting again replaces B's container only
	if err := b.startContainer(context.Background(), p.chat, false); err != nil {
		t.Fatal(err)
	}
	aStill("after B restarted the chat")
	n := 0
	for _, c := range fake.state().Boxes {
		if c.Labels["switchboard.host"] == b.hostLabel() {
			n++
		}
	}
	if n != 1 {
		t.Errorf("B has %d containers of the chat, want 1", n)
	}

	// stopping (as idle stops, marking done and the finished-chat sweep do) and the sweep for
	// deleted chats' containers leave A's alone
	b.StopContainer(p.chat)
	b.StopContainer(p.helper)
	runAs(t, b.hostLabel(), "t_deletedinb", p.project, filepath.Join(b.threadDir("t_deletedinb"), "work"), "")
	runAs(t, a.hostLabel(), "t_onlyina", p.project, aWork("t_onlyina"), "")
	b.removeStrayContainers()
	aStill("after B stopped the chats")
	if fake.box(containerName("t_deletedinb")) != nil {
		t.Error("B's container of a chat it doesn't have stays")
	}
	if fake.box(containerName("t_onlyina")) == nil {
		t.Error("B removed the original's container of a chat it doesn't know")
	}
	for _, c := range fake.state().Boxes {
		if c.Labels["switchboard.host"] == b.hostLabel() {
			t.Errorf("B's container stays after it stopped: %+v", c)
		}
	}
	if rt, _ := b.runtime(p.helper); b.containerRunning(rt) {
		t.Error("B takes the original's container for its own")
	}

	// A still manages its own
	if rt, _ := a.runtime(p.chat); !a.containerRunning(rt) {
		t.Error("the original doesn't see its container running")
	}
	a.StopContainer(p.chat)
	if fake.box(containerName(p.chat)) != nil {
		t.Error("the original couldn't stop its own container")
	}
}

func slicesHas(ms []fakeMount, src string) bool {
	for _, m := range ms {
		if m.Destination == "/work" && m.Source == src {
			return true
		}
	}
	return false
}

// A container from before containers were labelled per server ("local") is this server's
// only when it mounts this server's workspace of the chat. A machine agent on the same
// Docker and the control plane leave each other's containers of a chat alone.
func TestLegacyAndMachineContainers(t *testing.T) {
	fake := installFakeDocker(t)
	e := newTestEngine(t)
	ctx := context.Background()
	work := func(id string) string { return filepath.Join(e.threadDir(id), "work") }
	runAs(t, store.LocalMachine, "t_legacymine", "pj_x", work("t_legacymine"), "")
	runAs(t, store.LocalMachine, "t_legacyother", "pj_x", filepath.Join(t.TempDir(), "elsewhere", "work"), "")
	if rt, _ := e.runtime("t_legacymine"); !e.containerRunning(rt) {
		t.Error("its own container from before isn't seen running")
	}
	if rt, _ := e.runtime("t_legacyother"); e.containerRunning(rt) {
		t.Error("another server's container from before is taken for its own")
	}
	e.StopContainer("t_legacymine")
	e.StopContainer("t_legacyother")
	if fake.box("sb-t_legacymine") != nil || fake.box("sb-t_legacyother") == nil {
		t.Errorf("legacy containers: %+v", fake.state().Boxes)
	}

	// its workspace reached through a link (a moved data directory): still its own
	real := filepath.Join(t.TempDir(), "real-work")
	runAs(t, store.LocalMachine, "t_linked", "pj_x", real, "")
	_ = os.MkdirAll(e.threadDir("t_linked"), 0o700)
	if err := os.Symlink(real, work("t_linked")); err != nil {
		t.Fatal(err)
	}
	e.StopContainer("t_linked")
	if fake.box("sb-t_linked") != nil {
		t.Error("its own container from before, through a linked workspace, stays")
	}

	// a machine agent here runs a chat whose old container the control plane still has
	runAs(t, e.hostLabel(), "t_moved", "pj_x", work("t_moved"), "")
	machine, mwork := "machine:mc_1", filepath.Join(t.TempDir(), "machine", "threads", "t_moved", "work")
	if name := chatContainerName(ctx, "t_moved", machine); name == "sb-t_moved" || !strings.HasPrefix(name, "sb-t_moved-") {
		t.Errorf("the machine's name for its container: %q", name)
	} else {
		runAs(t, machine, "t_moved", "pj_x", mwork, name)
	}
	removeChatContainer(ctx, "t_moved", machine, mwork)
	if fake.box("sb-t_moved") == nil {
		t.Error("the machine agent removed the control plane's container")
	}
	runAs(t, machine, "t_moved", "pj_x", mwork, chatContainerName(ctx, "t_moved", machine))
	e.StopContainer("t_moved")
	if fake.box("sb-t_moved") != nil {
		t.Error("the control plane didn't remove its own container")
	}
	if n := len(fake.state().Boxes); n != 2 { // the machine's, and the other server's from before
		t.Errorf("the machine's container went too: %+v", fake.state().Boxes)
	}
	// with the plain name free again, a new container takes it
	if name := chatContainerName(ctx, "t_fresh", e.hostLabel()); name != "sb-t_fresh" {
		t.Errorf("a new chat's container is named %q", name)
	}
}

// Project images carry their builder's host label; a server prunes only its own (the same
// project id on another server of this Docker is another project's image).
func TestPruneOnlyOwnProjectImages(t *testing.T) {
	fake := installFakeDocker(t)
	repo := "switchboard/p-pj_shared"
	fake.update(func(s *fakeState) {
		for tag, owner := range map[string]string{"aaaaaaaaaaaa": "local@aaaa", "bbbbbbbbbbbb": "local@bbbb", "cccccccccccc": "", "dddddddddddd": "local@bbbb"} {
			labels := map[string]string{"switchboard": "1"}
			if owner != "" {
				labels["switchboard.host"] = owner
			}
			s.Images = append(s.Images, fakeImage{Ref: repo + ":" + tag, Labels: labels})
		}
	})
	pruneImages(repo, repo+":dddddddddddd", "local@bbbb")
	var left []string
	for _, im := range fake.state().Images {
		left = append(left, strings.TrimPrefix(im.Ref, repo+":"))
	}
	if strings.Join(left, ",") != strings.Join(without([]string{"aaaaaaaaaaaa", "cccccccccccc", "dddddddddddd"}, left), ",") || len(left) != 3 {
		t.Errorf("images left: %v (want the other server's, the unlabelled and the kept one)", left)
	}

	// a project build labels its image with the builder's owner
	b := &ImageBuilder{ImagesDir: "../../images", WorkDir: t.TempDir(), SecretDir: t.TempDir(), Owner: func() string { return "local@bbbb" }}
	fake.update(func(s *fakeState) { s.Images = append(s.Images, fakeImage{Ref: b.BaseTag()}) })
	res, err := b.Project(context.Background(), ImageRequest{ProjectID: "pj_shared", Bootstrap: "true"}, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	for _, im := range fake.state().Images {
		if im.Ref == res.Tag && im.Labels["switchboard.host"] != "local@bbbb" {
			t.Errorf("the project image isn't labelled with its owner: %+v", im)
		}
	}
}

// without returns want, in the order the items appear in got (a set comparison).
func without(want, got []string) []string {
	var out []string
	for _, g := range got {
		for _, w := range want {
			if g == w {
				out = append(out, g)
			}
		}
	}
	return out
}

// A container from before containers were labelled per server counts as this server's while
// it runs, and goes with its deleted chat, only when it mounts this server's workspace of
// the chat; another server's from before (its own data directory) is never counted or swept.
func TestLegacyContainersNeedTheirWorkspace(t *testing.T) {
	fake := installFakeDocker(t)
	e := newTestEngine(t)
	ctx := context.Background()
	work := func(id string) string { return filepath.Join(e.threadDir(id), "work") }
	runAs(t, store.LocalMachine, "t_legacymine", "pj_x", work("t_legacymine"), "")
	runAs(t, "", "t_unlabelled", "pj_x", work("t_unlabelled"), "")
	runAs(t, store.LocalMachine, "t_legacyother", "pj_x", filepath.Join(t.TempDir(), "elsewhere", "work"), "")
	running, err := e.runningContainers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !running["t_legacymine"] || !running["t_unlabelled"] || running["t_legacyother"] {
		t.Errorf("running: %v (want its own from before only)", running)
	}
	// none of the chats exist here: its own from before are deleted chats' and go, even with
	// their workspace gone already
	_ = os.RemoveAll(e.threadDir("t_unlabelled"))
	e.removeStrayContainers()
	if fake.box("sb-t_legacymine") != nil || fake.box("sb-t_unlabelled") != nil {
		t.Error("its own container from before, of a deleted chat, stays")
	}
	if fake.box("sb-t_legacyother") == nil {
		t.Error("another server's container from before was removed")
	}
}

// A machine agent labels its containers with its instance too: a twin agent with the same
// machine id (a copied data directory) on the same Docker never takes the other's
// containers, and one labelled the old way ("machine:<id>") is an agent's only when it
// mounts that agent's workspace of the chat.
func TestMachineContainersCarryTheirInstance(t *testing.T) {
	installFakeDocker(t)
	ctx := context.Background()
	dirA, dirB := t.TempDir(), t.TempDir()
	hostA, hostB := "machine:mc_1@aaaaaaaaaaaaaaaa", "machine:mc_1@bbbbbbbbbbbbbbbb"
	runAs(t, hostA, "t_ofa", "pj_x", chatWork(dirA, "t_ofa"), "sb-t_ofa")
	runAs(t, hostB, "t_ofb", "pj_x", chatWork(dirB, "t_ofb"), "sb-t_ofb")
	runAs(t, "machine:mc_1", "t_olda", "pj_x", chatWork(dirA, "t_olda"), "sb-t_olda")
	runAs(t, "machine:mc_2", "t_other", "pj_x", chatWork(dirA, "t_other"), "sb-t_other")
	a, err := runningChats(ctx, hostA, dirA)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := runningChats(ctx, hostB, dirB)
	if len(a) != 2 || !a["t_ofa"] || !a["t_olda"] {
		t.Errorf("agent A runs %v (want its own, and its own from before)", a)
	}
	if len(b) != 1 || !b["t_ofb"] {
		t.Errorf("agent B runs %v (want only its own)", b)
	}
	all, _ := HostContainers(ctx, hostB, dirB)
	if len(all) != 1 {
		t.Errorf("agent B's containers: %v", all)
	}
}

// The hourly sweep keeps the image for its current script and base of each project whose chats
// run here, and removes this server's others: an earlier script's, a project now without a
// script's, and the current image of a project whose chats run on other machines only (they
// build their own). Bases stay (another version on this Docker may build on one: they go when
// a new base is built).
func TestSweepImagesKeepsOnlyCurrent(t *testing.T) {
	fake := installFakeDocker(t)
	e := newTestEngine(t)
	owner := e.hostLabel()
	base := e.images.BaseTag()
	withScript := &store.Project{Name: "a", Bootstrap: "apt-get install -y x"}
	without := &store.Project{Name: "b"}
	elsewhere := &store.Project{Name: "c", Bootstrap: "apt-get install -y y"}
	_ = e.st.CreateProject(withScript)
	_ = e.st.CreateProject(without)
	_ = e.st.CreateProject(elsewhere)
	_ = e.st.PutSecret(withScript.ID, "NPM_TOKEN", "v1", "build") // (its mark is in the tag)
	e.markWarm(store.LocalMachine, withScript)                    // a chat of it ran here
	sum := sha256.Sum256([]byte(base))
	baseID := "sha256:" + hex.EncodeToString(sum[:])
	current := "switchboard/p-" + withScript.ID + ":" + projectImageHash(baseID, withScript.Bootstrap, []string{"NPM_TOKEN"}, e.imageMark(withScript))
	elsewhereCurrent := "switchboard/p-" + elsewhere.ID + ":" + projectImageHash(baseID, elsewhere.Bootstrap, nil, "")
	if got, _ := e.projectImageTag(withScript, baseID); got != current {
		t.Fatalf("the current tag %q, want %q", got, current)
	}
	mine := map[string]string{"switchboard": "1", "switchboard.host": owner}
	fake.update(func(s *fakeState) {
		s.Images = append(s.Images,
			fakeImage{Ref: base, Labels: map[string]string{"switchboard": "1"}},
			fakeImage{Ref: "switchboard/base:aaaaaaaaaaaa", Labels: map[string]string{"switchboard": "1"}}, // an old base
			fakeImage{Ref: current, Labels: mine},
			fakeImage{Ref: "switchboard/p-" + withScript.ID + ":bbbbbbbbbbbb", Labels: mine}, // an earlier script
			fakeImage{Ref: "switchboard/p-" + without.ID + ":cccccccccccc", Labels: mine},    // it has no script now
			fakeImage{Ref: "switchboard/p-" + without.ID + ":dddddddddddd", Labels: map[string]string{"switchboard": "1", "switchboard.host": "local@other"}},
			fakeImage{Ref: elsewhereCurrent, Labels: mine}, // its chats run on other machines only
		)
	})
	e.sweepImagesNow(context.Background())
	var left []string
	for _, im := range fake.state().Images {
		left = append(left, im.Ref)
	}
	slices.Sort(left)
	want := []string{base, "switchboard/base:aaaaaaaaaaaa", current, "switchboard/p-" + without.ID + ":dddddddddddd"}
	slices.Sort(want)
	if !slices.Equal(left, want) {
		t.Errorf("left %v, want %v", left, want)
	}
}
