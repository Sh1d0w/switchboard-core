package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/hostlimit"
)

// ImageBuilder builds chat images on one machine: the base image from images/base, and a
// project's image (base + its bootstrap script) tagged by a hash of what went into it, so
// an unchanged project reuses its image. The control plane and every machine have one.
type ImageBuilder struct {
	ImagesDir string // the base image's build context (images/)
	WorkDir   string // scratch space for project builds
	SecretDir string // where build secrets are written for a build (tmpfs)
	// Owner is the host label project images are built with (switchboard.host), and the
	// only owner whose old project images are pruned: another server on this Docker has
	// the same project ids. nil: no label.
	Owner func() string
	locks sync.Map
}

func (b *ImageBuilder) owner() string {
	if b.Owner == nil {
		return ""
	}
	return b.Owner()
}

func (b *ImageBuilder) lock(key string) *sync.Mutex {
	m, _ := b.locks.LoadOrStore(key, &sync.Mutex{})
	return m.(*sync.Mutex)
}

// Base builds the base image if needed. Its tag is a hash of the Dockerfile, so editing it
// makes a new base (and new project images).
// BaseTag is the base image's tag ("" when images/ can't be read); it may not be built yet.
func (b *ImageBuilder) BaseTag() string {
	df, err := os.ReadFile(filepath.Join(b.ImagesDir, "base", "Dockerfile"))
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(df)
	return "switchboard/base:" + hex.EncodeToString(sum[:])[:12]
}

func (b *ImageBuilder) Base(ctx context.Context, logf func(string)) (tag, id string, err error) {
	if tag = b.BaseTag(); tag == "" {
		return "", "", fmt.Errorf("images/base/Dockerfile is missing")
	}
	if id := imageID(ctx, tag); id != "" {
		return tag, id, nil
	}
	ReportPhase(ctx, PhaseImage, building) // (built here, or by a start under way)
	l := b.lock("base")
	l.Lock()
	defer l.Unlock()
	if id := imageID(ctx, tag); id != "" {
		return tag, id, nil
	}
	logf("building base image " + tag + " (first run, or images/base changed)…")
	args := []string{"build", "--label", "switchboard=1"}
	if o := b.owner(); o != "" { // (who built it: the storage view offers only its own; others on this Docker may use the tag)
		args = append(args, "--label", "switchboard.host="+o)
	}
	args = append(args, sliceArgs(ctx)...) // (in the slice, but with Docker's own OOM score: its steps are ours, not a project's)
	cmd := exec.CommandContext(ctx, "docker", append(args, "-t", tag, filepath.Join(b.ImagesDir, "base"))...)
	cmd.Env = append(os.Environ(), "DOCKER_BUILDKIT=1")
	out, err := cmd.CombinedOutput()
	logf(tail(string(out), 4000))
	if err != nil {
		return "", "", fmt.Errorf("base image build failed: %v", err)
	}
	bootstrapPrunes.Go(func() {
		PruneOldBases(StorageOpts{BaseTag: tag, Host: b.owner(), ControlPlane: true}) // (this server's own only: another on this Docker may use its own)
	})
	return tag, imageID(ctx, tag), nil
}

// ImageRequest is a project image to have: its bootstrap script and build-time secrets.
type ImageRequest struct {
	ProjectID    string            `json:"project_id"`
	Bootstrap    string            `json:"bootstrap"`
	BuildSecrets map[string]string `json:"build_secrets,omitempty"`
	// Mark: the build secrets' values and the project's Rebuild count, fingerprinted with the
	// control plane's own key (imageMark: never the values, nor a plain hash of them); part of
	// the image's tag, so a new value or a Rebuild makes a new image everywhere
	Mark  string `json:"mark,omitempty"`
	Force bool   `json:"force,omitempty"`
}

type ImageResult struct {
	Tag  string
	Hash string
	Took time.Duration // building (0 when reused)
}

// projectImageHash is the cache key: base image id + bootstrap text + build secret names, and
// the mark (ImageRequest.Mark) when there is one (without, the key is what it was before marks).
func projectImageHash(baseID, bootstrap string, buildSecrets []string, mark string) string {
	sort.Strings(buildSecrets)
	in := baseID + "\x00" + bootstrap + "\x00" + strings.Join(buildSecrets, ",")
	if mark != "" {
		in += "\x00" + mark
	}
	h := sha256.Sum256([]byte(in))
	return hex.EncodeToString(h[:])[:12]
}

// Project returns the project's image, building it if needed. logf gets the build output
// (nothing when the image is reused).
func (b *ImageBuilder) Project(ctx context.Context, req ImageRequest, logf func(string)) (ImageResult, error) {
	baseTag, baseID, err := b.Base(ctx, logf)
	if err != nil {
		return ImageResult{}, err
	}
	if strings.TrimSpace(req.Bootstrap) == "" {
		return ImageResult{Tag: baseTag}, nil
	}
	var names []string
	for n := range req.BuildSecrets {
		names = append(names, n)
	}
	hash := projectImageHash(baseID, req.Bootstrap, names, req.Mark)
	tag := fmt.Sprintf("switchboard/p-%s:%s", req.ProjectID, hash)
	if !req.Force && imageID(ctx, tag) != "" {
		return ImageResult{Tag: tag, Hash: hash}, nil
	}
	ReportPhase(ctx, PhaseImage, building) // (built here, or by a start under way)
	l := b.lock("p:" + req.ProjectID)
	l.Lock()
	defer l.Unlock()
	if !req.Force && imageID(ctx, tag) != "" { // built while we waited
		return ImageResult{Tag: tag, Hash: hash}, nil
	}
	logf("building image " + tag)
	dir := filepath.Join(b.WorkDir, req.ProjectID)
	_ = os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return ImageResult{}, err
	}
	script := "#!/usr/bin/env bash\nset -euo pipefail\n" + req.Bootstrap + "\n"
	if err := os.WriteFile(filepath.Join(dir, "bootstrap.sh"), []byte(script), 0o600); err != nil {
		return ImageResult{}, err
	}
	var mounts []string
	// --no-cache: the script runs every time it's built (a new script, a new base, Rebuild).
	// A cached step replays nothing and logs nothing, so a failure it hid once (an apt error
	// in a && chain: aptError) would be hidden for good, and Rebuild would change nothing.
	args := []string{"build", "--progress=plain", "--no-cache", "--label", "switchboard=1", "--label", "switchboard.project=" + req.ProjectID, "-t", tag}
	if b.owner() != "" {
		args = append(args, "--label", "switchboard.host="+b.owner())
	}
	secDir := filepath.Join(b.SecretDir, req.ProjectID)
	_ = os.RemoveAll(secDir)
	if err := os.MkdirAll(secDir, 0o700); err != nil {
		return ImageResult{}, err
	}
	defer os.RemoveAll(secDir)
	sort.Strings(names)
	for _, n := range names {
		f := filepath.Join(secDir, n)
		if err := os.WriteFile(f, []byte(req.BuildSecrets[n]), 0o600); err != nil {
			return ImageResult{}, err
		}
		args = append(args, "--secret", "id="+n+",src="+f)
		mounts = append(mounts, "--mount=type=secret,id="+n)
	}
	// (a build's steps start with Docker's own OOM score, which would put them after every chat)
	dockerfile := fmt.Sprintf("# generated by Switchboard from the project's Bootstrap field\nFROM %s\nUSER root\nCOPY bootstrap.sh /sb/bootstrap.sh\nRUN %s echo %d >/proc/self/oom_score_adj || true; exec bash /sb/bootstrap.sh\n", baseTag, strings.Join(mounts, " "), hostlimit.ChatScore)
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(dockerfile), 0o600); err != nil {
		return ImageResult{}, err
	}
	args = append(append(args, sliceArgs(ctx)...), dir)
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = append(os.Environ(), "DOCKER_BUILDKIT=1")
	var aptErr string
	lw := &lineWriter{fn: func(line string) {
		if aptErr == "" {
			aptErr = aptError(line)
		}
		logf(line)
	}}
	cmd.Stdout, cmd.Stderr = lw, lw
	start := time.Now()
	err = cmd.Run()
	lw.Flush()
	bootstrapPrunes.Go(pruneBootstrapCache) // (the image has its own copy of what it needs)
	if err != nil {
		return ImageResult{}, fmt.Errorf("bootstrap build failed (see build log): %v", err)
	}
	if aptErr != "" && !strings.Contains(req.Bootstrap, aptErrorsHandled) { // the script went on past it: see aptError
		_ = exec.Command("docker", "rmi", tag).Run() // (not an image to start chats from)
		return ImageResult{}, fmt.Errorf("the bootstrap script's package install failed (%s), but the script went on: "+
			"a failing command in a `&&` chain doesn't stop it. Fix the package names (the base image is Debian %s), and put each "+
			"install on its own line so a failure stops the build (a script that handles apt's errors on purpose says so with a "+
			"comment: # "+aptErrorsHandled+")", aptErr, baseDebian)
	}
	if b.owner() != "" { // (a builder without an owner can't tell its images from another server's)
		owner := b.owner()
		bootstrapPrunes.Go(func() {
			pruneImages("switchboard/p-"+req.ProjectID, tag, owner) // its earlier scripts
			pruneDangling(owner)                                    // what a rebuild under the same tag left untagged
		})
	}
	return ImageResult{Tag: tag, Hash: hash, Took: time.Since(start)}, nil
}

// aptErrorsHandled, anywhere in a bootstrap script (a comment), says it handles apt's errors
// itself (`apt-get install a || apt-get install b`): an `E:` line then doesn't fail the build.
const aptErrorsHandled = "switchboard: apt errors handled"

// baseDebian is the Debian release images/base/Dockerfile builds on (what apt installs from).
const baseDebian = "13 (trixie)"

// aptBuildLine: a line of `docker build --progress=plain` output from a step: "#7 3.21 text".
// apt's progress ends without a newline when it fails, so the error may stand right behind it.
var aptBuildLine = lazyRegexp(`^#\d+ [0-9.]+ (?:(?:Reading|Building) [a-z ]+\.\.\.\s*)?(E: .+)$`)

// aptError is the apt error a build output line reports ("E: Unable to locate package x"),
// or "". apt fails with these, but a bootstrap script that chains it with && (`apt-get
// install … && rm -rf …`) goes on past the failure under set -e, and the build would
// otherwise succeed without the packages.
func aptError(line string) string {
	if m := aptBuildLine.FindStringSubmatch(strings.TrimRight(line, "\r")); m != nil {
		return strings.TrimSpace(m[1])
	}
	return ""
}
