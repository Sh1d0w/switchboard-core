package machine

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// A machine runs the images its control plane built (core/imageshare.go): its Docker pulls
// them from the control plane's registry, by digest, through a proxy here on loopback (Docker
// takes a registry in plain http only there), which forwards each request to the control plane
// with this machine's token, over the same checked route as everything else (serverTransport).
// An image Docker has already isn't fetched again; only the layers it lacks are. A machine on
// another kind of CPU than the control plane's gets no images to pull and builds its own.

// regProxy is the loopback proxy: read-only, and only for docker commands run with its
// password (pullEnv), not for anything else on this computer.
type regProxy struct {
	host string   // 127.0.0.1:<port>: the name Docker knows the images by
	env  []string // docker's environment for a pull
	srv  *http.Server

	mu     sync.Mutex
	pulled map[string]string // repository -> the digest pulled last (what tidyPulled keeps)
}

var regPortRe = regexp.MustCompile(`^[0-9]{1,5}$`)

// startRegistryProxy listens on the port it had before (so the images Docker has keep their
// names), or a new one.
func (a *Agent) startRegistryProxy(ctx context.Context) error {
	portFile := filepath.Join(a.DataDir, "registry-port")
	var ln net.Listener
	if b, err := os.ReadFile(portFile); err == nil && regPortRe.Match([]byte(strings.TrimSpace(string(b)))) {
		ln, _ = net.Listen("tcp", "127.0.0.1:"+strings.TrimSpace(string(b)))
	}
	if ln == nil {
		var err error
		if ln, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
			return err
		}
		if b, err := os.ReadFile(portFile); err == nil { // (its images keep that name until tidyPulled)
			if f, err := os.OpenFile(portFile+".old", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
				_, _ = f.Write(b)
				f.Close()
			}
		}
		_ = os.WriteFile(portFile, []byte(strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)+"\n"), 0o600)
	}
	pass := make([]byte, 24)
	_, _ = rand.Read(pass)
	password := hex.EncodeToString(pass)
	host := ln.Addr().String()
	env, err := core.RegistryDockerEnv(filepath.Join(a.RunDir, "docker"), host, password)
	if err != nil {
		ln.Close()
		return err
	}
	target, err := url.Parse(a.Server)
	if err != nil {
		ln.Close()
		return err
	}
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host = target.Scheme, target.Host
			pr.Out.URL.Path = strings.TrimRight(target.Path, "/") + "/machine/v1/registry" + pr.In.URL.Path
			pr.Out.URL.RawPath = ""
			pr.Out.Host = target.Host
			pr.Out.Header.Set("Authorization", "Bearer "+a.Token)
		},
		Transport: a.client.Transport,
	}
	p := &regProxy{host: host, env: env, pulled: a.loadPulled()}
	p.srv = &http.Server{ReadHeaderTimeout: 30 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
		if _, pw, ok := r.BasicAuth(); !ok || subtle.ConstantTimeCompare([]byte(pw), []byte(password)) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="switchboard"`)
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		if (r.Method != http.MethodGet && r.Method != http.MethodHead) || !strings.HasPrefix(r.URL.Path, "/v2/") && r.URL.Path != "/v2" {
			http.Error(w, "read-only", http.StatusMethodNotAllowed)
			return
		}
		rp.ServeHTTP(w, r)
	})}
	go func() { _ = p.srv.Serve(ln) }()
	go func() { <-ctx.Done(); p.srv.Close() }()
	a.reg = p
	return nil
}

func (a *Agent) pulledPath() string { return filepath.Join(a.DataDir, "pulled.json") }

func (a *Agent) loadPulled() map[string]string {
	m := map[string]string{}
	if b, err := os.ReadFile(a.pulledPath()); err == nil {
		_ = json.Unmarshal(b, &m)
	}
	return m
}

func (a *Agent) notePulled(repo, digest string) {
	a.reg.mu.Lock()
	defer a.reg.mu.Unlock()
	if a.reg.pulled[repo] == digest {
		return
	}
	a.reg.pulled[repo] = digest
	b, _ := json.Marshal(a.reg.pulled)
	if err := os.WriteFile(a.pulledPath(), b, 0o600); err != nil {
		log.Printf("images: %v", err)
	}
}

// checkPull refuses an image a start shouldn't name: another project's, or a base image under
// another name than this build's. base: it's the start's base image (the chat's own image may
// be the base image too: a lean chat's, or a project without a bootstrap script).
func (a *Agent) checkPull(p *core.ImagePull, projectID string, base bool) error {
	switch {
	case p == nil:
		return nil
	case !core.ValidRegistryRepo(p.Repo) || !core.ValidDigest(p.Digest) || !labelRe.MatchString(p.ID):
		return fmt.Errorf("bad image %q", p.Repo)
	case p.Repo == "sb/base" && p.Tag != a.images.BaseTag(), p.Repo != "sb/base" && p.Tag != "":
		return fmt.Errorf("bad image name for %q", p.Repo)
	case base && p.Repo != "sb/base", !base && p.Repo != "sb/base" && p.Repo != "sb/p-"+projectID:
		return fmt.Errorf("image %q isn't this project's", p.Repo)
	}
	return nil
}

// labelRe: a container's switchboard.image label (an image id, or what a build here was from).
var labelRe = regexp.MustCompile(`^[A-Za-z0-9:_.-]{0,200}$`)

// pullImage makes sure Docker has the image, pulling it when it hasn't (only the layers it
// lacks travel), and gives the base image its local tag. It returns the image's name here.
func (a *Agent) pullImage(ctx context.Context, p *core.ImagePull) (ref string, pulled bool, err error) {
	l := a.lock("image:" + p.Repo)
	l.Lock()
	defer l.Unlock()
	ref = a.reg.host + "/" + p.Repo + "@" + p.Digest
	if _, err := core.Docker(ctx, "image", "inspect", "--format", "{{.Id}}", ref); err != nil {
		pulled = true
		start := time.Now()
		// One download at a time on a machine, whatever the image: a project's image is built
		// on the base image, so two pulls at once fetch the same layers, and Docker's containerd
		// image store (a new install's default) fails one of them ("failed commit on ref …:
		// rename … no such file or directory"). The line is the bandwidth's anyway.
		pl := a.lock("pull")
		pl.Lock()
		defer pl.Unlock()
		prog := progressOf(ctx)
		l := &layerCount{}
		if prog != nil {
			l = &prog.layers // (one count for the start's downloads)
		}
		var last string
		for attempt := 0; ; attempt++ {
			cmd := exec.CommandContext(ctx, "docker", "pull", ref) // (its plain output: layer by layer, for a start's progress)
			cmd.Env = a.reg.env
			pr, pw := io.Pipe()
			cmd.Stdout, cmd.Stderr = pw, pw
			prog.report(core.PhasePulling, len(l.done), len(l.seen))
			out := make(chan string, 1)
			go func() {
				out <- pullLayers(pr, l, func(done, total int) { prog.report(core.PhasePulling, done, total) })
			}()
			err := cmd.Run()
			pw.Close()
			last = <-out
			if err == nil {
				break
			}
			// a layer another pull (a docker pull by hand, say) committed meanwhile: once more,
			// fetching only what's still missing
			if attempt == 0 && ctx.Err() == nil && pullRaced(last) {
				log.Printf("pulling %s: a layer was committed meanwhile, trying again", p.Repo)
				continue
			}
			return "", false, fmt.Errorf("pulling the image from the control plane: %v: %s", err, last)
		}
		l.pulled()
		prog.report(core.PhasePulling, len(l.done), len(l.seen))
		log.Printf("pulled %s@%s from the control plane (%s)", p.Repo, p.Digest[:19], time.Since(start).Round(time.Second))
	}
	// a tag too: an image known only by its digest counts as dangling (on Docker's classic
	// store), and any image prune would remove it, to be fetched again at the next start
	if _, err := core.Docker(ctx, "tag", ref, pulledTag(a.reg.host, p.Repo, p.Digest)); err != nil {
		return "", false, err
	}
	if p.Tag != "" {
		if _, err := core.Docker(ctx, "tag", ref, p.Tag); err != nil {
			return "", false, err
		}
		if pulled {
			o := a.storageOpts()
			o.BaseTag = p.Tag
			go core.PruneOldBases(o) // (earlier versions' base images, its own)
		}
	}
	a.notePulled(p.Repo, p.Digest)
	return ref, pulled, nil
}

// pullRaced: a pull failed because the same layer was being written by another pull (the
// containerd image store's commit of a blob another ingest already moved into place).
func pullRaced(out string) bool {
	return strings.Contains(out, "failed commit on ref") && strings.Contains(out, "no such file or directory")
}

// mustPull: a start's images aren't all here yet (it downloads one first).
func (a *Agent) mustPull(ctx context.Context, spec *core.ChatSpec) bool {
	for _, p := range []*core.ImagePull{spec.Base, spec.Pull} {
		if p == nil {
			continue
		}
		if _, err := core.Docker(ctx, "image", "inspect", "--format", "{{.Id}}", a.reg.host+"/"+p.Repo+"@"+p.Digest); err != nil {
			return true
		}
	}
	return false
}

// pulledTag names a pulled image here besides its digest: <proxy>/<repo>:<digest's first 12>.
func pulledTag(host, repo, digest string) string {
	return host + "/" + repo + ":" + strings.TrimPrefix(digest, "sha256:")[:12]
}

// chatImage is the image a chat starts from here: pulled (with the base image first, whose
// layers it shares), or, on a machine of another kind of CPU, built here.
func (a *Agent) chatImage(ctx context.Context, spec *core.ChatSpec, logs *buildLog) (string, error) {
	if spec.Pull == nil {
		img, err := a.images.Project(reportBuilds(ctx), spec.Image, logs.add)
		logs.flush()
		return img.Tag, err
	}
	if spec.Base != nil {
		if _, _, err := a.pullImage(ctx, spec.Base); err != nil {
			return "", err
		}
	}
	ref, pulled, err := a.pullImage(ctx, spec.Pull)
	if err != nil {
		return "", err
	}
	if pulled { // what this machine built before it pulled its images
		go core.PruneImages("switchboard/p-"+spec.ProjectID, "", a.hostLabel())
	}
	return ref, nil
}

// errBuildHere: the control plane has no image for this machine (another kind of CPU).
var errBuildHere = errors.New("build here")

// baseImage is the base image here, for git work and clean-ups: the one Docker has, or the
// control plane's (pulled), or one built here on a machine of another kind of CPU.
func (a *Agent) baseImage(ctx context.Context) (string, error) {
	tag := a.images.BaseTag()
	if _, err := core.Docker(ctx, "image", "inspect", "--format", "{{.Id}}", tag); err == nil {
		return tag, nil
	}
	p, err := a.askBase(ctx)
	if errors.Is(err, errBuildHere) {
		tag, _, err := a.images.Base(ctx, func(string) {})
		return tag, err
	}
	if err != nil {
		return "", err
	}
	if err := a.checkPull(p, "", true); err != nil {
		return "", err
	}
	if _, _, err := a.pullImage(ctx, p); err != nil {
		return "", err
	}
	return tag, nil
}

// askBase asks the control plane for the base image (it may build or push it first).
func (a *Agent) askBase(ctx context.Context) (*core.ImagePull, error) {
	for {
		var p core.ImagePull
		status, body, err := a.get(ctx, "/machine/v1/base", &p)
		switch {
		case err != nil:
			return nil, err
		case status == http.StatusNoContent:
			return nil, errBuildHere
		case status == http.StatusOK:
			return &p, nil
		case status != http.StatusAccepted:
			return nil, fmt.Errorf("the base image: %s", strings.TrimSpace(string(body)))
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// tidyPulled removes the pulled images this machine no longer needs: a project's older ones,
// and those of projects it no longer has (keep: the projects it holds; one starting here
// counts too). Each repository is tidied under the lock its pulls take, so an image being
// pulled for a start is never removed under it. Only this agent's own names go (its port now
// and before): another agent on the same Docker keeps its own. One a container still uses
// stays (Docker refuses) until a later gc.
func (a *Agent) tidyPulled(keep map[string]bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	// (all of them, untagged ones too, matched here: the stores' reference filters differ for
	// digest-only names, and the classic store lists an untagged image only with -a)
	out, err := core.Docker(ctx, "images", "-a", "--digests", "--format", "{{.Repository}}|{{.Tag}}|{{.Digest}}")
	if err != nil {
		return
	}
	own := a.ownRegistryHosts()
	for _, line := range strings.Fields(out) {
		f := strings.Split(line, "|")
		if len(f) != 3 {
			continue
		}
		full, tag, digest := f[0], f[1], f[2]
		host, repo, _ := strings.Cut(full, "/")
		if !core.ValidRegistryRepo(repo) || !core.ValidDigest(digest) || !own[host] {
			continue
		}
		pid, isProject := strings.CutPrefix(repo, "sb/p-")
		l := a.lock("image:" + repo)
		l.Lock()
		if isProject && !keep[pid] && !a.inUse(pid) {
			a.forgetPulled(repo)
		}
		a.reg.mu.Lock()
		cur := a.reg.pulled[repo]
		a.reg.mu.Unlock()
		if host != a.reg.host || cur != digest {
			names := []string{full + "@" + digest}
			if tag != "<none>" && tag != "" {
				names = append(names, full+":"+tag)
			}
			removed := false
			for _, n := range names { // (one at a time: removing one name may take the other with it)
				if _, err := core.Docker(ctx, "rmi", n); err == nil {
					removed = true
				}
			}
			if removed {
				log.Printf("removed the image %s@%s (no longer needed here)", repo, digest[:19])
			}
		}
		l.Unlock()
	}
	// a base image built here before, now replaced by the pulled one under its tag
	_, _ = core.Docker(ctx, "image", "prune", "-f", "--filter", "label=switchboard=1")
}

func (a *Agent) forgetPulled(repo string) {
	a.reg.mu.Lock()
	defer a.reg.mu.Unlock()
	if _, ok := a.reg.pulled[repo]; !ok {
		return
	}
	delete(a.reg.pulled, repo)
	b, _ := json.Marshal(a.reg.pulled)
	_ = os.WriteFile(a.pulledPath(), b, 0o600)
}

// ownRegistryHosts: the names this agent's pulls were made under (its proxy's port now, and
// the ports it had before: registry-port.old).
func (a *Agent) ownRegistryHosts() map[string]bool {
	own := map[string]bool{a.reg.host: true}
	if b, err := os.ReadFile(filepath.Join(a.DataDir, "registry-port.old")); err == nil {
		for _, p := range strings.Fields(string(b)) {
			if regPortRe.MatchString(p) {
				own["127.0.0.1:"+p] = true
			}
		}
	}
	return own
}

// pruneBuildCache, at most once an hour (core.PruneBuildCache).
func (a *Agent) pruneBuildCache() {
	a.mu.Lock()
	due := time.Since(a.prunedCache) > time.Hour
	if due {
		a.prunedCache = time.Now()
	}
	a.mu.Unlock()
	if due {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		core.PruneBuildCache(ctx)
	}
}
