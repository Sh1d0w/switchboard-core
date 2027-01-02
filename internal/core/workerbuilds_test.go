package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The mark changes with a build secret's value and with the Rebuild count, stays put
// otherwise, depends on the server's key, and says nothing of the values (not even a plain
// hash of them).
func TestImageMarkOf(t *testing.T) {
	key := []byte(strings.Repeat("k", 32))
	if got := imageMarkOf(key, nil, 0); got != "" {
		t.Fatalf("no secrets, no Rebuild: %q", got)
	}
	one := imageMarkOf(key, map[string]string{"NPM_TOKEN": "abc"}, 0)
	if one == "" || one != imageMarkOf(key, map[string]string{"NPM_TOKEN": "abc"}, 0) {
		t.Fatalf("not stable: %q", one)
	}
	for name, other := range map[string]string{
		"another value":   imageMarkOf(key, map[string]string{"NPM_TOKEN": "abd"}, 0),
		"a Rebuild":       imageMarkOf(key, map[string]string{"NPM_TOKEN": "abc"}, 1),
		"another key":     imageMarkOf([]byte(strings.Repeat("x", 32)), map[string]string{"NPM_TOKEN": "abc"}, 0),
		"another secret":  imageMarkOf(key, map[string]string{"NPM_TOKEN": "abc", "PIP": ""}, 0),
		"moved character": imageMarkOf(key, map[string]string{"NPM_TOKE": "Nabc"}, 0),
	} {
		if other == one {
			t.Errorf("%s: the mark didn't change", name)
		}
	}
	if imageMarkOf(key, nil, 1) == "" {
		t.Error("a Rebuild without secrets has no mark")
	}
	for _, v := range []string{"abc", "NPM_TOKEN=abc"} {
		sum := sha256.Sum256([]byte(v))
		if plain := hex.EncodeToString(sum[:]); strings.Contains(one, "abc") || strings.Contains(plain, one) {
			t.Errorf("the mark %q shows the value or its plain hash", one)
		}
	}
}

// A project's mark (and so its image key, the tag a build gives it and the containers' label)
// changes with a build secret's value and with Rebuild, not with a chat secret; the key that
// makes it is kept in the settings.
func TestImageKeyFollowsSecretsAndRebuild(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "p", Bootstrap: "apt-get install -y jq\n"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	chat := &store.Thread{ProjectID: p.ID, Kind: "chat"}
	_ = e.st.CreateThread(chat)
	if e.imageMark(p) != "" {
		t.Fatal("a mark without secrets or a Rebuild")
	}
	k0, m0 := e.imageKey(p), e.buildMark(chat, p)
	_ = e.st.PutSecret(p.ID, "CHAT_ONLY", "x", "chat")
	if e.imageKey(p) != k0 {
		t.Fatal("a chat secret changed the image")
	}
	_ = e.st.PutSecret(p.ID, "NPM_TOKEN", "first", "build")
	k1 := e.imageKey(p)
	_ = e.st.PutSecret(p.ID, "NPM_TOKEN", "second", "build")
	k2 := e.imageKey(p)
	if k1 == k0 || k2 == k1 || e.buildMark(chat, p) == m0 {
		t.Fatalf("a build secret's value didn't change the image: %s %s %s", k0, k1, k2)
	}
	if e.imageKey(p) != k2 {
		t.Fatal("the key isn't stable")
	}
	if err := e.Rebuild(p.ID); err != nil {
		t.Fatal(err)
	}
	if e.imageKey(p) == k2 || e.rebuildCount(p.ID) != 1 {
		t.Fatal("Rebuild didn't change the image")
	}
	if k, err := hex.DecodeString(e.st.Setting(imageMarkSetting)); err != nil || len(k) != 32 {
		t.Fatalf("the mark's key isn't kept: %q", e.st.Setting(imageMarkSetting))
	}
	// the tag a build gives it carries the mark: the same script with another value is another image
	req := e.imageRequest(p, p.Bootstrap)
	if req.Mark == "" || req.Mark != e.imageMark(p) || req.BuildSecrets["NPM_TOKEN"] != "second" {
		t.Fatalf("the build's request: %+v", req)
	}
	if projectImageHash("sha256:b", p.Bootstrap, []string{"NPM_TOKEN"}, req.Mark) == projectImageHash("sha256:b", p.Bootstrap, []string{"NPM_TOKEN"}, "") {
		t.Fatal("the mark isn't in the tag")
	}
	if projectImageHash("sha256:b", "x", nil, "") != projectImageHash("sha256:b", "x", nil, "") {
		t.Fatal("the tag isn't stable")
	}
	e.forgetProject(p.ID)
	if e.rebuildCount(p.ID) != 0 {
		t.Fatal("a deleted project's Rebuild count stays")
	}
}

// fakeBase stands in for the base image in the registry (fake Docker has no registry).
func fakeBase(e *Engine) *ImagePull {
	bp := &ImagePull{Repo: "sb/base", Digest: "sha256:" + strings.Repeat("b", 64), ID: "sha256:base", Tag: e.images.BaseTag()}
	e.basePull = func(context.Context) (*ImagePull, error) { return bp, nil }
	return bp
}

// fakeMachine is an online machine in the pool whose commands answer calls (nil: nothing).
func fakeMachine(t *testing.T, e *Engine, name string, answer func(cmd MachineCommand) (any, error)) (*store.Machine, string) {
	t.Helper()
	m, tok, err := e.st.CreateMachine(name, nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	c := e.conn(m.ID)
	c.mu.Lock()
	c.lastPoll = time.Now().Add(time.Hour) // online for the test
	c.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		for ctx.Err() == nil {
			for _, cmd := range c.take() {
				c.ack([]string{cmd.ID})
				go func() {
					res := commandResult{OK: true}
					if answer != nil {
						data, err := answer(cmd)
						if err != nil {
							res = commandResult{Error: err.Error()}
						} else if data != nil {
							res.Data, _ = json.Marshal(data)
						}
					}
					c.mu.Lock()
					ch := c.waiters[cmd.ID]
					c.mu.Unlock()
					if ch != nil {
						ch <- res
					}
				}()
			}
			select {
			case <-c.notify:
			case <-time.After(20 * time.Millisecond):
			case <-ctx.Done():
			}
		}
	}()
	return m, tok
}

// drainLocal takes this computer out of the pool's active machines (its chats elsewhere).
func drainLocal(t *testing.T, e *Engine) {
	t.Helper()
	lm, _ := e.st.Machine(store.LocalMachine)
	lm.State = "draining"
	if err := e.st.UpdateMachine(lm); err != nil {
		t.Fatal(err)
	}
}

// A start on a machine of this computer's kind of CPU names the base image in the registry and
// carries what the machine builds the chat's image from (script, build secrets, mark); its
// container is labelled with what that was (buildMark). A lean chat runs the base image.
func TestStartSpecOnASameArchMachine(t *testing.T) {
	e, p, lead, chat, _ := leanProject(t)
	bp := fakeBase(e)
	m, _, _ := e.st.CreateMachine("box", nil, 4)
	spec, err := e.chatSpec(context.Background(), chat, p)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.shareBase(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	if spec.Base != bp || spec.Image.Bootstrap != p.Bootstrap || spec.Image.BuildSecrets["BUILD_S"] != "value-of-BUILD_S" ||
		spec.Image.Mark == "" || spec.Image.Mark != e.imageMark(p) || spec.ImageID != e.buildMark(chat, p) {
		t.Fatalf("spec: base %+v, image %+v, label %q", spec.Base, spec.Image, spec.ImageID)
	}
	if b, _ := json.Marshal(spec); strings.Contains(string(b), `"pull"`) {
		t.Fatalf("the start names a project image to pull: %s", b)
	}
	if got := e.currentImage(chat, p, m.ID); got != "" {
		t.Fatalf("an image never built is current: %q", got) // (none built yet: no restart into it)
	}
	p.BuildStatus = "ready"
	_ = e.st.SetProjectBuild(p)
	if got := e.currentImage(chat, p, m.ID); got != spec.ImageID {
		t.Fatalf("the current image %q, want the start's label %q", got, spec.ImageID)
	}
	ls, err := e.chatSpec(context.Background(), lead, p)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.shareBase(context.Background(), ls); err != nil {
		t.Fatal(err)
	}
	if ls.Image.Bootstrap != "" || ls.Image.Mark != "" || len(ls.Image.BuildSecrets) != 0 || ls.ImageID != "build:"+e.images.BaseTag() {
		t.Fatalf("lean spec: %+v, label %q", ls.Image, ls.ImageID)
	}
	if got := e.currentImage(lead, p, m.ID); got != ls.ImageID {
		t.Fatalf("a lean chat's current image %q, want %q", got, ls.ImageID)
	}
	// the label (and the key the machine is marked warm for) is the start's own image: a
	// build secret changed while it started makes the chat's image an older one, not this one
	if e.requestKey(spec.Image) != e.imageKey(p) {
		t.Fatal("the start's image key isn't the project's")
	}
	_ = e.st.PutSecret(p.ID, "BUILD_S", "another value", "build")
	if e.specMark(spec) != spec.ImageID || e.buildMark(chat, p) == spec.ImageID || e.requestKey(spec.Image) == e.imageKey(p) {
		t.Fatalf("after a changed build secret: the start's label %q, the project's %q", e.specMark(spec), e.buildMark(chat, p))
	}
}

// buildEvents collects a project's build events.
type buildEvents struct {
	mu  sync.Mutex
	evs []map[string]any
	log []string
}

func collectBuilds(t *testing.T, e *Engine, pid string) *buildEvents {
	sub := e.hub.Subscribe(pid)
	b := &buildEvents{}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); e.hub.Unsubscribe(sub) })
	go func() {
		for {
			select {
			case ev := <-sub.C:
				var m map[string]any
				_ = json.Unmarshal(ev.Payload, &m)
				b.mu.Lock()
				switch ev.Type {
				case "build":
					b.evs = append(b.evs, m)
				case "build_log":
					txt, _ := m["text"].(string)
					b.log = append(b.log, txt)
				}
				b.mu.Unlock()
			case <-ctx.Done():
				return
			}
		}
	}()
	return b
}

func (b *buildEvents) has(status, machine string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, m := range b.evs {
		if m["status"] == status && (machine == "" || m["machine"] == machine) {
			return true
		}
	}
	return false
}

// A saved script (or Rebuild, or a changed build secret) is built on one machine: its log
// streams back masked and becomes the project's, with the machine that built it and how long
// that took; the machine gets the script, the build secrets and the mark, and the base image.
// A failing build is the project's failed build; with no machine online the project says so,
// and its image is built when one comes back.
func TestValidationBuildOnAMachine(t *testing.T) {
	e := newTestEngine(t)
	bp := fakeBase(e)
	drainLocal(t, e)
	p := &store.Project{Name: "p", Bootstrap: "apt-get install -y jq\n"}
	_ = e.st.CreateProject(p)
	_ = e.st.PutSecret(p.ID, "NPM_TOKEN", "tok-value", "build")
	evs := collectBuilds(t, e, p.ID)
	var mu sync.Mutex
	var got []BuildRequest
	fail := atomic.Bool{}
	api := e.MachineAPI()
	var tok string
	post := func(body string) int {
		req := httptest.NewRequest("POST", "/machine/v1/p/"+p.ID+"/log", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, req)
		return rec.Code
	}
	m, tk := fakeMachine(t, e, "box", func(cmd MachineCommand) (any, error) {
		if cmd.Type != "build" {
			return nil, nil
		}
		var r BuildRequest
		_ = json.Unmarshal(cmd.Payload, &r)
		mu.Lock()
		got = append(got, r)
		mu.Unlock()
		lines, _ := json.Marshal(map[string]any{"build_id": r.BuildID, "lines": []string{"#5 0.1 installing jq", "#5 0.2 token tok-value"}})
		if c := post(string(lines)); c != 204 {
			return nil, errors.New("the log was refused")
		}
		if fail.Load() {
			return nil, errors.New("bootstrap build failed (see build log): exit status 1")
		}
		return BuildResult{Tag: "switchboard/p-" + p.ID + ":abc", Hash: "abc", Built: true, Seconds: 42}, nil
	})
	tok = tk

	if st := e.BuildProjectImage(p.ID, ""); st != "building" {
		t.Fatalf("status %q", st)
	}
	waitUntil(t, "the build is recorded", func() bool { q, _ := e.st.Project(p.ID); return q.BuildStatus == "ready" })
	q, _ := e.st.Project(p.ID)
	if q.BuildMachine != m.ID || q.BuildMachineName != "box" || q.BuildSeconds != 42 || q.Image != "switchboard/p-"+p.ID+":abc" || q.BuildReason != "" {
		t.Fatalf("recorded: %+v", q)
	}
	if !strings.Contains(q.BuildLog, "installing jq") || strings.Contains(q.BuildLog, "tok-value") {
		t.Fatalf("the build log (masked): %q", q.BuildLog)
	}
	mu.Lock()
	r := got[0]
	mu.Unlock()
	if r.ProjectID != p.ID || r.Image.Bootstrap != p.Bootstrap || r.Image.BuildSecrets["NPM_TOKEN"] != "tok-value" || r.Image.Mark != e.imageMark(p) ||
		r.Base == nil || r.Base.Digest != bp.Digest || r.BuildID == "" {
		t.Fatalf("the build command: %+v", r)
	}
	waitUntil(t, "the apps hear of it", func() bool { return evs.has("building", m.ID) && evs.has("ready", m.ID) })
	evs.mu.Lock()
	for _, l := range evs.log {
		if strings.Contains(l, "tok-value") {
			t.Errorf("a log line unmasked: %q", l)
		}
	}
	evs.mu.Unlock()
	if !e.ImageUpToDate(p.ID) || e.st.Setting("warm:"+m.ID+":"+p.ID) != e.imageKey(p) {
		t.Fatal("not up to date after its build, or the machine isn't warm")
	}
	// a build that ended: its id no longer opens the log route to this machine (no chat there)
	if c := post(`{"build_id":"` + r.BuildID + `","lines":["late"]}`); c != 403 {
		t.Errorf("a late line: %d", c)
	}

	// a failing build is the project's failed build, with its log
	validationEnded(t, e, p.ID)
	fail.Store(true)
	_ = e.Rebuild(p.ID)
	if e.ImageUpToDate(p.ID) {
		t.Fatal("up to date after Rebuild")
	}
	e.BuildProjectImage(p.ID, "")
	waitUntil(t, "the failure is recorded", func() bool { q, _ := e.st.Project(p.ID); return q.BuildStatus == "failed" })
	q, _ = e.st.Project(p.ID)
	if q.BuildMachine != m.ID || !strings.Contains(q.BuildLog, "installing jq") || strings.Contains(q.BuildLog, "tok-value") {
		t.Fatalf("failed: %+v", q)
	}
	fail.Store(false)
	validationEnded(t, e, p.ID)

	// no machine online: the project says so; the machine coming back builds it
	c := e.conn(m.ID)
	c.mu.Lock()
	c.lastPoll = time.Now().Add(-time.Hour)
	c.mu.Unlock()
	if st := e.BuildProjectImage(p.ID, ""); st != "none" {
		t.Fatalf("no machine online: %q", st)
	}
	q, _ = e.st.Project(p.ID)
	if q.BuildStatus != "none" || q.BuildReason != "no_machine" {
		t.Fatalf("no machine: %+v", q)
	}
	waitUntil(t, "the apps hear there's no machine", func() bool { return evs.has("none", "") })
	c.mu.Lock()
	c.lastPoll = time.Now().Add(time.Hour)
	c.mu.Unlock()
	e.machineBackOnline(m.ID)
	waitUntil(t, "built once the machine is back", func() bool { q, _ := e.st.Project(p.ID); return q.BuildStatus == "ready" })
	if q, _ := e.st.Project(p.ID); q.BuildReason != "" || q.BuildMachine != m.ID {
		t.Fatalf("after: %+v", q)
	}
}

// A build asked for again while one is under way builds once more after it, not once per ask.
func TestValidationBuildsCoalesce(t *testing.T) {
	e := newTestEngine(t)
	fakeBase(e)
	drainLocal(t, e)
	p := &store.Project{Name: "p", Bootstrap: "true\n"}
	_ = e.st.CreateProject(p)
	release := make(chan struct{})
	var builds atomic.Int32
	fakeMachine(t, e, "box", func(cmd MachineCommand) (any, error) {
		if cmd.Type != "build" {
			return nil, nil
		}
		if builds.Add(1) == 1 {
			<-release
		}
		return BuildResult{Tag: "switchboard/p-" + p.ID + ":x", Built: true}, nil
	})
	e.BuildProjectImage(p.ID, "")
	waitUntil(t, "the first build", func() bool { return builds.Load() == 1 })
	for range 3 {
		if st := e.BuildProjectImage(p.ID, ""); st != "building" {
			t.Fatalf("while one builds: %q", st)
		}
	}
	close(release)
	waitUntil(t, "the second build", func() bool { return builds.Load() == 2 })
	validationEnded(t, e, p.ID)
	if n := builds.Load(); n != 2 {
		t.Fatalf("%d builds, want 2", n)
	}
}

// Prewarm: only machines that ran the project before (a warm mark for an older image), are
// online, active and have its labels build its new image ahead; one build at a time on a
// machine, each project once while it waits; a build that failed there isn't tried again.
func TestPrewarm(t *testing.T) {
	e := newTestEngine(t)
	fakeBase(e)
	drainLocal(t, e)
	p := &store.Project{Name: "p", Bootstrap: "true\n"}
	q := &store.Project{Name: "q", Bootstrap: "false\n"}
	_ = e.st.CreateProject(p)
	_ = e.st.CreateProject(q)
	for _, pr := range []*store.Project{p, q} {
		pr.BuildStatus = "ready"
		_ = e.st.SetProjectBuild(pr)
	}
	var mu sync.Mutex
	builds := map[string][]string{} // machine name -> projects built
	var busy, most atomic.Int32
	release := make(chan struct{})
	answer := func(name string) func(MachineCommand) (any, error) {
		return func(cmd MachineCommand) (any, error) {
			if cmd.Type != "build" {
				return nil, nil
			}
			var r BuildRequest
			_ = json.Unmarshal(cmd.Payload, &r)
			n := busy.Add(1)
			defer busy.Add(-1)
			for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
			}
			mu.Lock()
			builds[name] = append(builds[name], r.ProjectID)
			mu.Unlock()
			<-release
			if r.ProjectID == q.ID {
				return nil, errors.New("bootstrap build failed")
			}
			return BuildResult{Tag: "t", Built: true}, nil
		}
	}
	warmOld, warmNew, cold := fakeMachineNamed(t, e, "warm-old", answer("warm-old")), fakeMachineNamed(t, e, "warm-new", answer("warm-new")), fakeMachineNamed(t, e, "cold", answer("cold"))
	offline := fakeMachineNamed(t, e, "offline", answer("offline"))
	labelled := fakeMachineNamed(t, e, "labelled", answer("labelled"))
	oc := e.conn(offline.ID)
	oc.mu.Lock()
	oc.lastPoll = time.Now().Add(-time.Hour)
	oc.mu.Unlock()
	for _, id := range []string{warmOld.ID, offline.ID} {
		e.markWarmKey(id, p.ID, "older")
		e.markWarmKey(id, q.ID, "older")
	}
	e.markWarmKey(labelled.ID, p.ID, "older") // (it ran p before p asked for a label it hasn't)
	e.markWarm(warmNew.ID, p)
	_ = cold
	pl, _ := e.st.Project(p.ID)
	pl.MachineLabels = []string{"gpu"} // (only the machines with the label run it)
	if err := e.st.UpdateProject(pl); err != nil {
		t.Fatal(err)
	}
	for _, m := range []*store.Machine{warmOld, warmNew, cold, offline} {
		mm, _ := e.st.Machine(m.ID)
		mm.Labels = []string{"gpu"}
		_ = e.st.UpdateMachine(mm)
	}
	e.prewarm(p.ID)
	e.prewarm(q.ID)
	e.prewarm(p.ID) // (again while it waits: once)
	waitUntil(t, "the first build ahead", func() bool { mu.Lock(); defer mu.Unlock(); return len(builds["warm-old"]) == 1 })
	close(release)
	waitUntil(t, "both projects built ahead", func() bool { mu.Lock(); defer mu.Unlock(); return len(builds["warm-old"]) == 2 })
	waitUntil(t, "the queue ends", func() bool {
		e.prewarmMu.Lock()
		defer e.prewarmMu.Unlock()
		return e.prewarms[warmOld.ID] == nil || !e.prewarms[warmOld.ID].running
	})
	mu.Lock()
	if len(builds) != 1 || len(builds["warm-old"]) != 2 {
		t.Errorf("builds ahead: %v (want warm-old's two projects only)", builds)
	}
	mu.Unlock()
	if most.Load() != 1 {
		t.Errorf("%d builds at once on a machine", most.Load())
	}
	if e.st.Setting("warm:"+warmOld.ID+":"+p.ID) != e.imageKey(p) {
		t.Error("the machine isn't warm after its build ahead")
	}
	if e.st.Setting("warm:"+warmOld.ID+":"+q.ID) == e.imageKey(q) {
		t.Error("a failed build counts as warm")
	}
	// the failed one isn't tried again for the same image; the built one isn't due
	if ms, _ := e.st.Machine(warmOld.ID); e.prewarmDue(*ms, q) || e.prewarmDue(*ms, p) {
		t.Error("due again")
	}
	// the offline machine catches up when it's back
	oc.mu.Lock()
	oc.lastPoll = time.Now().Add(time.Hour)
	oc.mu.Unlock()
	e.machineBackOnline(offline.ID)
	waitUntil(t, "the machine back online builds ahead", func() bool { mu.Lock(); defer mu.Unlock(); return len(builds["offline"]) == 2 })
}

// validationEnded waits for the project's validation build to be over (its last step follows
// the recorded status).
func validationEnded(t *testing.T, e *Engine, projectID string) {
	t.Helper()
	waitUntil(t, "the validation build ends", func() bool {
		e.valMu.Lock()
		defer e.valMu.Unlock()
		return e.validations[projectID] == nil
	})
}

func fakeMachineNamed(t *testing.T, e *Engine, name string, answer func(MachineCommand) (any, error)) *store.Machine {
	m, _ := fakeMachine(t, e, name, answer)
	return m
}

// A start on a machine that built the project's image records the build when the project had
// none for its image (no machine was online to build it); a validation build under way keeps
// its own.
func TestSettleStartBuild(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "p", Bootstrap: "true\n"}
	_ = e.st.CreateProject(p)
	m, _, _ := e.st.CreateMachine("box", nil, 4)
	p.BuildStatus, p.BuildReason = "none", "no_machine"
	_ = e.st.SetProjectBuild(p)
	key := e.imageKey(p)
	e.settleStartBuild(p, key, m.ID, &BuildResult{Tag: "switchboard/p-x:1", Built: true, Seconds: 7})
	q, _ := e.st.Project(p.ID)
	if q.BuildStatus != "ready" || q.BuildMachine != m.ID || q.BuildSeconds != 7 || q.BuildReason != "" || !e.ImageUpToDate(p.ID) {
		t.Fatalf("settled: %+v", q)
	}
	// an image that was there already, another than the recorded one: the time isn't its
	if !e.recordBuild(q, key, imageBuild{res: ImageResult{Tag: "switchboard/p-x:0"}, machine: m.ID, machineName: "box"}) {
		t.Fatal("not recorded")
	}
	if q, _ = e.st.Project(p.ID); q.BuildSeconds != 0 || q.Image != "switchboard/p-x:0" {
		t.Fatalf("another image kept the last build's time: %+v", q)
	}
	q.BuildStatus = "building"
	_ = e.st.SetProjectBuild(q)
	_ = e.Rebuild(p.ID)
	e.settleStartBuild(q, e.imageKey(q), m.ID, &BuildResult{Tag: "switchboard/p-x:2", Built: true})
	if r, _ := e.st.Project(p.ID); r.BuildStatus != "building" {
		t.Fatalf("a start's build replaced the one under way: %+v", r)
	}
	// an image for another key (the project changed during the start) isn't recorded
	q.BuildStatus = "failed"
	_ = e.st.SetProjectBuild(q)
	e.settleStartBuild(q, "stale-key", m.ID, &BuildResult{Tag: "t", Built: true})
	if r, _ := e.st.Project(p.ID); r.BuildStatus != "failed" {
		t.Fatalf("an older image was recorded: %+v", r)
	}
}

// The control plane keeps its own warm marks only for projects whose chats are at home here
// (once), and the registry drops the projects' images (machines build their own).
func TestPlaneCleanup(t *testing.T) {
	e := newTestEngine(t)
	here := &store.Project{Name: "here"}
	away := &store.Project{Name: "away"}
	_ = e.st.CreateProject(here)
	_ = e.st.CreateProject(away)
	m, _, _ := e.st.CreateMachine("box", nil, 4)
	_ = e.st.CreateThread(&store.Thread{ProjectID: here.ID, Kind: "chat"})
	_ = e.st.CreateThread(&store.Thread{ProjectID: away.ID, Kind: "chat", MachineID: m.ID})
	e.markWarmKey(store.LocalMachine, here.ID, "k")
	e.markWarmKey(store.LocalMachine, away.ID, "k")
	_ = e.st.SetSetting("worker_builds", "")
	e.migrateWorkerBuilds()
	if e.st.Setting("warm:local:"+here.ID) == "" || e.st.Setting("warm:local:"+away.ID) != "" {
		t.Fatal("the control plane's warm marks after the move to machines' own builds")
	}
	if !e.projectRunsHere(here.ID) || e.projectRunsHere(away.ID) {
		t.Fatal("which projects run here")
	}
	starting := &store.Thread{ProjectID: away.ID, Kind: "chat", Status: "starting"}
	_ = e.st.CreateThread(starting)
	if !e.projectRunsHere(away.ID) {
		t.Fatal("a project with a chat starting here: its image could go under it")
	}
	rec, _ := json.Marshal(pushRecord{ID: "sha256:x", Digest: "sha256:" + strings.Repeat("a", 64)})
	_ = e.st.SetSetting("registry:sb/base", string(rec))
	_ = e.st.SetSetting("registry:sb/p-"+here.ID, string(rec))
	e.sweepRegistry()
	if e.st.Setting("registry:sb/base") == "" || e.st.Setting("registry:sb/p-"+here.ID) != "" {
		t.Fatal("the registry keeps a project's image, or lost the base's")
	}
}

// An approved script with no machine online to build it is saved unbuilt: the card says so
// (saved_unbuilt), the project says why it isn't built, and the agent is told.
func TestBootstrapApprovalWithNoMachine(t *testing.T) {
	e := newTestEngine(t)
	drainLocal(t, e)
	p := &store.Project{Name: "bs", Bootstrap: "true\n"}
	_ = e.st.CreateProject(p)
	m, _, _ := e.st.CreateMachine("box", nil, 4) // (offline)
	th := &store.Thread{ProjectID: p.ID, Kind: "chat", MachineID: m.ID}
	_ = e.st.CreateThread(th)
	next := "apt-get install -y jq\n"
	if _, err := tool(t, e, th, "project_bootstrap_save", map[string]any{"script": next, "reason": "jq"}); err != nil {
		t.Fatal(err)
	}
	items := bootstrapInbox(t, e)
	if len(items) != 1 {
		t.Fatalf("proposals: %+v", items)
	}
	if err := e.AnswerInbox(items[0].ID, "approve"); err != nil {
		t.Fatal(err)
	}
	waitMail(t, e, th.ID, "no machine is online to build its image yet")
	q, _ := e.st.Project(p.ID)
	if q.Bootstrap != next || q.BuildStatus != "none" || q.BuildReason != "no_machine" {
		t.Fatalf("saved: %+v", q)
	}
	evs, _ := e.st.Events(p.ID, th.ID, 0, 100)
	outcome := ""
	for _, ev := range evs {
		if ev.Type == "approval_resolved" {
			var r map[string]any
			_ = json.Unmarshal(ev.Payload, &r)
			outcome, _ = r["outcome"].(string)
		}
	}
	if outcome != "saved_unbuilt" {
		t.Fatalf("the card's outcome: %q", outcome)
	}
}

// An approved script is built on a pool machine (the proposing chat's) before it's saved: the
// machine gets the proposed script while the project still has the old one; once it builds, the
// project has the new script, ready, built there (masked log, its time), up to date, the machine
// warm. A failing build saves nothing.
func TestBootstrapApprovalOnAMachine(t *testing.T) {
	e := newTestEngine(t)
	fakeBase(e)
	drainLocal(t, e)
	p := &store.Project{Name: "bs", Bootstrap: "true\n"}
	_ = e.st.CreateProject(p)
	_ = e.st.PutSecret(p.ID, "NPM_TOKEN", "tok-value", "build")
	api := e.MachineAPI()
	var tok string
	var mu sync.Mutex
	var asked []string // the scripts the machine was asked to build
	var fail atomic.Bool
	m, tk := fakeMachine(t, e, "box", func(cmd MachineCommand) (any, error) {
		if cmd.Type != "build" {
			return nil, nil
		}
		var r BuildRequest
		_ = json.Unmarshal(cmd.Payload, &r)
		mu.Lock()
		asked = append(asked, r.Image.Bootstrap)
		mu.Unlock()
		if q, _ := e.st.Project(p.ID); q.Bootstrap == r.Image.Bootstrap {
			return nil, errors.New("the project has the proposed script already")
		}
		body, _ := json.Marshal(map[string]any{"build_id": r.BuildID, "lines": []string{"#5 0.1 installing jq with tok-value"}})
		req := httptest.NewRequest("POST", "/machine/v1/p/"+p.ID+"/log", strings.NewReader(string(body)))
		req.Header.Set("Authorization", "Bearer "+tok)
		api.ServeHTTP(httptest.NewRecorder(), req)
		if fail.Load() {
			return nil, errors.New("bootstrap build failed (see build log): exit status 1")
		}
		return BuildResult{Tag: "switchboard/p-" + p.ID + ":abc", Hash: "abc", Built: true, Seconds: 30}, nil
	})
	tok = tk
	th := &store.Thread{ProjectID: p.ID, Kind: "chat", MachineID: m.ID}
	_ = e.st.CreateThread(th)
	outcomes := func() []string {
		evs, _ := e.st.Events(p.ID, th.ID, 0, 500)
		var out []string
		for _, ev := range evs {
			if ev.Type == "approval_resolved" {
				var r map[string]any
				_ = json.Unmarshal(ev.Payload, &r)
				if o, _ := r["outcome"].(string); o != "" {
					out = append(out, o)
				}
			}
		}
		return out
	}

	next := "apt-get install -y jq\n"
	if _, err := tool(t, e, th, "project_bootstrap_save", map[string]any{"script": next, "reason": "jq"}); err != nil {
		t.Fatal(err)
	}
	items := bootstrapInbox(t, e)
	if len(items) != 1 {
		t.Fatalf("proposals: %+v", items)
	}
	if err := e.AnswerInbox(items[0].ID, "approve"); err != nil {
		t.Fatal(err)
	}
	waitMail(t, e, th.ID, "[Approved by the user] Saved the bootstrap script")
	q, _ := e.st.Project(p.ID)
	if q.Bootstrap != next || q.BuildStatus != "ready" || q.BuildMachine != m.ID || q.BuildMachineName != "box" || q.BuildSeconds != 30 ||
		q.Image != "switchboard/p-"+p.ID+":abc" {
		t.Fatalf("saved: %+v", q)
	}
	if !strings.Contains(q.BuildLog, "installing jq") || strings.Contains(q.BuildLog, "tok-value") {
		t.Fatalf("the build log (masked): %q", q.BuildLog)
	}
	if !e.ImageUpToDate(p.ID) || e.st.Setting("warm:"+m.ID+":"+p.ID) != e.imageKey(q) {
		t.Fatal("not up to date after the approved build, or the machine isn't warm")
	}
	mu.Lock()
	if len(asked) != 1 || asked[0] != next {
		t.Fatalf("the machine was asked to build %q", asked)
	}
	mu.Unlock()
	if got := outcomes(); !slices.Equal(got, []string{"building", "saved"}) {
		t.Fatalf("the card's outcomes: %v", got)
	}

	// a script that doesn't build isn't saved
	fail.Store(true)
	if _, err := tool(t, e, th, "project_bootstrap_save", map[string]any{"script": next + "jq --version\n", "reason": "check"}); err != nil {
		t.Fatal(err)
	}
	items = bootstrapInbox(t, e)
	if len(items) != 1 {
		t.Fatalf("proposals: %+v", items)
	}
	if err := e.AnswerInbox(items[0].ID, "approve"); err != nil {
		t.Fatal(err)
	}
	waitMail(t, e, th.ID, "the image didn't build")
	if q, _ := e.st.Project(p.ID); q.Bootstrap != next {
		t.Fatalf("a script that didn't build was saved: %q", q.Bootstrap)
	}
	if got := outcomes(); got[len(got)-1] != "build_failed" {
		t.Fatalf("the card's outcomes: %v", got)
	}
	// the project's build state is its saved script's: still built, where it was built
	if q, _ := e.st.Project(p.ID); q.BuildStatus != "ready" || q.BuildMachine != m.ID || !e.ImageUpToDate(p.ID) {
		t.Fatalf("a proposed script's failed build became the project's: %+v", q)
	}
}

// A build whose machine restarted under it is given to a machine again (not the script's
// failure); a build the server's stop cut reads as not built at the next start, and is built
// when a machine comes online.
func TestValidationBuildOutlivesItsMachineAndTheServer(t *testing.T) {
	e := newTestEngine(t)
	fakeBase(e)
	drainLocal(t, e)
	p := &store.Project{Name: "p", Bootstrap: "true\n"}
	_ = e.st.CreateProject(p)
	var builds atomic.Int32
	always := atomic.Bool{}
	evs := collectBuilds(t, e, p.ID)
	m := fakeMachineNamed(t, e, "box", func(cmd MachineCommand) (any, error) {
		if cmd.Type != "build" {
			return nil, nil
		}
		if builds.Add(1) == 1 || always.Load() {
			return nil, errors.New("the machine restarted")
		}
		return BuildResult{Tag: "switchboard/p-" + p.ID + ":abc", Hash: "abc", Built: true, Seconds: 3}, nil
	})
	if st := e.BuildProjectImage(p.ID, ""); st != "building" {
		t.Fatalf("status %q", st)
	}
	validationEnded(t, e, p.ID)
	if q, _ := e.st.Project(p.ID); q.BuildStatus != "ready" || q.BuildMachine != m.ID || builds.Load() != 2 {
		t.Fatalf("after its machine restarted: %+v, %d builds", q, builds.Load())
	}
	waitUntil(t, "the apps hear it's ready", func() bool { return evs.has("ready", m.ID) })
	if evs.has("failed", m.ID) {
		t.Fatal("a build that was tried again was told as failed first")
	}

	// a machine that goes down with every build isn't tried for ever: the build failed
	always.Store(true)
	builds.Store(0)
	_ = e.Rebuild(p.ID)
	e.BuildProjectImage(p.ID, "")
	validationEnded(t, e, p.ID)
	if q, _ := e.st.Project(p.ID); q.BuildStatus != "failed" || builds.Load() != 1+validationRetries {
		t.Fatalf("a machine that restarts every time: %+v, %d builds", q, builds.Load())
	}
	always.Store(false)

	// the server stopped mid-build: not left "building"; the machine coming online builds it
	q, _ := e.st.Project(p.ID)
	q.BuildStatus = "building"
	_ = e.st.SetProjectBuild(q)
	e.settleInterruptedBuilds()
	if q, _ = e.st.Project(p.ID); q.BuildStatus != "none" || q.BuildReason != "interrupted" {
		t.Fatalf("after a stop mid-build: %+v", q)
	}
	e.machineBackOnline(m.ID)
	validationEnded(t, e, p.ID) // (it was under way when machineBackOnline returned; "ready" alone comes before its key)
	if q, _ = e.st.Project(p.ID); q.BuildStatus != "ready" || q.BuildReason != "" || !e.ImageUpToDate(p.ID) {
		t.Fatalf("after: %+v", q)
	}
}

// A project's image is checked on a pool machine rather than on this computer when neither ran
// the project (this computer keeps no image of a project whose chats run elsewhere); on this
// computer when it ran the project, or is the only machine.
func TestBuildMachinePrefersAPoolMachine(t *testing.T) {
	e := newTestEngine(t)
	fakeBase(e)
	p := &store.Project{Name: "p", Bootstrap: "true\n"}
	_ = e.st.CreateProject(p)
	if got := e.buildMachine(p, ""); got != store.LocalMachine {
		t.Fatalf("the only machine: %q", got)
	}
	m := fakeMachineNamed(t, e, "box", nil)
	if got := e.buildMachine(p, ""); got != m.ID {
		t.Fatalf("neither ran the project: %q, want the pool machine", got)
	}
	e.markWarm(store.LocalMachine, p) // a chat of it ran here
	if got := e.buildMachine(p, ""); got != store.LocalMachine {
		t.Fatalf("this computer ran the project: %q", got)
	}
	if got := e.buildMachine(p, m.ID); got != m.ID {
		t.Fatalf("the proposing chat's machine: %q", got)
	}
}

// A project without a script runs the base image: its build is recorded from here (no machine
// is asked), and this computer isn't marked as running the project for it.
func TestScriptlessProjectIsRecordedFromHere(t *testing.T) {
	installFakeDocker(t)
	e := newTestEngine(t)
	p := &store.Project{Name: "p"}
	_ = e.st.CreateProject(p)
	asked := atomic.Bool{}
	fakeMachineNamed(t, e, "box", func(cmd MachineCommand) (any, error) {
		if cmd.Type == "build" {
			asked.Store(true)
		}
		return nil, nil
	})
	if st := e.BuildProjectImage(p.ID, ""); st != "building" {
		t.Fatalf("status %q", st)
	}
	waitUntil(t, "the base image is recorded", func() bool { q, _ := e.st.Project(p.ID); return q.BuildStatus == "ready" })
	q, _ := e.st.Project(p.ID)
	if q.Image != e.images.BaseTag() || q.BuildMachine != store.LocalMachine || !e.ImageUpToDate(p.ID) {
		t.Fatalf("recorded: %+v", q)
	}
	if asked.Load() || e.st.Setting("warm:"+store.LocalMachine+":"+p.ID) != "" || e.projectRunsHere(p.ID) {
		t.Fatal("a machine was asked to build the base image, or this computer counts as running the project")
	}
}
