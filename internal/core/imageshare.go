package core

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Images are built once, here, and shared: a machine pulls the image of a chat it starts
// from this control plane's registry (registry.go), by digest, so every machine runs the very
// image the control plane built, the build secrets never leave the control plane, and a
// machine that has the image already doesn't fetch it again. A machine on another kind of
// CPU can't run these: it builds its own, as before (machineSharesImages).

// ImagePull is an image a machine pulls from the control plane's registry.
type ImagePull struct {
	Repo   string `json:"repo"`          // sb/base or sb/p-<project>
	Digest string `json:"digest"`        // its manifest (sha256:…): the machine runs exactly this
	ID     string `json:"id"`            // the control plane's image id (its chats' containers are labelled with it)
	Tag    string `json:"tag,omitempty"` // the base image's local tag (switchboard/base:<hash>), which the machine gives it
}

// pushRecord is what this control plane last pushed to a repository: the local image and the
// digest the push gave it (never read back from a tag), and the image before it, kept in the
// registry for a while after (a start may be fetching it).
type pushRecord struct {
	ID        string `json:"id"`
	Digest    string `json:"digest"`
	Prev      string `json:"prev,omitempty"`
	PrevUntil int64  `json:"prev_until,omitempty"`
}

func (e *Engine) pushRecord(repo string) pushRecord {
	var r pushRecord
	_ = json.Unmarshal([]byte(e.st.Setting("registry:"+repo)), &r)
	return r
}

// pusher is the registry's write side: a listener on loopback that only this process's Docker
// pushes to (with a password of its own, in a Docker config only it uses).
type pusher struct {
	once sync.Once
	err  error
	host string   // 127.0.0.1:<port>
	env  []string // docker's environment for a push
	srv  *http.Server
}

func (e *Engine) startPusher() (*pusher, error) {
	p := &e.push
	p.once.Do(func() {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			p.err = err
			return
		}
		pass := randomHex(24)
		p.host = ln.Addr().String()
		env, err := registryDockerEnv(filepath.Join(e.cfg.RunDir, "docker"), p.host, pass)
		if err != nil {
			ln.Close()
			p.err = err
			return
		}
		p.env = env
		p.srv = &http.Server{Handler: e.reg.Handler(true, nil, pass), ReadHeaderTimeout: 30 * time.Second}
		go func() { _ = p.srv.Serve(ln) }()
	})
	return p, p.err
}

// RegistryDockerEnv is the environment for docker commands that talk to a loopback registry
// with a password: a Docker config of their own (0700, holding only that password), and the
// Docker host the user's own config points at (its context), which that config would lose.
func RegistryDockerEnv(dir, host, password string) ([]string, error) {
	return registryDockerEnv(dir, host, password)
}

func registryDockerEnv(dir, host, password string) ([]string, error) {
	_ = os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := SecureDir(dir); err != nil {
		return nil, err
	}
	cfg, _ := json.Marshal(map[string]any{"auths": map[string]any{host: map[string]string{
		"auth": base64.StdEncoding.EncodeToString([]byte("sb:" + password))}}})
	if err := os.WriteFile(filepath.Join(dir, "config.json"), cfg, 0o600); err != nil {
		return nil, err
	}
	var env []string
	for _, kv := range os.Environ() { // (a context named here wouldn't exist in that config)
		if !strings.HasPrefix(kv, "DOCKER_CONFIG=") && !strings.HasPrefix(kv, "DOCKER_CONTEXT=") {
			env = append(env, kv)
		}
	}
	env = append(env, "DOCKER_CONFIG="+dir)
	if os.Getenv("DOCKER_HOST") == "" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if h, err := docker(ctx, "context", "inspect", "--format", "{{.Endpoints.docker.Host}}"); err == nil && h != "" {
			env = append(env, "DOCKER_HOST="+h)
		}
	}
	return env, nil
}

func (e *Engine) closePusher() {
	if e.push.srv != nil {
		_ = e.push.srv.Close()
	}
}

var pushDigestRe = regexp.MustCompile(`digest: (sha256:[0-9a-f]{64})`)

// publishImage puts a local image in the registry (unless it's there already) and returns
// how machines pull it.
func (e *Engine) publishImage(ctx context.Context, local, repo string) (*ImagePull, error) {
	l := e.lock("publish:" + repo)
	l.Lock()
	defer l.Unlock()
	id := imageID(ctx, local)
	if id == "" {
		return nil, fmt.Errorf("the image %s isn't here", local)
	}
	rec := e.pushRecord(repo)
	if rec.ID == id && e.reg.HasManifest(repo, rec.Digest) {
		return &ImagePull{Repo: repo, Digest: rec.Digest, ID: id}, nil
	}
	ReportPhase(ctx, PhaseSending, nil)
	p, err := e.startPusher()
	if err != nil {
		return nil, fmt.Errorf("the image registry: %v", err)
	}
	_, tag, _ := strings.Cut(local, ":")
	if !regTagRe.MatchString(tag) {
		tag = "latest"
	}
	ref := p.host + "/" + repo + ":" + tag
	if _, err := docker(ctx, "tag", id, ref); err != nil { // (by id: a rebuild meanwhile can't swap it)
		return nil, err
	}
	defer func() { _, _ = docker(context.Background(), "rmi", ref) }() // (the name only: the image keeps its own)
	start := time.Now()
	cmd := exec.CommandContext(ctx, "docker", "push", ref)
	cmd.Env = p.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("pushing %s to the image registry: %v: %s", local, err, tail(strings.TrimSpace(string(out)), 600))
	}
	digest := ""
	if m := pushDigestRe.FindAllStringSubmatch(string(out), -1); len(m) > 0 {
		digest = m[len(m)-1][1]
	} else {
		digest = e.reg.TagDigest(repo, tag) // (only this process can push: see pusher)
	}
	if !e.reg.HasManifest(repo, digest) {
		return nil, fmt.Errorf("pushing %s: the registry doesn't have it after the push", local)
	}
	next := pushRecord{ID: id, Digest: digest}
	if rec.Digest != "" && rec.Digest != digest {
		next.Prev, next.PrevUntil = rec.Digest, time.Now().Add(regGrace).Unix()
	}
	b, _ := json.Marshal(next)
	if err := e.st.SetSetting("registry:"+repo, string(b)); err != nil {
		return nil, err
	}
	log.Printf("image %s is in the registry as %s@%s (%s)", local, repo, digest[:19], time.Since(start).Round(time.Second))
	return &ImagePull{Repo: repo, Digest: digest, ID: id}, nil
}

// machineSharesImages: the machine runs images built here (it has this computer's kind of
// CPU). One that doesn't builds its own (with the build secrets), as before.
func (e *Engine) machineSharesImages(machineID string) bool {
	if machineID == "" || machineID == store.LocalMachine {
		return true
	}
	m, err := e.st.Machine(machineID)
	return err != nil || m.Info.Arch == "" || m.Info.Arch == runtime.GOARCH
}

// shareChatImage readies a machine's start: the chat's image (built here if needed, as for a
// chat here) and the base image, both in the registry; the start names them by digest and
// carries no build secrets.
func (e *Engine) shareChatImage(ctx context.Context, t *store.Thread, p *store.Project, spec *ChatSpec) error {
	image, err := e.chatImage(ctx, t, p)
	if err != nil {
		return err
	}
	base, _, err := e.EnsureBaseImage(ctx, func(string) {})
	if err != nil {
		return err
	}
	bp, err := e.publishImage(ctx, base, "sb/base")
	if err != nil {
		return err
	}
	bp.Tag = base
	pull := bp
	if image != base {
		if pull, err = e.publishImage(ctx, image, "sb/p-"+p.ID); err != nil {
			return err
		}
	}
	spec.Base, spec.Pull, spec.ImageID = bp, pull, pull.ID
	spec.Image.Bootstrap, spec.Image.BuildSecrets = "", nil
	return nil
}

// SharedBase is the base image for a machine that asks for it outside a start (its git work
// and clean-ups run in it), in the registry; nil for a machine that builds its own.
func (e *Engine) SharedBase(ctx context.Context, machineID string) (*ImagePull, error) {
	if !e.machineSharesImages(machineID) {
		return nil, nil
	}
	base, _, err := e.EnsureBaseImage(ctx, func(string) {})
	if err != nil {
		return nil, err
	}
	bp, err := e.publishImage(ctx, base, "sb/base")
	if err != nil {
		return nil, err
	}
	bp.Tag = base
	return bp, nil
}

// baseJob is one machine's request for the base image under way (asked again while it builds).
type baseJob struct {
	done chan struct{}
	pull *ImagePull
	err  error
}

// sharedBaseJob starts SharedBase for a machine, or joins the one under way.
func (e *Engine) sharedBaseJob(machineID string) (*baseJob, error) {
	j := &baseJob{done: make(chan struct{})}
	if v, loaded := e.baseJobs.LoadOrStore(machineID, j); loaded {
		return v.(*baseJob), nil
	}
	if !e.goBG(func() {
		ctx, cancel := context.WithTimeout(e.bgCtx, 30*time.Minute)
		defer cancel()
		j.pull, j.err = e.SharedBase(ctx, machineID)
		e.baseJobs.Delete(machineID)
		close(j.done)
	}) {
		e.baseJobs.Delete(machineID)
		return nil, fmt.Errorf("the control plane is stopping")
	}
	return j, nil
}

// buildMark labels the container of a chat on a machine that builds its own images: what its
// image was built from (base, script, build secrets' names), since its id is the machine's.
func (e *Engine) buildMark(t *store.Thread, p *store.Project) string {
	if leanChat(t) {
		return "build:" + e.images.BaseTag()
	}
	return "build:" + e.imageKey(p)
}

// currentImage is what a chat's container should run now ("": can't tell), comparable with
// the switchboard.image label its container got (containerArgs).
func (e *Engine) currentImage(t *store.Thread, p *store.Project, machine string) string {
	if !e.machineSharesImages(machine) {
		if !leanChat(t) && p.BuildStatus != "ready" {
			return "" // (a script that doesn't build, or isn't built yet: no restart into it)
		}
		return e.buildMark(t, p)
	}
	tag := p.Image
	if leanChat(t) {
		tag = e.images.BaseTag()
	}
	if tag == "" {
		return ""
	}
	return e.cachedImageID(tag)
}

type cachedID struct {
	id string
	at time.Time
}

// cachedImageID is imageID, remembered for a while (it's asked before each message an idle
// chat is given); a build forgets the tag it built (forgetImageID).
func (e *Engine) cachedImageID(tag string) string {
	if v, ok := e.imageIDs.Load(tag); ok && time.Since(v.(cachedID).at) < 30*time.Second {
		return v.(cachedID).id
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	id := imageID(ctx, tag)
	if id != "" {
		e.imageIDs.Store(tag, cachedID{id, time.Now()})
	}
	return id
}

func (e *Engine) forgetImageID(tag string) { e.imageIDs.Delete(tag) }

// staleImage: the chat's container runs another image than a start would now: its project's
// image was built again (a new bootstrap script, Rebuild, a new base), or the container is
// from before containers were labelled (a label read as empty; one not read yet isn't stale). It's restarted when it's next given work while idle,
// like an older runner (runnerrenew.go).
func (e *Engine) staleImage(rt *threadRT) bool {
	t, err := e.st.Thread(rt.id)
	if err != nil {
		return false
	}
	p, err := e.st.Project(t.ProjectID)
	if err != nil {
		return false
	}
	img, known := rt.imageMark()
	if !known {
		return false
	}
	cur := e.currentImage(t, p, rt.machine)
	return cur != "" && img != cur
}

// sweepRegistry keeps each repository's current image (and the one before it, for an hour)
// and removes the rest: deleted projects', and older builds'.
func (e *Engine) sweepRegistry() {
	keys, err := e.st.SettingKeys("registry:sb/*")
	if err != nil {
		return
	}
	keep := map[string][]string{}
	now := time.Now().Unix()
	for _, k := range keys {
		repo := strings.TrimPrefix(k, "registry:")
		if pid, ok := strings.CutPrefix(repo, "sb/p-"); ok {
			if _, err := e.st.Project(pid); errors.Is(err, store.ErrNotFound) {
				_ = e.st.DeleteSettings(k) // (deleted: its images go)
				continue
			} else if err != nil {
				return // (can't tell what's current: next time)
			}
		}
		r := e.pushRecord(repo)
		keep[repo] = append(keep[repo], r.Digest)
		if r.Prev != "" && now < r.PrevUntil {
			keep[repo] = append(keep[repo], r.Prev)
		}
	}
	if freed, err := e.reg.GC(keep); err != nil {
		log.Printf("registry: %v", err)
	} else if freed > 0 {
		log.Printf("registry: removed %d MB of images no machine needs any more", freed>>20)
	}
}
