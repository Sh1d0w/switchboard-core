package machine

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/Sh1d0w/switchboard-core/internal/chatdev"
	"github.com/Sh1d0w/switchboard-core/internal/chatvm"
	"github.com/Sh1d0w/switchboard-core/internal/chatweb"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/osutil"
)

// chat is a chat running here: its sockets and what's needed to serve them again.
type chat struct {
	saved    savedChat
	mu       sync.Mutex // guards saved.Policy and saved.Browser
	servers  []*http.Server
	starting bool         // its container is being started (guarded by Agent.mu)
	egress   http.Handler // its egress proxy (its Docker's VM goes out through it too: resources.go)
}

// savedChat is kept (on the tmpfs run dir) while a chat runs, so its sockets come back when
// the agent restarts and the container keeps running. No secrets.
type savedChat struct {
	ThreadID  string         `json:"thread_id"`
	ProjectID string         `json:"project_id"`
	Branch    string         `json:"branch"`
	Repos     []string       `json:"repos"`
	Policy    core.NetPolicy `json:"policy"`
	Docker    bool           `json:"docker,omitempty"`  // Docker for agents (resources.go)
	Android   bool           `json:"android,omitempty"` // Android devices (devices.go)
	// Browser: its browser's options (browser.go; nil: none). Guarded by chatRT.mu once served.
	Browser *core.BrowserOpts `json:"browser,omitempty"`
}

// skillsDir is this machine's copy of a project's skills, mounted at /sb/skills in its chats.
func (a *Agent) skillsDir(projectID string) string {
	return filepath.Join(a.DataDir, "projects", projectID, "skills")
}

func (a *Agent) paths(threadID, projectID string) core.ChatPaths {
	td := filepath.Join(a.DataDir, "threads", threadID)
	pd := filepath.Join(a.DataDir, "projects", projectID)
	return core.ChatPaths{Work: filepath.Join(td, "work"), Home: filepath.Join(td, "home"), Cfg: filepath.Join(td, "cfg"),
		Sock: filepath.Join(a.RunDir, "t", threadID), Runner: a.runnerDir, Memory: filepath.Join(pd, "memory"), Skills: a.skillsDir(projectID),
		Repos: filepath.Join(pd, "repos"), Upstream: filepath.Join(pd, "upstream"),
		Secrets: filepath.Join(a.secretDir(), "s", threadID), EnvFile: filepath.Join(a.secretDir(), "s", threadID+".env"),
		Identity: a.identity, Cleaner: a.images.BaseTag(), Cache: filepath.Join(pd, "cache")}
}

func (a *Agent) specPath(threadID string) string {
	return filepath.Join(a.RunDir, "specs", threadID+".json")
}

// checkSpec refuses a start whose names could reach outside this chat's directories.
func checkSpec(s *core.ChatSpec) error {
	switch {
	case !validID(s.ThreadID) || !validID(s.ProjectID) || s.Image.ProjectID != s.ProjectID:
		return fmt.Errorf("bad chat or project id")
	case !core.ValidRef("refs/heads/" + s.Branch):
		return fmt.Errorf("bad branch %q", s.Branch)
	case s.Policy.Network != "open" && s.Policy.Network != "restricted" && s.Policy.Network != "none":
		return fmt.Errorf("bad network policy")
	case len(s.Repos) > 100:
		return fmt.Errorf("too many repositories")
	}
	for _, r := range s.Repos {
		if !validName(r) {
			return fmt.Errorf("bad repository name %q", r)
		}
	}
	for _, m := range []map[string]string{s.StartSecrets, s.Image.BuildSecrets} {
		for k := range m {
			if !envNameRe.MatchString(k) {
				return fmt.Errorf("bad secret name %q", k)
			}
		}
	}
	for _, kv := range s.Env {
		if k, _, _ := strings.Cut(kv, "="); !envNameRe.MatchString(k) {
			return fmt.Errorf("bad variable name %q", k)
		}
	}
	return nil
}

// start starts a chat's container here; it answers with the image it started it from.
func (a *Agent) start(ctx context.Context, spec *core.ChatSpec) (*core.BuildResult, error) {
	if err := checkSpec(spec); err != nil {
		return nil, err
	}
	if err := a.checkBase(spec.Base); err != nil {
		return nil, err
	}
	if !labelRe.MatchString(spec.ImageID) || !labelRe.MatchString(spec.Image.Mark) {
		return nil, fmt.Errorf("bad image label")
	}
	a.stopChat(spec.ThreadID, true) // a container left from before goes first (and its secrets with it; its Docker is left to its idle rule: the new one serves it)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	prog := &startProgress{a: a, threadID: spec.ThreadID}
	if a.mustPull(ctx, spec) { // its first step here, as the control plane shows it (a build reports itself: chatImage)
		prog.report(core.PhasePulling, 0, 0)
	}
	img, err := a.chatImage(withProgress(ctx, prog), spec, a.buildLog(spec.ProjectID, spec.ThreadID))
	if err != nil {
		return nil, err
	}
	image := img.Tag
	prog.report(core.PhaseWorkspace, 0, 0)
	// The project's files here are its chats' user's (core/chatuser.go): handed over, before
	// the sync's git runs in them, once none of its containers from before runs here.
	pp := a.paths("", spec.ProjectID)
	owner, claimed, err := core.ClaimProject(pp.Repos, []string{pp.Cache}, func() (bool, error) {
		return core.ProjectRunsOther(ctx, a.hostLabel(), a.DataDir, spec.ProjectID, spec.ThreadID, core.ChatTarget())
	})
	if err != nil {
		return nil, err
	}
	defer claimed() // (its container is made by then)
	if err := a.healCopies(ctx, spec.ProjectID, spec.Repos, false); err != nil {
		return nil, err
	}
	if err := a.syncProject(ctx, spec.ProjectID, spec.Repos, prog); err != nil {
		return nil, err
	}
	if err := a.syncMemory(ctx, spec.ProjectID); err != nil {
		return nil, err
	}
	if err := core.ChatReadsTree(a.paths("", spec.ProjectID).Memory); err != nil {
		return nil, err
	}
	if err := a.syncSkills(ctx, spec.ProjectID); err != nil { // (a server from before skill folders has none to give)
		log.Printf("skills of %s: %v", spec.ProjectID, err)
	}
	paths := a.paths(spec.ThreadID, spec.ProjectID)
	paths.Owner = owner
	docker := spec.Docker && a.vms != nil
	if docker {
		paths.Docker = a.vms.PubDir()
	}
	if spec.Android && a.devs != nil {
		paths.Android = a.devs.PubDir()
	}
	var browser *core.BrowserOpts
	if spec.Browser != nil && a.webs != nil && spec.Browser.Check() == nil {
		if dir, err := a.webs.ShareDir(spec.ThreadID, chatweb.Owner(owner)); err != nil {
			log.Printf("chat %s: the browser's files: %v", spec.ThreadID, err) // (the browser runs; its downloads stay in it)
		} else {
			paths.Browser = dir
		}
		o := *spec.Browser
		browser = &o
		a.heardBrowserLimit(o.Limit)
	}
	if err := core.MountClaude(ctx, a.claude, spec, &paths); err != nil { // (downloaded at this machine's first such chat)
		return nil, err
	}
	if err := core.WriteChatFiles(spec, paths); err != nil {
		return nil, err
	}
	defer os.Remove(paths.EnvFile)
	saved := savedChat{ThreadID: spec.ThreadID, ProjectID: spec.ProjectID, Branch: spec.Branch, Repos: spec.Repos, Policy: spec.Policy, Docker: docker, Android: spec.Android && a.devs != nil, Browser: browser}
	if err := a.serve(saved, true); err != nil {
		return nil, err
	}
	// (stop removed this machine's container; one it couldn't see must not get a twin)
	if err := core.RemoveChatContainer(ctx, spec.ThreadID, a.hostLabel(), paths.Work); err != nil {
		a.stop(spec.ThreadID)
		return nil, err
	}
	want, err := core.ChatMountWants(spec, paths)
	if err != nil {
		a.stop(spec.ThreadID)
		return nil, err
	}
	paths.Slice = core.ChatSlice(ctx)
	paths.Container = core.ChatContainerName(ctx, spec.ThreadID, a.hostLabel()) // (another host's may have sb-<thread>)
	if _, err := core.Docker(ctx, core.ContainerArgs(spec, paths, a.hostLabel(), image, owner.UID, owner.GID)...); err != nil {
		a.stop(spec.ThreadID)
		return nil, err
	}
	if err := core.VerifyChatMounts(ctx, paths.Container, want); err != nil { // (mountcheck.go)
		a.stop(spec.ThreadID)
		return nil, err
	}
	if err := a.save(saved); err != nil {
		a.stop(spec.ThreadID)
		return nil, err
	}
	a.mu.Lock()
	if ch := a.chats[spec.ThreadID]; ch != nil {
		ch.starting = false
	}
	a.mu.Unlock()
	img.ImageID = spec.ImageID // (the label it got: without Claude Code's mark when it couldn't have it)
	return &img, nil
}

// stop removes a chat's container, sockets and secrets (its workspace stays).
func (a *Agent) stop(threadID string) { a.stopChat(threadID, false) }

// stopChat stops a chat's container; its Docker stops too unless restart (its next container
// is being made: the VM is left to its idle rule, and the new one is served it).
func (a *Agent) stopChat(threadID string, restart bool) {
	a.mu.Lock() // let go first: from now on it isn't reported running
	ch := a.chats[threadID]
	delete(a.chats, threadID)
	delete(a.consults, threadID)
	delete(a.busy, threadID) // (its turn state goes with it: a new container starts at /hello)
	a.mu.Unlock()
	// this machine's container only: a control plane (or another machine) on the same Docker
	// keeps its own container of the chat
	p := a.paths(threadID, "")
	if err := core.RemoveChatContainer(context.Background(), threadID, a.hostLabel(), p.Work); err != nil {
		log.Printf("stopping chat %s: %v", threadID, err)
	}
	if ch != nil {
		for _, s := range ch.servers {
			s.Close()
		}
	}
	if a.vms != nil && restart {
		a.vms.Release(threadID)
	} else if a.vms != nil { // its Docker stops with it, its disk kept
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		a.vms.Detach(ctx, threadID, chatvm.ByChat)
		cancel()
	}
	if a.devs != nil && restart {
		a.devs.Release(threadID)
	} else if a.devs != nil { // its Android device too
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		a.devs.Detach(ctx, threadID, chatdev.ByChat)
		cancel()
	}
	if a.webs != nil && restart {
		a.webs.Release(threadID)
	} else if a.webs != nil { // and its browser
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		a.webs.Detach(ctx, threadID, chatweb.ByChat)
		cancel()
	}
	_ = os.RemoveAll(p.Sock)
	_ = os.RemoveAll(p.Secrets)
	_ = os.Remove(a.specPath(threadID))
}

func (a *Agent) save(s savedChat) error {
	if err := os.MkdirAll(filepath.Dir(a.specPath(s.ThreadID)), 0o700); err != nil {
		return err
	}
	b, _ := json.Marshal(s)
	return osutil.WriteFile(a.specPath(s.ThreadID), bytes.NewReader(b), 0o600)
}

// setPolicy applies a project's network policy to its running chats, now and after a restart.
// Each chat keeps its own network grants (core/netask.go): the project's push changes the
// allowlist, not what the user let individual chats through.
func (a *Agent) setPolicy(projectID string, policy core.NetPolicy) {
	a.mu.Lock()
	var chats []*chat
	for _, ch := range a.chats {
		if ch.saved.ProjectID == projectID {
			chats = append(chats, ch)
		}
	}
	a.mu.Unlock()
	for _, ch := range chats {
		ch.mu.Lock()
		policy.Grants = ch.saved.Policy.Grants
		ch.saved.Policy = policy
		s := ch.saved
		ch.mu.Unlock()
		if err := a.save(s); err != nil {
			log.Printf("policy for %s: %v", s.ThreadID, err)
		}
	}
}

// setChatPolicy applies one chat's policy (its project's with its own network grants) to
// that chat alone, now and after a restart. A chat not running here picks it up at its next
// start (its ChatSpec carries it).
func (a *Agent) setChatPolicy(threadID string, policy core.NetPolicy) {
	a.mu.Lock()
	ch := a.chats[threadID]
	a.mu.Unlock()
	if ch == nil {
		return
	}
	ch.mu.Lock()
	ch.saved.Policy = policy
	s := ch.saved
	ch.mu.Unlock()
	if err := a.save(s); err != nil {
		log.Printf("policy for %s: %v", s.ThreadID, err)
	}
}

// reattach serves the chats whose containers outlived the agent, with fresh memory and
// repositories (which also tells it what the control plane has).
func (a *Agent) reattach(ctx context.Context, running map[string]bool) {
	projects := map[string][]string{}
	for id := range running {
		a.mu.Lock()
		_, live := a.chats[id]
		a.mu.Unlock()
		if live || !validID(id) {
			continue
		}
		var s savedChat
		b, err := os.ReadFile(a.specPath(id))
		if err != nil || json.Unmarshal(b, &s) != nil || s.ThreadID != id || !validID(s.ProjectID) {
			a.stop(id) // nothing to serve it with
			continue
		}
		if err := a.serve(s, false); err != nil {
			log.Printf("reattach %s: %v", id, err)
			continue
		}
		projects[s.ProjectID] = s.Repos
	}
	for pid, repos := range projects {
		if err := a.syncMemory(ctx, pid); err != nil {
			log.Printf("memory of %s: %v", pid, err)
		}
		if err := a.syncSkills(ctx, pid); err != nil {
			log.Printf("skills of %s: %v", pid, err)
		}
		if err := a.syncProject(ctx, pid, repos, nil); err != nil {
			log.Printf("repositories of %s: %v", pid, err)
		}
	}
}

// serve opens a chat's three sockets.
func (a *Agent) serve(s savedChat, starting bool) error {
	ch := &chat{saved: s, starting: starting}
	dir := a.paths(s.ThreadID, s.ProjectID).Sock
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// (the chat connects to them, as whoever its container runs as: core/chatuser.go)
	owner := core.ThreadOwner(a.paths(s.ThreadID, s.ProjectID).Work)
	if err := core.ChatOwns(owner, dir); err != nil {
		return err
	}
	target, _ := url.Parse(a.server + "/machine/v1/t/" + s.ThreadID + "/gw")
	gw := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host = target.Scheme, target.Host
			pr.Out.URL.Path = target.Path + pr.In.URL.Path
			pr.Out.URL.RawPath = ""
			pr.Out.Host = target.Host
		},
		Transport:     a.Up,
		FlushInterval: -1,
	}
	egress := core.NewEgressProxy(func() (core.NetPolicy, error) {
		ch.mu.Lock()
		defer ch.mu.Unlock()
		return ch.saved.Policy, nil
	}, func(host, reason string) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _, _ = a.post(ctx, "/machine/v1/t/"+s.ThreadID+"/egress", map[string]string{"host": host, "reason": reason}, nil)
	})
	core.NoteBrowserDownloads(egress, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _, _ = a.post(ctx, "/machine/v1/t/"+s.ThreadID+"/egress", map[string]string{"via": "download"}, nil)
	})
	core.LogEgress(egress, core.ViaContainer, a.netLogger(s.ThreadID))
	ch.egress = egress
	for name, h := range map[string]http.Handler{"gw.sock": gw, "ctl.sock": a.ctl(s), "egress.sock": egress} {
		path := filepath.Join(dir, name)
		_ = os.Remove(path)
		ln, err := net.Listen("unix", path)
		if err != nil {
			for _, srv := range ch.servers {
				srv.Close()
			}
			return err
		}
		_ = os.Chmod(path, 0o600)
		if err := core.ChatOwns(owner, path); err != nil {
			ln.Close()
			for _, srv := range ch.servers {
				srv.Close()
			}
			return err
		}
		srv := &http.Server{Handler: h, ReadHeaderTimeout: 30 * time.Second}
		ch.servers = append(ch.servers, srv)
		go func() { _ = srv.Serve(ln) }()
	}
	a.mu.Lock()
	a.chats[s.ThreadID] = ch
	a.mu.Unlock()
	if s.Docker && a.vms != nil { // its Docker's socket (resources.go)
		if err := a.vms.Attach(s.ThreadID, s.ProjectID, dir, a.paths(s.ThreadID, s.ProjectID).Work, chatvm.Owner(owner)); err != nil {
			log.Printf("chat %s: docker.sock: %v", s.ThreadID, err)
		}
	}
	if s.Android && a.devs != nil { // its Android device's adb socket (devices.go)
		if err := a.devs.Attach(s.ThreadID, s.ProjectID, dir, chatdev.Owner(owner)); err != nil {
			log.Printf("chat %s: adb.sock: %v", s.ThreadID, err)
		}
	}
	if s.Browser != nil && a.webs != nil { // its browser's debugging socket (browser.go)
		if err := a.webs.Attach(s.ThreadID, s.ProjectID, dir, chatweb.Owner(owner)); err != nil {
			log.Printf("chat %s: cdp.sock: %v", s.ThreadID, err)
		}
	}
	return nil
}

// ctl forwards the runner's control API as resumable calls. The control plane reads the
// chat's branch for its tools (push_branch, report) and when a turn ends, so it's sent first;
// other chats' work (a helper's branch to merge) arrives with prompts and messages.
func (a *Agent) ctl(s savedChat) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if sha, ok := strings.CutPrefix(r.URL.Path, "/attachments/"); ok && r.Method == http.MethodGet {
			a.attachment(w, r, s.ThreadID, sha)
			return
		}
		// files out of and back into the container (the chat's, or a consult agent's in it):
		// streamed, as files to the runner are
		consult, rest := "", r.URL.Path
		if m := consultBlobRe.FindStringSubmatch(r.URL.Path); m != nil {
			consult, rest = m[1], m[2]
		}
		if rest == "/blob" && r.Method == http.MethodPut {
			a.putBlob(w, r, s.ThreadID, consult)
			return
		}
		if sha, ok := strings.CutPrefix(rest, "/blob/"); ok && r.Method == http.MethodGet {
			a.videoBlob(w, r, s.ThreadID, consult, sha)
			return
		}
		if r.URL.Path == "/secrets-read" { // the start hook has read them: they go (here, where they are)
			core.EmptyDir(a.paths(s.ThreadID, s.ProjectID).Secrets)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// the control plane takes 128 MB of JSON; this is base64 in there
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 90<<20))
		if err != nil {
			http.Error(w, "too large", http.StatusRequestEntityTooLarge)
			return
		}
		isTool := r.URL.Path == "/tool"
		if isTool || (r.URL.Path == "/events" && bytes.Contains(body, []byte(`"run_finished"`))) {
			if err := a.pushBranch(r.Context(), s); err != nil {
				log.Printf("chat %s: sending its branch: %v", s.ThreadID, err)
			}
		}
		a.observeCtl(s.ThreadID, r, body) // (its turn state, for the control plane's poll: before the relay, so the state is the runner's even if the control plane hears later)
		res, status := a.call(r.Context(), s.ThreadID, r, body)
		if status != http.StatusOK {
			if r.Context().Err() == nil {
				http.Error(w, "control plane unreachable", status)
			}
			return
		}
		if (r.URL.Path == "/next" && bytes.Contains(res.Body, []byte(`"type":"prompt"`))) ||
			(isTool && bytes.Contains(body, []byte(`"wait_for_messages"`))) {
			if err := a.syncProject(r.Context(), s.ProjectID, s.Repos, nil); err != nil {
				log.Printf("chat %s: syncing: %v", s.ThreadID, err)
			}
		}
		if res.ContentType != "" {
			w.Header().Set("Content-Type", res.ContentType)
		}
		w.WriteHeader(res.Status)
		_, _ = w.Write(res.Body)
	})
}

// observeCtl records a chat's turn state from the control calls its runner makes (setBusy):
// the state is the runner's, so it's recorded whether the call's relay succeeds now or the
// outbox retries it later. A consult agent's calls come under /consult/<id> and are that
// agent's own chat's turn state, not this container's chat's: they count for the Docker the
// two share (setConsultBusy).
func (a *Agent) observeCtl(threadID string, r *http.Request, body []byte) {
	path, query := r.URL.Path, r.URL.Query()
	set := func(busy bool) { a.setBusy(threadID, busy) }
	if rest, ok := strings.CutPrefix(path, "/consult/"); ok {
		id, call, _ := strings.Cut(rest, "/")
		path = "/" + call
		set = func(busy bool) { a.setConsultBusy(threadID, id, busy) }
	}
	switch {
	case r.Method == http.MethodGet && path == "/hello": // a fresh runner: no turn yet
		set(false)
	case r.Method == http.MethodGet && path == "/next":
		set(query.Get("idle") != "1") // (idle=1: between turns, waiting for work; idle=0: a turn runs)
	case r.Method == http.MethodPost && path == "/interject": // its coordinator's message is being handed over mid-turn
		set(true)
	case r.Method == http.MethodPost && path == "/events":
		if !bytes.Contains(body, []byte(`"run_started"`)) && !bytes.Contains(body, []byte(`"run_finished"`)) {
			return
		}
		var evs []struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(body, &evs) != nil {
			return
		}
		for _, ev := range evs { // the batch in order: the last word on the turn wins
			switch ev.Type {
			case "run_started":
				set(true)
			case "run_finished":
				set(false)
			}
		}
	}
}

type callResult struct {
	Status      int    `json:"status"`
	ContentType string `json:"content_type"`
	Body        []byte `json:"body"`
}

// call makes one resumable call: asked again until the control plane has the answer.
// Refusals (400, 404, 413) are final; the rest may pass (403 while the control plane takes
// this chat back after a restart). A runner that gives up withdraws it.
func (a *Agent) call(ctx context.Context, threadID string, r *http.Request, body []byte) (callResult, int) {
	id := make([]byte, 12)
	_, _ = rand.Read(id)
	c := map[string]any{"id": hex.EncodeToString(id), "method": r.Method, "path": r.URL.RequestURI(),
		"content_type": r.Header.Get("Content-Type"), "body": body}
	path := "/machine/v1/t/" + threadID + "/call"
	var res callResult
	for tries := 0; ; tries++ {
		cctx, cancel := context.WithTimeout(ctx, 40*time.Second)
		status, _, err := a.post(cctx, path, c, &res)
		cancel()
		switch {
		case ctx.Err() != nil:
			wctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_, _, _ = a.post(wctx, path, map[string]any{"id": c["id"], "cancel": true}, nil)
			cancel()
			return res, http.StatusServiceUnavailable
		case err == nil && status == http.StatusOK:
			return res, http.StatusOK
		case err == nil && status == http.StatusAccepted:
			tries = 0 // running there: ask again
			continue
		case status == http.StatusBadRequest || status == http.StatusNotFound || status == http.StatusRequestEntityTooLarge:
			return res, status
		case tries >= 20:
			return res, http.StatusBadGateway
		}
		sleep(ctx, 3*time.Second)
	}
}

// buildLog batches image build output to the control plane (the project's build log).
type buildLog struct {
	a      *Agent
	pid    string
	build  string // the build command's id ("": a chat's start's build)
	thread string // the chat whose start is building ("" otherwise): the control plane keeps the start's build log (core buildattempts)
	lines  []string
	last   time.Time
}

func (a *Agent) buildLog(pid, thread string) *buildLog {
	return &buildLog{a: a, pid: pid, thread: thread}
}

func (l *buildLog) add(line string) {
	l.lines = append(l.lines, line)
	if len(l.lines) >= 50 || time.Since(l.last) > time.Second {
		l.flush()
	}
}

func (l *buildLog) flush() {
	if len(l.lines) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	body := map[string]any{"lines": l.lines}
	if l.build != "" {
		body["build_id"] = l.build
	}
	if l.thread != "" {
		body["thread_id"] = l.thread
	}
	_, _, _ = l.a.post(ctx, "/machine/v1/p/"+l.pid+"/log", body, nil)
	l.lines, l.last = nil, time.Now()
}
