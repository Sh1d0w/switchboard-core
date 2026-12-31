package core

import (
	"context"
	"fmt"
	"github.com/Sh1d0w/switchboard-core/internal/hostlimit"
	"github.com/Sh1d0w/switchboard-core/internal/store"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DockerHost is the Docker a computer runs chats with (store.DockerHost: a machine reports
// it when it says hello). The setup installs Docker CE from Docker's own repository (Arch's
// own package with pacman) and turns on live-restore: internal/setup/setup-host.sh.
type DockerHost = store.DockerHost

// DockerNotice is one of its notices.
type DockerNotice = store.DockerNotice

var dockerHostCache struct {
	sync.Mutex
	h       *DockerHost
	at      time.Time
	reading bool
}

// dockerHostEvery: how long a reading is kept (the package manager is asked each time).
const dockerHostEvery = 10 * time.Minute

// dockerChangeMarks change when Docker does: its settings (live-restore, which Docker reloads
// without a restart), its binary (an update) and its socket (made again on every start). A
// (and the chats' slice, when its limits do). A reading older than any of them is taken again at once, so "Set up again" shows within one
// load sample (30 s) instead of up to ten minutes later.
var dockerChangeMarks = []string{"/etc/docker/daemon.json", "/usr/bin/dockerd", "/usr/sbin/dockerd", "/run/docker.sock", "/var/run/docker.sock", hostlimit.Changed}

// dockerChangedSince is whether one of dockerChangeMarks changed after t.
func dockerChangedSince(t time.Time) bool {
	for _, p := range dockerChangeMarks {
		if fi, err := os.Stat(p); err == nil && fi.ModTime().After(t) {
			return true
		}
	}
	return false
}

// ReadDockerHost is this computer's Docker from a reading of the last ten minutes, with
// current notices; it never waits: a reading too old (or none yet) is taken again in the
// background, and nil means none yet (or Docker doesn't answer).
func ReadDockerHost() *DockerHost {
	c := &dockerHostCache
	c.Lock()
	h := c.h
	if (h == nil || time.Since(c.at) > dockerHostEvery || dockerChangedSince(c.at)) && !c.reading {
		c.reading = true
		go func() {
			at := time.Now() // (a change while it reads is read again next time)
			n := readDockerHost(context.Background())
			c.Lock()
			c.h, c.at, c.reading = n, at, false
			c.Unlock()
		}()
	}
	c.Unlock()
	return withNotices(h)
}

// ReadDockerHostNow is ReadDockerHost, waiting for a reading when there's none yet (a
// machine's hello).
func ReadDockerHostNow(ctx context.Context) *DockerHost {
	if h := ReadDockerHost(); h != nil {
		return h
	}
	at := time.Now()
	h := readDockerHost(ctx)
	if h != nil {
		c := &dockerHostCache
		c.Lock()
		c.h, c.at = h, at
		c.Unlock()
	}
	return withNotices(h)
}

func withNotices(h *DockerHost) *DockerHost {
	if h == nil {
		return nil
	}
	out := *h
	exe, err := os.Executable()
	if err != nil {
		exe = "swbctl"
	}
	out.Notices = dockerNotices(&out, pruneFailure(), exe)
	return &out
}

// ForgetDockerHost drops the kept reading (Docker changed: the next one asks again).
func ForgetDockerHost() {
	dockerHostCache.Lock()
	dockerHostCache.h = nil
	dockerHostCache.Unlock()
}

func readDockerHost(ctx context.Context) *DockerHost {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := docker(ctx, "info", "--format", "{{.ServerVersion}}\t{{.LiveRestoreEnabled}}\t{{.SecurityOptions}}\t"+cgroupFormat)
	if err != nil {
		return nil
	}
	f := strings.Split(strings.TrimSpace(out), "\t")
	if len(f) != 5 || f[0] == "" {
		return nil
	}
	h := &DockerHost{Version: f[0], LiveRestore: f[1] == "true", Rootless: strings.Contains(f[2], "rootless")}
	h.NoCeiling = !h.Rootless && sliceFor(f[3], f[4]) != "" && hostlimit.Here().NeedsSetup(ctx)
	h.Package, h.Source, h.Pacman = dockerPackage(ctx)
	if h.Source == "ce" {
		h.Latest = newerCE(ctx, h.Version)
	}
	return h
}

// dockerPackage is the package dockerd came with, and what kind it is.
func dockerPackage(ctx context.Context) (pkg, source string, pacman bool) {
	bin, err := exec.LookPath("dockerd")
	if err != nil {
		for _, p := range []string{"/usr/bin/dockerd", "/usr/sbin/dockerd"} {
			if _, err := exec.LookPath(p); err == nil {
				bin = p
				break
			}
		}
	}
	if bin == "" {
		return "", "other", false // (Docker Desktop, a snap, a remote DOCKER_HOST: not this computer's dockerd)
	}
	if r, err := filepath.EvalSymlinks(bin); err == nil {
		bin = r
	}
	try := func(name string, args ...string) string {
		if _, err := exec.LookPath(name); err != nil {
			return ""
		}
		b, err := exec.CommandContext(ctx, name, args...).Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(b))
	}
	if o := try("dpkg-query", "-S", bin); o != "" { // "docker-ce: /usr/bin/dockerd"
		pkg = strings.TrimSpace(strings.SplitN(o, ":", 2)[0])
	} else if o := try("rpm", "-qf", "--qf", "%{NAME}", bin); o != "" && !strings.Contains(o, " ") {
		pkg = o
		// (as the setup: an rpm distribution's Docker is moved only where dnf can do it)
		if _, err := exec.LookPath("dnf"); err != nil && packageSource(pkg) == "distro" {
			return pkg, "other", false
		}
	} else if o := try("pacman", "-Qqo", bin); o != "" {
		pkg, pacman = o, true
	}
	return pkg, packageSource(pkg), pacman
}

func packageSource(pkg string) string {
	switch pkg {
	case "docker-ce":
		return "ce"
	case "docker.io", "moby-engine", "docker", "docker-engine":
		return "distro"
	case "":
		return "other"
	}
	return "other"
}

var aptVersion = regexp.MustCompile(`^(?:\d+:)?(\d+\.\d+\.\d+)`)

// newerCE is Docker CE's newest version the package manager knows of, when it's newer than
// v ("" otherwise, or when it can't tell). Only its lists are read (no download).
func newerCE(ctx context.Context, v string) string {
	var cand string
	if _, err := exec.LookPath("apt-cache"); err == nil {
		b, _ := exec.CommandContext(ctx, "apt-cache", "policy", "docker-ce").Output()
		for _, l := range strings.Split(string(b), "\n") {
			if l = strings.TrimSpace(l); strings.HasPrefix(l, "Candidate:") {
				if m := aptVersion.FindStringSubmatch(strings.TrimSpace(strings.TrimPrefix(l, "Candidate:"))); m != nil {
					cand = m[1]
				}
			}
		}
	} else if _, err := exec.LookPath("dnf"); err == nil {
		b, _ := exec.CommandContext(ctx, "dnf", "-q", "--cacheonly", "repoquery", "--latest-limit", "1", "--qf", "%{version}\n", "docker-ce").Output()
		if f := strings.Fields(string(b)); len(f) > 0 {
			cand = f[len(f)-1]
		}
	}
	if cand != "" && versionLess(v, cand) {
		return cand
	}
	return ""
}

// versionLess compares dotted versions (29.1.2 < 29.10.0); a part that isn't a number
// ends the comparison.
func versionLess(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) && i < len(pb); i++ {
		x, err1 := strconv.Atoi(strings.SplitN(pa[i], "-", 2)[0])
		y, err2 := strconv.Atoi(strings.SplitN(pb[i], "-", 2)[0])
		if err1 != nil || err2 != nil {
			return false
		}
		if x != y {
			return x < y
		}
	}
	return len(pa) < len(pb)
}

// DockerDocs is the how-to's part about the setup's Docker (the notices' docs; the docs are
// read on GitHub: there is no docs site).
const DockerDocs = "https://github.com/Sh1d0w/switchboard-core/blob/main/docs/site/how-to/add-machines.md#docker-docker-ce-kept-up-to-date-with-live-restore"

// dockerFixCommand is the root command that runs the setup's Docker step on this computer
// (`swbctl docker-config update`), for exe (this swbctl).
func dockerFixCommand(exe string) string { return "sudo " + exe + " docker-config update" }

// LimitsDocs is the how-to's part about the memory the chats share.
const LimitsDocs = "https://github.com/Sh1d0w/switchboard-core/blob/main/docs/site/how-to/add-machines.md#the-memory-chats-share"

// noticeCommandRe is what a machine may report as a notice's command: that command or the
// chats' memory ceiling's, for some swbctl of its own (a path of plain characters), nothing
// else to copy.
var noticeCommandRe = regexp.MustCompile(`^sudo /[A-Za-z0-9._/+-]{1,200} (docker-config update|machine setup --limits)$`)

// dockerNotices is what the machines list says about a computer's Docker: each one something
// Set up again (or the command, run on that computer) fixes. exe: this swbctl.
func dockerNotices(h *DockerHost, pruneErr, exe string) []DockerNotice {
	var out []DockerNotice
	fix := func(text string) DockerNotice {
		n := DockerNotice{Text: text, Docs: DockerDocs}
		if h.Source == "ce" || (h.Source == "distro" && !h.Pacman) { // (Arch: pacman's)
			n.Command = dockerFixCommand(exe)
		}
		return n
	}
	switch {
	case h.Source == "distro" && !h.Pacman: // (Arch's package is the setup's choice there)
		out = append(out, fix(fmt.Sprintf("Docker %s is the distribution's (%s), older than Docker CE: Set up again installs Docker CE", h.Version, h.Package)))
	case h.Latest != "":
		out = append(out, fix(fmt.Sprintf("Docker %s: an update is available (%s): Set up again", h.Version, h.Latest)))
	}
	if !h.LiveRestore && !h.Rootless && h.Source != "other" {
		n := fix("Docker's live-restore is off: chats stop whenever Docker restarts or updates. Set up again turns it on")
		if h.Source == "distro" && h.Pacman { // (Arch: the step turns it on there too)
			n.Command = dockerFixCommand(exe)
		}
		out = append(out, n)
	}
	if pruneErr != "" {
		out = append(out, fix(fmt.Sprintf("Switchboard's build cache couldn't be pruned on Docker %s (%s), so it keeps growing: Set up again updates Docker", h.Version, pruneErr)))
	}
	if h.NoCeiling {
		out = append(out, DockerNotice{Text: "Chats here have no memory ceiling together: heavy work in several can use up this computer's memory. Run this once to set one",
			Command: "sudo " + exe + " machine setup --limits", Docs: LimitsDocs})
	}
	return out
}

// tidyDockerHost bounds what another machine said of its Docker.
func tidyDockerHost(h *DockerHost) *DockerHost {
	if h == nil {
		return nil
	}
	h.Version, h.Package, h.Latest = clip(h.Version, 40), clip(h.Package, 40), clip(h.Latest, 40)
	switch h.Source {
	case "ce", "distro", "other":
	default:
		h.Source = ""
	}
	h.Notices = h.Notices[:min(len(h.Notices), 6)]
	for i := range h.Notices {
		n := &h.Notices[i]
		n.Text = clip(n.Text, 400)
		if !noticeCommandRe.MatchString(n.Command) { // (the apps offer it to copy: only the one command)
			n.Command = ""
		}
		if n.Docs != DockerDocs && n.Docs != LimitsDocs {
			n.Docs = ""
		}
	}
	return h
}
