package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// docker runs the docker CLI and returns trimmed stdout.
func docker(ctx context.Context, args ...string) (string, error) {
	dockerFresh(args)
	args, err := bindArgs(args)
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, "docker", args...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return strings.TrimSpace(out.String()), fmt.Errorf("docker %s: %v: %s", args[0], err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

func git(dir string, args ...string) (string, error) { return gitEnv(dir, nil, args...) }

// gitEnv runs git non-interactively: the daemon has no terminal, so SSH must neither prompt
// for passphrases (BatchMode) nor for unknown host keys (accept-new: trust on first use,
// still refusing a key that changed). extra adds environment.
func gitEnv(dir string, extra []string, args ...string) (string, error) {
	return gitEnvCtx(context.Background(), dir, extra, args...)
}

// gitEnvCtx is gitEnv bounded by ctx as well as an overall 10 minutes (a hung remote must
// not hold locks forever). It is for git on the server's own repositories: git that reaches
// a project's repository URL runs through remoteGit (repopolicy.go) instead.
func gitEnvCtx(ctx context.Context, dir string, extra []string, args ...string) (string, error) {
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "SSH_ASKPASS=", "GIT_ASKPASS=")
	if ssh := sshCommand(); ssh != "" {
		env = append(env, "GIT_SSH_COMMAND="+ssh)
	}
	return runGit(ctx, dir, append(env, extra...), args...)
}

// runGit runs git with exactly env (plus Switchboard as author and committer), bounded by
// ctx and 10 minutes.
func runGit(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.WaitDelay = 5 * time.Second
	cmd.Dir = dir
	// (a copy: env may be shared, and appending in place would write into the caller's array)
	cmd.Env = append(env[:len(env):len(env)], "GIT_AUTHOR_NAME=Switchboard", "GIT_AUTHOR_EMAIL=switchboard@localhost",
		"GIT_COMMITTER_NAME=Switchboard", "GIT_COMMITTER_EMAIL=switchboard@localhost")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// sshCommand keeps the user's own SSH setup (GIT_SSH_COMMAND or core.sshCommand) and only
// adds the non-interactive options when there is none.
var sshCommand = sync.OnceValue(func() string {
	if os.Getenv("GIT_SSH_COMMAND") != "" {
		return ""
	}
	if out, err := exec.Command("git", "config", "--global", "--get", "core.sshCommand").Output(); err == nil && strings.TrimSpace(string(out)) != "" {
		return ""
	}
	return "ssh -o BatchMode=yes -o StrictHostKeyChecking=accept-new"
})

// redactURL removes credentials from a URL before it is shown or logged.
func redactURL(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.User != nil {
		u.User = nil
		return u.String()
	}
	return raw
}

// ---------- images ----------

func imageID(ctx context.Context, ref string) string {
	id, err := docker(ctx, "image", "inspect", "--format", "{{.Id}}", ref)
	if err != nil {
		return ""
	}
	return id
}

// EnsureBaseImage builds the base image from images/base if needed.
func (e *Engine) EnsureBaseImage(ctx context.Context, logf func(string)) (tag, id string, err error) {
	return e.images.Base(ctx, logf)
}

var generatedTag = lazyRegexp(`^[0-9a-f]{12}$`)

// pruneImages removes the older images Switchboard built for one repository (a project's
// previous bootstraps, previous base images), keeping keep. Only tags Switchboard generates
// are touched, and an image a container still uses stays (docker refuses to remove it).
// With an owner, only images labelled as that host's go: another control plane on this
// Docker has the same project ids (a project image's tag isn't unique to a server).
func pruneImages(repo, keep, owner string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	args := []string{"images", "--filter", "reference=" + repo + ":*", "--format", "{{.Repository}}:{{.Tag}}"}
	if owner != "" {
		args = append(args, "--filter", "label=switchboard.host="+owner)
	}
	out, err := docker(ctx, args...)
	if err != nil {
		return
	}
	for _, ref := range strings.Fields(out) {
		r, tag, ok := strings.Cut(ref, ":")
		if !ok || r != repo || ref == keep || !generatedTag.MatchString(tag) {
			continue
		}
		if _, err := docker(ctx, "rmi", ref); err == nil {
			log.Printf("removed old image %s", ref)
		}
	}
}

// pruneDangling removes the untagged images this server's builds left (Rebuild builds under
// the same tag, and the image it replaces loses its name). Only images labelled as owner's.
// pruneAllButNewest removes a repository's images but its newest, only owner's: a machine
// can't tell which image of a project is current (the control plane decides), but the newest
// is the one it built last.
func pruneAllButNewest(repo, owner string) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out, err := docker(ctx, "images", "--filter", "reference="+repo+":*", "--filter", "label=switchboard.host="+owner, "--format", "{{.Repository}}:{{.Tag}}")
	if err != nil {
		return
	}
	for _, ref := range strings.Fields(out) { // (newest first)
		if _, tag, ok := strings.Cut(ref, ":"); ok && generatedTag.MatchString(tag) {
			pruneImages(repo, ref, owner)
			return
		}
	}
}

// buildCacheAge: Switchboard's build cache unused this long is removed (PruneBuildCache).
const buildCacheAge = 24 * time.Hour

// switchboardBuildSteps matches the build cache records of Switchboard's own build steps (Docker
// describes each by its command): a project's bootstrap script, and the images' (images/base, vm,
// browser) by their marks: every RUN runs under `env SBBASE_IMAGE=1` (SBVM_, SBWEB_), every stage
// is named sbbase-… (sbvm-, sbweb-). Marks, not the steps' text: Docker keeps a record another one
// builds on, so one step missed at an image's end keeps nearly all of its cache, and what goes
// stale is the previous version's, whose text this version no longer has. Docker's build cache has
// no owner label: this is how a prune leaves other work's cache on a shared Docker alone. (No
// spaces: newer Dockerd's filter parser refuses them, so "." stands for each; no braces or commas
// either, which it splits on.) A step's number is padded to its stage's count ("[sbvm-rootfs
// 6/10]": up to two spaces of padding before a stage reaches 1000 steps), hence "..?.?" before it.
const switchboardBuildSteps = `(/sb/bootstrap\.sh|SBBASE_IMAGE=1|\[sbbase-[a-z-]+..?.?[0-9]+/[0-9]|SBVM_IMAGE=1|sbvm-(docker|rootfs|pack|out|engine-pack|engine|helper)..?.?[0-9]+/[0-9]|SBWEB_IMAGE=1|sbweb-(root|out)..?.?[0-9]+/[0-9]|` + unmarkedBaseSteps + `)`

// unmarkedBaseSteps matches the base image's steps as versions before its marks (2026-12-30)
// built them, whose cache is still on disks. It is history: a new step needs its mark, not a line
// here. (One step is left out: those versions' "apt-get install ca-certificates curl", too common
// a line to tell from another project's. Nothing of Switchboard's is held by it.)
const unmarkedBaseSteps = `npm.install.-g.opencode-ai@|ripgrep.procps.less.jq|ffmpeg.imagemagick.scrot.xvfb|RENDER_SHA256_AMD64|/usr/lib/switchboard/render|mkdir.-p./home/sb./sb|/out/opencode./usr/local/bin|chmod.0755./out/opencode|/out/gh./usr/local/bin/gh|/tmp/gh/gh./out/gh|` +
	`--error-on=any.update.&&.apt-get.install.-y.--no-install-recommends.ca-certificates.curl.&&.rm.-rf./var/lib/apt/lists/.$|update..&&.apt-get.install.-y.--no-install-recommends.ca-certificates.curl.cmake.g...make..&&.rm|` +
	`-o./tmp/whisper\.tgz..https.//github\.com/ggml-org/whisper\.cpp/|-o./out/ggml-large-v3-turbo|/out/whisper-cli./usr/local/bin|/out/./opt/whisper/models/|ls.-l./opt/whisper/models|` +
	`/etc/fonts/conf\.d/60-switchboard-weights|fonts-inter.fonts-montserrat.fonts-lato|libreoffice-writer-nogui.libreoffice-impress-nogui|/tmp/pptx\.whl|apt\.conf\.d/00switchboard|test...OPENCODE_DISABLE_MODELS_FETCH..=..1|` +
	`\[stage-(1.9/9|1.10/10|1.11/11|3.14/14|4.15/15|5.17/17|5.18/18)\].WORKDIR./work$`

var pruneFailed atomic.Bool

// pruneErr is why the last prune of Switchboard's build cache failed ("" once one works):
// a notice on the machine (dockerNotices), not only a line in the log.
var pruneErr atomic.Value

// notePrune keeps a prune's outcome: a failure is logged once and shown until one works.
func notePrune(err error) {
	if err == nil {
		pruneErr.Store("")
		return
	}
	msg := strings.TrimSpace(err.Error())
	if i := strings.LastIndex(msg, "\n"); i >= 0 {
		msg = strings.TrimSpace(msg[i+1:])
	}
	pruneErr.Store(msg)
	if !pruneFailed.Swap(true) { // (once: a Docker without BuildKit's filters says so every hour)
		log.Printf("build cache: %v", err)
	}
}

func pruneFailure() string {
	s, _ := pruneErr.Load().(string)
	return s
}

// PruneAllBuildCache removes all of Switchboard's build cache, however recent (a machine
// uninstalling itself).
func PruneAllBuildCache(ctx context.Context) error {
	_, err := pruneMatching(ctx, switchboardBuildSteps, 0)
	return err
}

// PruneBuildCache removes the build cache of Switchboard's builds that nothing used for a day,
// every hour, on the control plane and on machines. Builds run without the cache (Project), so
// what a bootstrap build leaves is never used again: the control plane, which builds every
// image, would keep a second copy of each layer it built, and a machine keeps what it built
// before it pulled its images. -a: with Docker's containerd image store a build's cache is a
// copy of the image's layer of its own, which Docker counts as shared with the image, and a
// prune without -a never removes those (a project's current image kept a copy as long as
// it was current: 7 GiB on a control plane with three projects' images, 2026-12-06).
func PruneBuildCache(ctx context.Context) {
	n, err := pruneMatching(ctx, switchboardBuildSteps, buildCacheAge)
	notePrune(err)
	if err == nil && n > 0 {
		log.Printf("removed Switchboard's build cache unused for a day (%s)", humanSize(n))
	}
}

// bootstrapSteps matches the build cache records of a project's bootstrap build only (its COPY
// and RUN of /sb/bootstrap.sh), not the base image's. (In parentheses: Docker's filter parser
// reads a value that starts with "/" as a /regexp/ and refuses the rest.)
const bootstrapSteps = `(/sb/bootstrap\.sh)`

// pruneBootstrapCache removes the build cache of bootstrap builds right after one, built or
// failed: they run without the cache, so it is never used again, and the next build (a retry)
// needs the room. A build still running keeps its own (Docker doesn't remove what's in use).
// bootstrapPrunes counts a build's prunes in the background (pruneBootstrapCache, a project
// build's pruneImages and pruneDangling, and a base build's PruneOldBases): tests wait for them
// before their Docker goes away.
var bootstrapPrunes pruneGroup

// pruneGroup is a sync.WaitGroup whose Go may come during a Wait (it then starts after it).
type pruneGroup struct {
	mu sync.Mutex
	wg sync.WaitGroup
}

func (g *pruneGroup) Go(f func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.wg.Go(f)
}

func (g *pruneGroup) Wait() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.wg.Wait()
}

func pruneBootstrapCache() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	_, err := pruneMatching(ctx, bootstrapSteps, 0)
	notePrune(err)
}

func pruneDangling(owner string) {
	if owner == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	_, _ = docker(ctx, "image", "prune", "-f", "--filter", "label=switchboard.host="+owner)
}

// sweepImages removes, every hour, this server's images that no project needs any more:
// those built from an earlier script or base (a base change leaves every project's image
// stale, and a project nobody opens again would keep its old one for good), the images of
// projects whose chats don't run here (their machines build their own: workerbuilds.go), and
// the untagged ones; and the registry's images no machine needs, and the project builds' cache.
// An image a container still uses stays until a later sweep. (Old bases go when a new base
// is built: another version of Switchboard on this Docker may still build on one.)
func (e *Engine) sweepImages() {
	e.goBG(func() {
		ctx, cancel := context.WithTimeout(e.bgCtx, 5*time.Minute)
		defer cancel()
		e.sweepImagesNow(ctx)
	})
}

func (e *Engine) sweepImagesNow(ctx context.Context) {
	e.sweepRegistry()
	PruneBuildCache(ctx)
	baseID := imageID(ctx, e.images.BaseTag())
	owner := e.hostLabel()
	if baseID == "" || owner == "" {
		return // (no base built here yet: nothing of ours to tell from stale)
	}
	ps, err := e.st.Projects()
	if err != nil {
		return
	}
	for _, listed := range ps {
		e.sweepProjectImages(listed.ID, baseID, owner)
	}
	pruneDangling(owner)
	pruneBootstrapCache() // (the project builds' cache: never used again, Project; one under way keeps its own)
}

// sweepProjectImages prunes one project's images, under the builder's lock (a build finishing
// meanwhile mustn't lose its new image) and with the project as it is now (its script may have
// just changed). Its current image stays when this computer runs its chats (projectRunsHere);
// the others go, the current one too: the machines that run its chats build their own
// (workerbuilds.go). One a container uses stays (Docker refuses).
func (e *Engine) sweepProjectImages(id, baseID, owner string) {
	l := e.images.lock("p:" + id)
	l.Lock()
	defer l.Unlock()
	p, err := e.st.Project(id)
	if err != nil {
		return // (deleted meanwhile: its deletion removes its images)
	}
	keep, ok := e.projectImageTag(p, baseID)
	if !ok {
		return // (can't tell which image is current: next time)
	}
	if !e.projectRunsHere(p.ID) {
		keep = ""
	}
	pruneImages("switchboard/p-"+p.ID, keep, owner)
}

// projectImageTag is the tag of a project's image for its script, build secrets and mark as
// they are now, on the base image baseID ("": a project without a script runs the base
// image); ok is false when it can't be told now.
func (e *Engine) projectImageTag(p *store.Project, baseID string) (string, bool) {
	if strings.TrimSpace(p.Bootstrap) == "" {
		return "", true
	}
	secs, err := e.st.Secrets(p.ID)
	if err != nil {
		return "", false
	}
	var names []string
	for _, s := range secs {
		if s.Scope == "build" {
			names = append(names, s.Name)
		}
	}
	return "switchboard/p-" + p.ID + ":" + projectImageHash(baseID, p.Bootstrap, names, e.imageMark(p)), true
}

// ImageUpToDate reports whether the project's image was built for its current script, build
// secrets, Rebuild count and base (on some machine: recordBuild).
func (e *Engine) ImageUpToDate(projectID string) bool {
	p, err := e.st.Project(projectID)
	if err != nil || p.BuildStatus != "ready" {
		return false
	}
	return e.st.Setting("built_key:"+p.ID) == e.imageKey(p)
}

// EnsureProjectImage returns the image for a project on this computer (a chat starting here),
// building it if the bootstrap text (or base image, build secrets, Rebuild count) changed, and
// records it on the project. threadID ("": no chat) is the chat's start's: the build is
// recorded as an attempt of it (buildattempts.go), so its log stays readable after the fact.
func (e *Engine) EnsureProjectImage(ctx context.Context, projectID string, force bool, threadID string) (string, error) {
	p, err := e.st.Project(projectID)
	if err != nil {
		return "", err
	}
	b, err := e.buildImage(ctx, store.LocalMachine, p, p.Bootstrap, force, threadID)
	if err != nil {
		return "", err
	}
	e.markWarmKey(store.LocalMachine, p.ID, b.key)
	if cur, cerr := e.st.Project(projectID); cerr == nil &&
		(b.built || cur.Image != b.res.Tag || cur.BuildStatus != "ready" || e.st.Setting("built_key:"+p.ID) != b.key) {
		e.recordBuild(p, b.key, b)
	}
	return b.res.Tag, nil
}

type imageBuild struct {
	res         ImageResult
	built       bool   // it was built now (not reused)
	log         string // this build's log, secrets masked ("" when reused)
	machine     string // where it was built
	machineName string
	// key: the image's identity that was built (requestKey: the script, build secrets and mark
	// as they were when the build was asked for, whatever changed while it ran)
	key string
	// lost: the build ended because its machine went offline or restarted (machineLost), which
	// isn't recorded as the project's failed build yet: lost() records it, for a caller that
	// doesn't give the build to a machine again
	lost func()
}

// maxBuildLog bounds a build's log kept while it runs (its end is what's recorded and shown).
const maxBuildLog = 1 << 20

// buildImage builds (or reuses) the project's image for script on a machine (this computer, or
// one in the pool: a "build" command, its log streamed back). A build is recorded on the project
// as it goes (building, then failed with its log) and streamed as build events, secrets masked;
// on success the caller records the image (recordBuild). The project's build state is its saved
// script's: a build that failed or stopped for another reason than that script (a proposed
// script's, which the project then doesn't get; a start that was stopped) puts the state back
// (settleBuild) rather than failing it, and one the server's stop cut is left for the next
// start (settleInterruptedBuilds).
//
// threadID ("": no chat) is the chat this build belongs to — a start's build, or a bootstrap
// proposal it made: the build is then recorded as an attempt of that chat (buildattempts.go),
// so its log — a failed one's, which the project doesn't keep — stays readable after the fact.
func (e *Engine) buildImage(ctx context.Context, machine string, p *store.Project, script string, force bool, threadID string) (imageBuild, error) {
	if threadID == "" {
		return e.buildForImage(ctx, machine, p, script, force, nil)
	}
	// (an attempt still running from an earlier start or proposal of this chat is cut: this
	// build's log begins now)
	_, _ = e.st.SettleThreadBuildAttempts(threadID, "a newer build of this chat's project began")
	a := &store.BuildAttempt{ProjectID: p.ID, ThreadID: threadID, Machine: machine,
		MachineName: e.machineName(machine), Status: "running", Started: time.Now().UnixMilli()}
	if err := e.st.PutBuildAttempt(a); err != nil {
		log.Printf("recording the image build of %s: %v", threadID, err)
		return e.buildForImage(ctx, machine, p, script, force, nil)
	}
	al := &attemptLog{e: e, id: a.ID, who: threadID}
	b, err := e.buildForImage(ctx, machine, p, script, force, al)
	al.flush() // (the attempt's log is whole before it is settled)
	e.settleBuildAttempt(a, err)
	return b, err
}

// settleBuildAttempt ends a chat's build attempt: built when the image came out (even when it
// was reused — the attempt then holds no log, and reads as "no build ran"), failed with its
// masked error when it didn't, interrupted when the server stopped under it. The log the build
// appended is kept (SettleBuildAttempt settles the row, it doesn't rewrite the log).
func (e *Engine) settleBuildAttempt(a *store.BuildAttempt, err error) {
	status, msg := "built", ""
	switch {
	case e.bgCtx.Err() != nil:
		status, msg = "interrupted", "the server stopped while the build was running"
	case err != nil:
		// (masked before clipped: a secret straddling the cut must not persist as its prefix)
		status, msg = "failed", clip(e.maskText(a.ProjectID, err.Error()), maxAttemptErr)
	}
	if serr := e.st.SettleBuildAttempt(a.ID, status, msg); serr != nil {
		log.Printf("ending the build attempt of %s: %v", a.ThreadID, serr)
	}
}

func (e *Engine) buildForImage(ctx context.Context, machine string, p *store.Project, script string, force bool, al *attemptLog) (imageBuild, error) {
	req := e.imageRequest(p, script)
	req.Force = force
	var logBuf bytes.Buffer
	var mu sync.Mutex // (a machine's lines arrive on its requests)
	b := imageBuild{machine: machine, machineName: e.machineName(machine), key: e.requestKey(req)}
	prevMachine, prevName := p.BuildMachine, p.BuildMachineName // (where the saved script's image was built)
	logf := func(line string) {
		mu.Lock()
		defer mu.Unlock()
		if !b.built {
			b.built = true
			if cur, err := e.st.Project(p.ID); err == nil { // (as it is now: the build may have waited for another)
				prevMachine, prevName = cur.BuildMachine, cur.BuildMachineName
				cur.BuildStatus, cur.BuildReason, cur.BuildMachine, cur.BuildMachineName = "building", "", machine, b.machineName
				_ = e.st.SetProjectBuild(cur)
			}
			e.Emit(p.ID, "", "build", map[string]any{"status": "building", "machine": machine, "machine_name": b.machineName}, false)
		}
		line = e.maskText(p.ID, line)
		if logBuf.Len() > maxBuildLog { // (a machine's lines, for up to an hour: only the end is kept)
			kept := tail(logBuf.String(), maxBuildLog/2)
			logBuf.Reset()
			logBuf.WriteString(kept)
		}
		logBuf.WriteString(line + "\n")
		e.Emit(p.ID, "", "build_log", map[string]string{"text": line}, true)
		if al != nil { // (the chat's own build: its attempt keeps the log, batched)
			al.add(line)
		}
	}
	var res ImageResult
	var err error
	if machine == store.LocalMachine {
		res, err = e.images.Project(ctx, req, logf)
	} else {
		var r BuildResult
		if r, err = e.buildRemote(ctx, machine, req, logf); err == nil {
			res = ImageResult{Tag: r.Tag, Hash: r.Hash, Took: time.Duration(r.Seconds) * time.Second}
			mu.Lock()
			b.built = b.built || r.Built
			mu.Unlock()
		}
	}
	mu.Lock()
	defer mu.Unlock()
	b.res = res
	if b.built {
		b.log = e.maskText(p.ID, tail(logBuf.String(), 20000))
	}
	if err != nil {
		cur, cerr := e.st.Project(p.ID)
		switch {
		case e.bgCtx.Err() != nil: // the server is stopping: nobody's fault, and nothing to tell
			return b, err
		case cerr != nil:
		case cur.Bootstrap != script || errors.Is(ctx.Err(), context.Canceled):
			// not the saved script's failure (a proposed script's, or the script changed
			// meanwhile), or the start that built it was stopped: the state the saved script has
			if cur.BuildStatus == "building" && cur.BuildMachine == machine {
				cur.BuildMachine, cur.BuildMachineName = prevMachine, prevName
				e.settleBuild(cur, "")
			}
		default:
			failed := func() {
				cur, cerr := e.st.Project(p.ID)
				if cerr != nil || cur.Bootstrap != script {
					return
				}
				cur.BuildStatus, cur.BuildReason, cur.BuildMachine, cur.BuildMachineName = "failed", "", machine, b.machineName
				if b.log != "" {
					cur.BuildLog = b.log
				}
				_ = e.st.SetProjectBuild(cur)
				e.Emit(p.ID, "", "build", map[string]any{"status": "failed", "error": e.maskText(p.ID, err.Error()), "machine": machine, "machine_name": b.machineName}, false)
			}
			if e.machineLost(machine, err) { // (not the script's failure: the caller may give it to a machine again)
				b.lost = failed
				return b, err
			}
			failed()
			return b, err
		}
		e.Emit(p.ID, "", "build", map[string]any{"status": "failed", "error": e.maskText(p.ID, err.Error()), "machine": machine, "machine_name": b.machineName}, false)
		return b, err
	}
	if b.built && machine == store.LocalMachine {
		e.forgetImageID(res.Tag) // (its chats' containers here now run an older image: staleImage)
	}
	return b, nil
}

type lineWriter struct {
	buf []byte
	fn  func(string)
}

func (w *lineWriter) Write(b []byte) (int, error) {
	w.buf = append(w.buf, b...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		w.fn(string(w.buf[:i]))
		w.buf = w.buf[i+1:]
	}
	return len(b), nil
}

func (w *lineWriter) Flush() {
	if len(w.buf) > 0 {
		w.fn(string(w.buf))
		w.buf = nil
	}
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

// ---------- repo mirrors & workspaces ----------
//
// Each project repo has a bare mirror at projects/<id>/repos/<name>.git, mounted into
// containers at /sb/repos/<name>.git and used as `origin`. The host only ever creates a
// mirror (from the host-only upstream copy of the user's URL, cloned under the repository
// policy, before any agent can touch it). Everything else — cloning into /work/<name>, checking out sb/<chat-id>,
// publishing the branch — runs inside the chat's container, because the mirrors and
// workspaces are agent-writable and host git there would run agent-planted hooks/config.

// (never starting with a dot: /work/.opencode, .claude, .agents… are read as configuration)
var repoNameRe = lazyRegexp(`^[A-Za-z0-9_-][A-Za-z0-9._-]{0,63}$`)

// ProjectRepos returns the project's repos, or one implicit repo named after the project.
func ProjectRepos(p *store.Project) []store.Repo {
	if len(p.Repos) > 0 {
		return p.Repos
	}
	return []store.Repo{{Name: slug(p.Name)}}
}

// ValidateRepos checks names are unique and path-safe, branches are usable names, and that URLs carry no credentials
// (those belong in a connection; a URL is stored and shown in places). What a URL may name
// is the repository policy's (CheckNewRepos, repopolicy.go).
func ValidateRepos(repos []store.Repo) error {
	seen := map[string]bool{}
	for _, r := range repos {
		if u, err := url.Parse(r.URL); err == nil && u.User != nil && u.Scheme != "" && u.Scheme != "ssh" {
			if _, hasPass := u.User.Password(); hasPass || u.Scheme == "https" || u.Scheme == "http" {
				return fmt.Errorf("repository %q: remove the credentials from the URL and connect GitHub/GitLab in Settings → Git instead", r.Name)
			}
		}
		if !repoNameRe.MatchString(r.Name) || r.Name == "." || r.Name == ".." {
			return fmt.Errorf("invalid repo name %q (letters, digits, . _ - only, not starting with a dot)", r.Name)
		}
		if "/work/"+r.Name == AttachmentsDir {
			return fmt.Errorf("the repo name %q is reserved (the user's attachments go there)", r.Name)
		}
		if seen[r.Name] {
			return fmt.Errorf("duplicate repo name %q", r.Name)
		}
		if r.Branch != "" && !RepoBranchOK(r.Branch) {
			return fmt.Errorf("repository %q: %q isn't a branch name Switchboard can use (letters, digits, . _ / -; not sb/…)", r.Name, r.Branch)
		}
		seen[r.Name] = true
	}
	return nil
}

func slug(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		out = "repo"
	}
	if len(out) > 40 {
		out = out[:40]
	}
	return out
}

func (e *Engine) reposDir(projectID string) string {
	return filepath.Join(e.projectDir(projectID), "repos")
}

func (e *Engine) mirrorPath(projectID, name string) string {
	return filepath.Join(e.reposDir(projectID), name+".git")
}

// buildMirror makes a repository's mirror, the bare copy the project's chats share: a clone of
// the host-only upstream copy with the recorded branches upstream still has the commits of, or
// a fresh seeded repository. Agents can write the mirrors, so host git never runs in or under
// them: this one is built in a host-only staging directory and renamed into place, after clear
// (nil: none) made room for it there.
func (e *Engine) buildMirror(ctx context.Context, p *store.Project, r store.Repo, m string, recorded []RecordedRef, clear func() error) error {
	if !e.repoSavedNow(p.ID, r.Name) {
		return nil // (the repository left the project while the caller held its snapshot: the sweep is moving its data aside)
	}
	stage, err := os.MkdirTemp(e.spoolDir(), "mirror-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	built := filepath.Join(stage, "x.git")
	if r.URL != "" {
		// The mirror starts as a local copy of the host-only upstream cache. --no-hardlinks:
		// the mirror must not share files with it.
		l := e.lock("upstream:" + e.upstreamPath(p.ID, r.Name)) // (as refreshUpstream, which may clone it too)
		err := lockCtx(ctx, l)
		if err == nil {
			err = e.ensureUpstream(ctx, p, r)
			l.Unlock()
		}
		if err != nil {
			return err
		}
		if _, err := gitEnvCtx(ctx, stage, nil, "clone", "--bare", "--quiet", "--no-hardlinks", "--", e.upstreamPath(p.ID, r.Name), built); err != nil {
			return err
		}
		if _, err := git(built, "rev-parse", "-q", "--verify", "HEAD^{commit}"); err != nil { // (the remote's names a branch it doesn't have)
			first, _ := git(built, "for-each-ref", "--count=1", "--format=%(refname:lstrip=2)", "refs/heads")
			for _, b := range []string{r.Branch, first} {
				if _, err := git(built, "rev-parse", "-q", "--verify", "refs/heads/"+b+"^{commit}"); b == "" || err != nil {
					continue
				}
				if _, err := git(built, "symbolic-ref", "HEAD", "refs/heads/"+b); err != nil {
					return err
				}
				break
			}
		}
		for _, x := range recorded {
			if _, err := git(built, "update-ref", x.Ref, x.SHA); err != nil {
				return err
			}
		}
	} else if err := seedRepo(stage, built, r.Name); err != nil {
		return err
	}
	if err := os.Chmod(built, 0o700); err != nil {
		return err
	}
	if o := projectOwner(e.reposDir(p.ID)); o != procOwner() { // (chats write it: chatuser.go)
		if err := ownTree(built, o, -1); err != nil {
			return err
		}
	}
	if clear != nil {
		if err := clear(); err != nil {
			return err
		}
	}
	return os.Rename(built, m) // fails if something took the name meanwhile
}

// seedRepo makes a bare repository with one commit at dst, working in stage (host-only).
func seedRepo(stage, dst, name string) error {
	if _, err := git(stage, "init", "--bare", "-q", "-b", "main", dst); err != nil {
		return err
	}
	seed := filepath.Join(stage, "seed")
	if _, err := git(stage, "init", "-q", "-b", "main", seed); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("# "+name+"\n\nCreated by Switchboard.\n"), 0o644); err != nil {
		return err
	}
	if _, err := git(seed, "add", "-A"); err != nil {
		return err
	}
	if _, err := git(seed, "commit", "-q", "-m", "Initial commit"); err != nil {
		return err
	}
	_, err := git(seed, "push", "-q", dst, "main")
	return err
}

// parentBranch is the branch a helper starts from: its parent's latest committed work. A
// lean parent has none: its helpers start from the project's base, sb/main (base.go).
func (e *Engine) parentBranch(t *store.Thread) string {
	if t.ParentID == "" {
		return ""
	}
	p, err := e.st.Thread(t.ParentID)
	if err != nil {
		return ""
	}
	if e.leanNow(p) || e.isTidy(t) { // (a memory tidy checks facts against the base)
		return mainBranch
	}
	return p.Branch
}

// ---------- memory ----------

func (e *Engine) ensureMemory(projectID string) error {
	d := e.memoryDir(projectID)
	if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
		return nil
	}
	if err := mkdirChatReads(filepath.Join(d, "notes")); err != nil { // (chats read it: chatuser.go)
		return err
	}
	// (a pre-git folder from the old layout: MEMORY.md may still hold the rules section.
	// migrateMemoryLayout skips folders without .git, and seeding a blank RULES.md first would
	// make it skip this one for good — so the split happens here, before anything is committed)
	if mem, err := os.ReadFile(filepath.Join(d, indexFile)); err == nil {
		if _, err := os.Stat(filepath.Join(d, rulesFile)); err != nil {
			rules, facts := splitRulesSection(string(mem))
			if err := os.WriteFile(filepath.Join(d, rulesFile), []byte(rules), 0o644); err != nil {
				return err
			}
			if facts != string(mem) {
				if err := os.WriteFile(filepath.Join(d, indexFile), []byte(facts), 0o644); err != nil {
					return err
				}
			}
			e.memIndexed.Delete(projectID) // (indexed again as it's first searched)
		}
	}
	// (a folder that existed before git: its files are kept as they are and go into the
	// initial commit, so there's something to roll back to)
	seed := func(name, tpl string) error {
		p := filepath.Join(d, name)
		if _, err := os.Stat(p); err == nil {
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return os.WriteFile(p, []byte(tpl), 0o644)
	}
	if err := seed(rulesFile, rulesTemplate); err != nil {
		return err
	}
	if err := seed(indexFile, memoryTemplate); err != nil {
		return err
	}
	if _, err := git(d, "init", "-q", "-b", "main"); err != nil {
		return err
	}
	if _, err := git(d, "add", "-A"); err != nil {
		return err
	}
	_, err := git(d, "commit", "-q", "-m", "Initialise memory")
	return err
}

// memRel is a memory path as MemoryList reports it (cleaned, relative).
func memRel(rel string) string { return strings.TrimPrefix(filepath.Clean("/"+rel), "/") }

// safeMemPath resolves a memory path, refusing anything that escapes the memory dir.
func (e *Engine) safeMemPath(projectID, rel string) (string, error) {
	rel = strings.TrimPrefix(filepath.Clean("/"+rel), "/")
	if rel == "" || rel == "." || strings.HasPrefix(rel, ".git") {
		return "", fmt.Errorf("invalid memory path")
	}
	if !strings.HasSuffix(rel, ".md") {
		return "", fmt.Errorf("memory files must end in .md")
	}
	return filepath.Join(e.memoryDir(projectID), rel), nil
}

func (e *Engine) MemoryRead(projectID, rel string) (string, error) {
	if err := e.ensureMemory(projectID); err != nil {
		return "", err
	}
	p, err := e.safeMemPath(projectID, rel)
	if err != nil {
		return "", err
	}
	b, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		return "", store.ErrNotFound
	}
	return string(b), err
}

func (e *Engine) MemoryWrite(projectID, threadID, rel, content, reason string) error {
	l := e.lock("memory:" + projectID) // parallel helpers would collide on git's index.lock
	l.Lock()
	defer l.Unlock()
	return e.memoryWriteLocked(projectID, threadID, rel, content, reason)
}

// MemoryEdit changes one memory file in place under the memory lock, so agents saving at
// the same time never overwrite each other's entries: old (which must occur exactly once)
// becomes new (empty: old is removed), or with old empty, new is appended as a line
// (creating the file).
// It isn't checked (agents' edits go through AgentMemoryEdit); the user's answer to a
// memory tidy's question about a rule is applied with it.
func (e *Engine) MemoryEdit(projectID, threadID, rel, old, new, reason string) error {
	return e.AgentMemoryEdit(projectID, threadID, rel, old, new, reason, true)
}

// AgentMemoryWrite is an agent's memory_write: unless force, it's refused when it adds a
// near-duplicate of an entry (memdedup.go).
func (e *Engine) AgentMemoryWrite(projectID, threadID, rel, content, reason string, force bool) error {
	_, err := e.AgentMemoryWriteSummary(projectID, threadID, rel, content, reason, force)
	return err
}

// AgentMemoryWriteSummary is an agent's memory_write, reporting what changed (memDiffSummary)
// and warning about over-long lines (memLineWarning). The whole file is replaced in one
// validated call, up to maxMemoryContent: a tidy's rework of a file goes in one call, not in
// many one-line edits.
func (e *Engine) AgentMemoryWriteSummary(projectID, threadID, rel, content, reason string, force bool) (string, error) {
	for _, s := range []string{content, rel} { // (scanned apart: a join could match across the boundary)
		if f := toolCallFragment.FindString(s); f != "" {
			return "", memFragmentError(f)
		}
	}
	if len(content) > maxMemoryContent {
		return "", fmt.Errorf("Not saved: the file would be %d bytes, over the %d-byte limit for a whole-file write "+
			"(memory is small and line-based). Keep the file under the limit, or move detail into notes/", len(content), maxMemoryContent)
	}
	summary, err := e.agentMemoryChange(projectID, threadID, rel, reason, force, nil, func(string) (string, error) { return content, nil })
	if err != nil {
		return "", err
	}
	if w := memLineWarning(rel, content); w != "" {
		summary += "\n\n" + w
	}
	return summary, nil
}

// AgentMemoryEdit is an agent's memory_edit (see MemoryEdit), checked for duplicates
// unless force.
func (e *Engine) AgentMemoryEdit(projectID, threadID, rel, old, new, reason string, force bool) error {
	_, err := e.AgentMemoryEditSummary(projectID, threadID, rel, old, new, reason, force)
	return err
}

// AgentMemoryEditSummary is an agent's memory_edit, reporting what changed
// (memDiffSummary) and warning about the over-long lines it results in (memLineWarningEdit).
func (e *Engine) AgentMemoryEditSummary(projectID, threadID, rel, old, new, reason string, force bool) (string, error) {
	for _, s := range []string{new, rel} { // (scanned apart: a join could match across the boundary)
		if f := toolCallFragment.FindString(s); f != "" {
			return "", memFragmentError(f)
		}
	}
	// the warning is about the lines the edit results in, not just its new text: replacing part
	// of a line keeps the rest of it, so only cur and next together show those — check is the
	// one place both are in hand.
	var warn string
	summary, err := e.agentMemoryChange(projectID, threadID, rel, reason, force, func(cur, next string) error {
		if err := verifyMemoryEdit(rel, cur, old, new, next); err != nil {
			return err
		}
		warn = memLineWarningEdit(rel, cur, next)
		return nil
	}, func(cur string) (string, error) {
		return applyMemoryEdit(rel, cur, old, new)
	})
	if err != nil {
		return "", err
	}
	if warn != "" {
		summary += "\n\n" + warn
	}
	return summary, nil
}

// agentMemoryChange applies an agent's change to a memory file under the memory lock and
// returns a summary of what changed. check (when set) verifies the change took before
// anything is written; the write itself is verified in commitMemory before it's committed.
func (e *Engine) agentMemoryChange(projectID, threadID, rel, reason string, force bool, check func(cur, next string) error, change func(cur string) (string, error)) (string, error) {
	read := func() (string, bool, error) {
		cur, err := e.MemoryRead(projectID, rel)
		if errors.Is(err, store.ErrNotFound) {
			return "", false, nil
		}
		return cur, err == nil, err
	}
	var tidy *tidyRun // a memory tidy: it keeps every rule, force or not
	if threadID != "" {
		tidy = e.tidyRunOf(threadID)
	}
	l := e.lock("memory:" + projectID)
	l.Lock()
	defer l.Unlock()
	cur, existed, err := read()
	if err != nil {
		return "", err
	}
	next, err := change(cur)
	if err != nil {
		return "", err
	}
	if next == cur {
		if !existed {
			return "", fmt.Errorf("Not saved: %s would be a new, empty file. Nothing was written", memRel(rel))
		}
		return "", fmt.Errorf("Not saved: nothing would change in %s. Nothing was written", memRel(rel))
	}
	if check != nil {
		if err := check(cur, next); err != nil {
			return "", withAttempt(err, rel, cur, next, existed)
		}
	}
	if threadID != "" {
		if err := e.checkMemoryWrite(tidy, projectID, threadID, rel, cur, next, existed, force); err != nil {
			return "", withAttempt(err, rel, cur, next, existed)
		}
	}
	if err := e.memoryWriteLocked(projectID, threadID, rel, next, reason); err != nil {
		return "", withAttempt(e.undoUncommitted(projectID, rel, cur, next, existed, err), rel, cur, next, existed)
	}
	return memDiffSummary(rel, cur, next, existed), nil
}

// undoUncommitted puts an agent's change back when it was written but git didn't commit it (err),
// so that "Not saved" is true and the same call can be made again. (The work log's writes stay:
// the next commit takes them along.)
func (e *Engine) undoUncommitted(projectID, rel, cur, next string, existed bool, err error) error {
	p, perr := e.safeMemPath(projectID, rel)
	if perr != nil {
		return err
	}
	if got, rerr := os.ReadFile(p); rerr != nil || string(got) != next {
		return err // (commitMemory rolled it back itself)
	}
	if rerr := e.restoreMemoryFile(p, []byte(cur), existed); rerr != nil {
		return fmt.Errorf("%s was written but not committed (%v), and restoring its previous state failed too (%v). Read the file before you go on", memRel(rel), err, rerr)
	}
	_, _ = git(e.memoryDir(projectID), "reset", "-q")
	e.indexMemoryFile(projectID, memRel(rel))
	e.memoryChanged(projectID)
	return fmt.Errorf("Not saved: %s could not be committed (%v). Rolled back to its previous state", memRel(rel), err)
}

// applyMemoryEdit is MemoryEdit's change to a file's text: old (exactly once) becomes new,
// or with old empty, new is appended as a line. A line break at old's or new's end neither
// joins the lines around the change nor adds a blank one.
func applyMemoryEdit(rel, cur, old, new string) (string, error) {
	switch n := strings.Count(cur, old); {
	case old == "" && strings.TrimSpace(new) == "":
		return "", fmt.Errorf("Not saved: `old` and `new` are both empty, so there's nothing to append or remove. "+
			"To remove text, give it exactly as `old`, with `new` empty; to append a line, give it as `new`, with `old` left out. Nothing was written to %s", rel)
	case old == "":
		if cur != "" && !strings.HasSuffix(cur, "\n") {
			cur += "\n"
		}
		return cur + strings.Trim(new, "\n") + "\n", nil
	case strings.TrimSpace(old) == "":
		return "", fmt.Errorf("Not saved: `old` is only whitespace. To remove blank lines, include the text around them in `old` "+
			"and give the same text without them as `new`. Nothing was written to %s", rel)
	case n == 0:
		return "", fmt.Errorf("Not saved: the text in `old` isn't in %s (read it again: it may have changed). Nothing was written", rel)
	case n > 1:
		return "", fmt.Errorf("Not saved: the text in `old` occurs %d times in %s: include more of the surrounding text. Nothing was written", n, rel)
	default:
		i := strings.Index(cur, old)
		pre, post := cur[:i], cur[i+len(old):]
		startsLine, endsLine := pre == "" || strings.HasSuffix(pre, "\n"), post == "" || strings.HasPrefix(post, "\n")
		if strings.HasSuffix(new, "\n") && !strings.HasSuffix(old, "\n") && strings.HasPrefix(post, "\n") {
			new = strings.TrimSuffix(new, "\n")
		}
		switch {
		case new == "" && startsLine && !strings.HasSuffix(old, "\n"):
			post = strings.TrimPrefix(post, "\n") // a whole line removed: its line break goes too
		case new == "":
			if !startsLine && !endsLine && (strings.HasPrefix(old, "\n") || strings.HasSuffix(old, "\n")) {
				new = "\n"
			}
		default:
			if strings.HasPrefix(old, "\n") && !strings.HasPrefix(new, "\n") && pre != "" {
				new = "\n" + new
			}
			if strings.HasSuffix(old, "\n") && !strings.HasSuffix(new, "\n") {
				new += "\n"
			}
		}
		return pre + new + post, nil
	}
}

func (e *Engine) memoryWriteLocked(projectID, threadID, rel, content, reason string) error {
	if err := e.commitMemory(projectID, threadID, rel, content, reason, memAuthor(threadID), memBy(threadID)); err != nil {
		return err
	}
	e.memoryWritten(projectID, threadID)
	return nil
}

// writeMemoryAs writes a memory file for Switchboard itself (the work log), under the memory
// lock: its own author, and no agent's write counted toward a tidy.
func (e *Engine) writeMemoryAs(projectID, rel, content, reason, author, by string) error {
	return e.commitMemory(projectID, "", rel, content, reason, author, by)
}

// commitMemory writes a memory file, indexes it and commits it (under the memory lock).
func (e *Engine) commitMemory(projectID, threadID, rel, content, reason, author, by string) error {
	if err := e.ensureMemory(projectID); err != nil {
		return err
	}
	p, err := e.safeMemPath(projectID, rel)
	if err != nil {
		return err
	}
	if err := mkdirChatReads(filepath.Dir(p)); err != nil {
		return err
	}
	// (a write that didn't take must never become a commit: the previous state is kept so a
	// mismatch can be rolled back to, raw — a rollback goes no guard's way)
	prev, prevErr := os.ReadFile(p)
	if prevErr != nil && !errors.Is(prevErr, os.ErrNotExist) {
		return prevErr
	}
	hadPrev := prevErr == nil
	if err := e.writeMemoryFile(p, content); err != nil {
		// (a failed write can leave the file truncated or half-written: the old state goes back)
		if rerr := e.restoreMemoryFile(p, prev, hadPrev); rerr != nil {
			return fmt.Errorf("Not saved: %s could not be written (%v), and restoring its previous state failed too (%v): the file may hold partial content. Nothing was committed; the memory git history is unchanged", rel, err, rerr)
		}
		return fmt.Errorf("Not saved: %s could not be written (%v). Nothing was committed; the file is as it was before", rel, err)
	}
	if e.memWriteProbe != nil {
		e.memWriteProbe(p)
	}
	if got, err := os.ReadFile(p); err != nil || string(got) != content {
		var why string
		if err != nil {
			why = fmt.Sprintf("could not be read back after it was written (%v)", err)
		} else {
			why = fmt.Sprintf("holds different content after it was written (%d of %d bytes)", len(got), len(content))
		}
		if rerr := e.restoreMemoryFile(p, prev, hadPrev); rerr != nil {
			return fmt.Errorf("Not saved: %s %s, and rolling it back failed too (%v): the file may hold the bad content. Nothing was committed; the memory git history is unchanged", rel, why, rerr)
		}
		return fmt.Errorf("Not saved: %s %s. Rolled back to its previous state; nothing was committed. Read the file, then try again", rel, why)
	}
	e.indexMemoryFile(projectID, memRel(rel)) // searchable even if the git commit below fails
	e.memoryChanged(projectID)
	d := e.memoryDir(projectID)
	if _, err := git(d, "add", "-A"); err != nil {
		return err
	}
	if reason == "" {
		reason = "update " + rel
	}
	if out, err := git(d, "commit", "-q", "-m", reason, "--author", author); err != nil && !strings.Contains(out, "nothing to commit") {
		return err
	}
	e.Emit(projectID, threadID, "memory_write", map[string]string{"path": rel, "reason": reason, "by": by}, false)
	return nil
}

// writeMemoryFile writes a memory file (the pre-write probe is tests': a failed os.WriteFile
// can leave the file truncated or half-written).
func (e *Engine) writeMemoryFile(p, content string) error {
	if e.memPreWriteProbe != nil {
		if err := e.memPreWriteProbe(p); err != nil {
			return err
		}
	}
	return os.WriteFile(p, []byte(content), 0o644)
}

// restoreMemoryFile puts a memory file back to its pre-write state after a write that didn't
// take: raw, past every guard — a rollback must not be refused by what it's repairing — and
// verified like any write: a restore that didn't take is an error, never a "Rolled back".
func (e *Engine) restoreMemoryFile(p string, prev []byte, hadPrev bool) error {
	if hadPrev {
		if err := os.WriteFile(p, prev, 0o644); err != nil {
			return err
		}
	} else if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if e.memRestoreProbe != nil {
		e.memRestoreProbe(p)
	}
	if hadPrev {
		got, err := os.ReadFile(p)
		if err != nil {
			return fmt.Errorf("the restored file could not be read back (%v)", err)
		}
		if !bytes.Equal(got, prev) {
			return errors.New("the file still doesn't hold its previous content after the restore")
		}
		return nil
	}
	if _, err := os.Stat(p); err == nil {
		return errors.New("the file is still there after the remove")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// memBy is who changed memory, as events say it: "user" or "agent <chat id>".
func memBy(threadID string) string {
	if threadID == "" {
		return "user"
	}
	return "agent " + threadID
}

// memAuthor is a memory commit's author (memoryTidyCommits finds an agent's by it).
func memAuthor(threadID string) string {
	if threadID == "" {
		return "user <user@switchboard.local>"
	}
	return "agent " + threadID + " <agent-" + threadID + "@switchboard.local>"
}

// MemoryDelete removes a memory file (the user's editor); git keeps its history.
func (e *Engine) MemoryDelete(projectID, rel string) error {
	return e.memoryDelete(projectID, "", rel, "")
}

// memoryDelete removes a memory file for the user ("" threadID) or an agent (the memory
// tidy, which removes notes nothing points to).
func (e *Engine) memoryDelete(projectID, threadID, rel, reason string) error {
	l := e.lock("memory:" + projectID)
	l.Lock()
	defer l.Unlock()
	if err := e.ensureMemory(projectID); err != nil {
		return err
	}
	p, err := e.safeMemPath(projectID, rel)
	if err != nil {
		return err
	}
	switch memRel(rel) {
	case indexFile:
		return fmt.Errorf("MEMORY.md holds the project's facts; edit it instead")
	case rulesFile:
		return fmt.Errorf("RULES.md holds the user's rules; edit it instead")
	}
	if r := memRel(rel); threadID != "" && (strings.HasPrefix(r, workDir) || strings.HasPrefix(r, archiveDir)) {
		return fmt.Errorf("%s isn't deleted: the work log and the archive are kept (only the user deletes them)", r)
	}
	if threadID != "" { // an agent (the memory tidy) deletes only notes nothing relies on
		base := ""
		if r := e.tidyRunOf(threadID); r != nil {
			base = r.Base
		}
		if e.keptNote(projectID, threadID, base, rel) || slicesContains(ruleNotes(e.readRules(projectID)), memRel(rel)) {
			return fmt.Errorf("%s isn't deleted: MEMORY.md or RULES.md points to it, or you moved facts into it this run. "+
				"Delete only notes nothing in memory points to", memRel(rel))
		}
	}
	if err := os.Remove(p); err != nil {
		if os.IsNotExist(err) {
			return store.ErrNotFound
		}
		return err
	}
	e.indexMemoryFile(projectID, memRel(rel))
	e.memoryChanged(projectID)
	d := e.memoryDir(projectID)
	if _, err := git(d, "add", "-A"); err != nil {
		return err
	}
	msg := "delete " + rel
	if reason != "" {
		msg += ": " + reason
	}
	if _, err := git(d, "commit", "-q", "-m", msg, "--author", memAuthor(threadID)); err != nil {
		return err
	}
	e.Emit(projectID, threadID, "memory_write", map[string]string{"path": rel, "reason": "deleted", "by": memBy(threadID)}, false)
	e.memoryWritten(projectID, threadID)
	return nil
}

func (e *Engine) MemoryList(projectID string) ([]string, error) {
	if err := e.ensureMemory(projectID); err != nil {
		return nil, err
	}
	d := e.memoryDir(projectID)
	var out []string
	err := filepath.WalkDir(d, func(path string, de os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if de.IsDir() && de.Name() == ".git" {
			return filepath.SkipDir
		}
		if !de.IsDir() && strings.HasSuffix(path, ".md") {
			rel, _ := filepath.Rel(d, path)
			out = append(out, rel)
		}
		return nil
	})
	return out, err
}
