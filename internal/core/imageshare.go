package core

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The base image is built once, here, and shared: a machine pulls it from this control
// plane's registry (registry.go), by digest, so every machine runs the very base image the
// control plane built, and a machine that has it already doesn't fetch it again. Each machine
// builds its projects' images FROM it itself, with the build secrets (workerbuilds.go). A
// machine on another kind of CPU can't run the base image built here: it builds its own, as
// before (machineSharesImages).

// ImagePull is an image a machine pulls from the control plane's registry.
type ImagePull struct {
	Repo   string `json:"repo"`          // sb/base
	Digest string `json:"digest"`        // its manifest (sha256:…): the machine runs exactly this
	ID     string `json:"id"`            // the control plane's image id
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
		tokenMinted(pass, time.Now().AddDate(100, 0, 0)) // (masked for as long as the server runs)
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

var pushDigestRe = lazyRegexp(`digest: (sha256:[0-9a-f]{64})`)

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

// machineSharesImages: the machine runs the base image built here (it has this computer's
// kind of CPU), and builds its projects' images on it. One that doesn't builds its own base
// image too, and so does one in a Docker app's VM, whose Docker can't reach its agent's registry.
func (e *Engine) machineSharesImages(machineID string) bool {
	if machineID == "" || machineID == store.LocalMachine {
		return true
	}
	m, err := e.st.Machine(machineID)
	return err != nil || m.Info.Provider == "" && !otherPlatform(m.Info.OS, m.Info.Arch)
}

// machineArch is a machine's CPU as Go names it ("": not known yet).
func (e *Engine) machineArch(machineID string) string {
	if machineID == "" || machineID == store.LocalMachine {
		return runtime.GOARCH
	}
	m, err := e.st.Machine(machineID)
	if err != nil {
		return ""
	}
	return m.Info.Arch
}

// publishBase is the base image (built here if needed) in the registry, as machines pull it.
func (e *Engine) publishBase(ctx context.Context) (*ImagePull, error) {
	if e.basePull != nil {
		return e.basePull(ctx)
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

// shareBase readies a start on a machine that runs the base image built here: the start names
// the base image in the registry, by digest; the machine builds the chat's image on it (the
// start's Image: script, build secrets, mark). The container is labelled with what its image
// was built from (specMark), as on a machine that builds its own base.
func (e *Engine) shareBase(ctx context.Context, spec *ChatSpec) error {
	bp, err := e.publishBase(ctx)
	if err != nil {
		return err
	}
	spec.Base, spec.ImageID = bp, e.specMark(spec)
	return nil
}

// specMark labels a start's container on a machine with what its image is built from: the
// start's own Image (requestKey), so the label is the image the machine was given to build
// even when a build secret or Rebuild changed the project's since (buildMark is the same for
// the project as it is now: staleImage compares the two).
func (e *Engine) specMark(spec *ChatSpec) string {
	if spec.Lean || strings.TrimSpace(spec.Image.Bootstrap) == "" {
		return "build:" + e.images.BaseTag()
	}
	return "build:" + e.requestKey(spec.Image)
}

// SharedBase is the base image for a machine that asks for it outside a start (its git work
// and clean-ups run in it), in the registry; nil for a machine that builds its own.
func (e *Engine) SharedBase(ctx context.Context, machineID string) (*ImagePull, error) {
	if !e.machineSharesImages(machineID) {
		return nil, nil
	}
	return e.publishBase(ctx)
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

// buildMark labels the container of a chat on a machine (which builds its project's image
// itself): what its image was built from (imageKey: base, script, build secrets, mark), since
// its id is the machine's. A lean chat, or a project without a script, runs the base image.
func (e *Engine) buildMark(t *store.Thread, p *store.Project) string {
	if leanChat(t) || strings.TrimSpace(p.Bootstrap) == "" {
		return "build:" + e.images.BaseTag()
	}
	return "build:" + e.imageKey(p)
}

// currentImage is what a chat's container should run now ("": can't tell), comparable with
// the switchboard.image label its container got (containerArgs): on a machine, what its image
// is built from (buildMark); here, the image's id. With Claude Code's mark while a Claude
// subscription is set up (withClaudeMark): a container from before it, or after it, restarts.
func (e *Engine) currentImage(t *store.Thread, p *store.Project, machine string) string {
	on, err := e.claudeWanted()
	if err != nil {
		return "" // (can't tell: no restart on a guess)
	}
	return withClaudeMark(e.currentBuild(t, p, machine), on)
}

// currentBuild is currentImage without Claude Code's mark.
func (e *Engine) currentBuild(t *store.Thread, p *store.Project, machine string) string {
	scripted := !leanChat(t) && strings.TrimSpace(p.Bootstrap) != ""
	if machine != "" && machine != store.LocalMachine {
		if scripted && p.BuildStatus != "ready" {
			return "" // (a script that doesn't build, or isn't built yet: no restart into it)
		}
		return e.buildMark(t, p)
	}
	tag := e.images.BaseTag()
	if tag == "" {
		return ""
	}
	if scripted { // (the image for the project as it is now: none here yet, no restart)
		baseID := e.cachedImageID(tag)
		if baseID == "" {
			return ""
		}
		if tag, _ = e.projectImageTag(p, baseID); tag == "" {
			return ""
		}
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
	// (a chat on the subscription's model is restarted all the same: its start then says why
	// Claude Code can't be had, rather than its turns failing on a missing binary)
	return cur != "" && img != cur && (isClaudeSub(e.st, t.ModelID) || !e.claudeMissingAccepted(rt.machine, img, cur))
}

// sweepRegistry keeps the base image (and the one before it, for an hour) and removes the
// rest: older bases, and the projects' images pushed before machines built their own (their
// layers the base shares stay).
func (e *Engine) sweepRegistry() {
	keys, err := e.st.SettingKeys("registry:sb/*")
	if err != nil {
		return
	}
	keep := map[string][]string{}
	now := time.Now().Unix()
	for _, k := range keys {
		repo := strings.TrimPrefix(k, "registry:")
		if repo != "sb/base" {
			_ = e.st.DeleteSettings(k) // (sb/p-*: machines build projects' images themselves now)
			continue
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
