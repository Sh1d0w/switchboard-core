package machine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/chatdev"
	"github.com/Sh1d0w/switchboard-core/internal/chatweb"
	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/hostlimit"
	"github.com/Sh1d0w/switchboard-core/internal/hostsvc"
	"github.com/Sh1d0w/switchboard-core/internal/osutil"
)

// ErrDockerDown: Docker doesn't answer, so nothing was removed (what it holds would be left
// with no record of being this machine's). Try again once it does.
var ErrDockerDown = errors.New("Docker doesn't answer, so nothing was removed yet")

// identityFiles say whose this data directory is: they go last, so an uninstall that stopped
// half-way can be run again and still knows its containers, images and directory.
var identityFiles = []string{"machine-id", "id", "instance", "registry-port", "registry-port.old"}

// Uninstall removes what Switchboard put on this computer as a machine in a pool: its chat
// containers, the images it pulled or built, its build cache, its data (project copies, chat
// workspaces, memory), its runtime files, its token and its user service and binary. Docker,
// Tailscale (or another mesh), git and curl, docker group membership and lingering stay: they
// may serve other things here. The agent runs it when its control plane says it was removed
// (MachineRemovedHeader); `swbctl machine uninstall` runs it by hand.
//
// A Docker shared with a control plane or another agent keeps what is theirs: containers and
// images are this agent's by their host label and registry name, and the base image and
// Switchboard's build cache stay while anything else of Switchboard's is on that Docker.
//
// Docker goes first, then the files; the token, the service and the binary go only once all
// the rest has, so a failure leaves something that can run it again (the agent retries when
// its control plane next answers). It returns what it did, and the failures together.
func Uninstall(ctx context.Context, dataDir, runDir string) (done []string, err error) {
	var errs []error
	note := func(format string, args ...any) { done = append(done, fmt.Sprintf(format, args...)) }
	fail := func(what string, e error) { errs = append(errs, fmt.Errorf("%s: %w", what, e)) }
	home, herr := os.UserHomeDir()
	if herr != nil || !filepath.IsAbs(home) {
		return nil, fmt.Errorf("no home directory: %v", herr)
	}
	confHome := osutil.XDGDir(os.Getenv, "XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	cacheHome := osutil.XDGDir(os.Getenv, "XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	// run as root (sudo) for an install that ran as another user: that user's home, files and
	// user manager, not root's
	ownConf := confHome
	owner, ownerHome := InstallOwner(dataDir)
	if owner != "" {
		home = ownerHome
		confHome, cacheHome = filepath.Join(home, ".config"), filepath.Join(home, ".cache")
	}
	userServer, anyServer := serverHere(confHome)
	if owner != "" { // (a control plane of root's own shares this Docker too)
		_, rootAny := serverHere(ownConf)
		anyServer = anyServer || rootAny
	}

	dctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if _, err := core.Docker(dctx, "version", "--format", "{{.Server.Version}}"); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDockerDown, err)
	}

	// what the data directory says about this agent (its identity files stay until the end)
	ownData := agentDataDir(dataDir, home)
	var label string
	hosts := map[string]bool{}
	if ownData {
		label, hosts = agentLabel(dataDir), registryHosts(dataDir)
	} else if dataDir != "" && exists(dataDir) {
		fail("its data", fmt.Errorf("%s doesn't look like a machine agent's data directory, so it's left", dataDir))
	}

	// 1. its chat containers, running or stopped
	if label != "" {
		note("removed %d chat container(s)", removeChats(dctx, label, dataDir, fail))
	}

	// its Android devices' units (devices.go: their files go with the data folder below)
	if ownData {
		if n := chatdev.StopUnitsOf(dctx, filepath.Join(dataDir, "android")); n > 0 {
			note("stopped %d Android device unit(s)", n)
		}
		if n := chatweb.StopUnitsOf(dctx, filepath.Join(dataDir, "browser")); n > 0 {
			note("stopped %d browser unit(s)", n)
		}
	}

	// 2. the images it pulled or built
	n := removeOwnImages(dctx, label, hosts, fail)
	note("removed %d image(s) it pulled or built", n)

	// 3. its files, while an image to remove root-owned ones with is still there (RemoveTree)
	helper := ""
	if out, err := core.Docker(dctx, "images", "switchboard/base", "--format", "{{.Repository}}:{{.Tag}}"); err == nil {
		for _, ref := range strings.Fields(out) {
			if !strings.HasSuffix(ref, ":<none>") {
				helper = ref
				break
			}
		}
	}
	removeDir := func(dir, what string) bool {
		if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
			return true
		}
		if err := core.RemoveTree(dir, helper); err != nil {
			fail("removing "+what+" "+dir, err)
			return false
		}
		note("removed %s %s", what, dir)
		return true
	}
	if ownData {
		entries, err := os.ReadDir(dataDir)
		if err != nil {
			fail("reading "+dataDir, err)
		}
		ok := err == nil
		for _, e := range entries {
			if !slices.Contains(identityFiles, e.Name()) {
				if err := core.RemoveTree(filepath.Join(dataDir, e.Name()), helper); err != nil {
					fail("removing "+filepath.Join(dataDir, e.Name()), err)
					ok = false
				}
			}
		}
		if ok {
			note("removed its project copies and chat workspaces in %s", dataDir)
		}
	}
	if agentRunDir(runDir, home) {
		removeDir(runDir, "its runtime files")
	}

	if len(errs) > 0 { // (the base image stays too: removing root-owned files again needs it)
		return done, errors.Join(errs...)
	}

	// 4. the base image and Switchboard's build cache, unless another Switchboard uses them.
	// What fails here is only reported: a Docker without the build cache's filters, or a base
	// image something else runs, would otherwise keep it from ever finishing.
	if why := sharedDocker(dctx, anyServer); why != "" {
		note("kept the base image and Switchboard's build cache: %s", why)
	} else {
		if exists(hostlimit.Changed) { // (the ceiling its chats shared)
			if os.Geteuid() != 0 {
				note("left the limits of %s; to remove them: sudo systemctl set-property %s MemoryHigh=infinity MemoryMax=infinity && sudo systemctl revert %s", hostlimit.Slice, hostlimit.Slice, hostlimit.Slice)
			} else if err := hostlimit.Here().Remove(dctx); err != nil {
				note("left the limits of %s: %v", hostlimit.Slice, err)
			} else {
				note("removed the limits of %s", hostlimit.Slice)
			}
		}
		removeBase(dctx, func(what string, e error) { note("left %s: %v", what, e) }, note)
	}

	// 5. its identity, token, setup files, service and binary
	if ownData {
		removeDir(dataDir, "its data")
	}
	removeDir(filepath.Join(confHome, "switchboard-machine"), "its token")
	removeDir(filepath.Join(cacheHome, "switchboard-setup"), "the setup files")
	unit := filepath.Join(confHome, "systemd", "user", hostsvc.MachineUnit)
	if b, err := os.ReadFile(unit); err == nil && isMachineUnit(string(b)) {
		wants := filepath.Join(confHome, "systemd", "user", "default.target.wants", hostsvc.MachineUnit)
		if fi, err := os.Lstat(wants); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			_ = os.Remove(wants)
		}
		if err := os.Remove(unit); err != nil {
			fail("removing the service", err)
		} else {
			// (the running agent stays loaded until it exits; RestartPreventExitStatus=3 keeps it down)
			rctx, rcancel := context.WithTimeout(ctx, 30*time.Second)
			if out, err := runCmd(rctx, "systemctl", append(UserCtl(owner), "daemon-reload")...); err != nil {
				fail("systemctl --user daemon-reload", fmt.Errorf("%v: %s", err, out))
			}
			rcancel()
			note("removed the service switchboard-machine")
		}
	}
	if exe, err := os.Executable(); err == nil {
		bin, ours := ownBinary(exe, home)
		if owner != "" { // (this program isn't that user's: its binary is the one in its home)
			bin = hostsvc.BinPath(home)
			ours = exists(bin)
		}
		if !ours {
			return done, errors.Join(errs...)
		}
		if userServer {
			note("kept %s: this computer's control plane runs it too", bin)
		} else {
			_ = os.Remove(bin + ".new")
			if err := os.Remove(bin); err != nil {
				fail("removing "+bin, err)
			} else {
				note("removed %s", bin)
			}
		}
	}
	return done, errors.Join(errs...)
}

// RemoveWork removes an agent's work from the Docker it runs in (a Host's VM): its chat containers,
// its images and, unless another Switchboard uses them, the base image and the build cache. The
// Host removes the rest with this container: its volumes.
func RemoveWork(ctx context.Context, dataDir string) (done []string, err error) {
	var errs []error
	note := func(format string, args ...any) { done = append(done, fmt.Sprintf(format, args...)) }
	fail := func(what string, e error) { errs = append(errs, fmt.Errorf("%s: %w", what, e)) }
	if label := agentLabel(dataDir); label != "" {
		note("removed %d chat container(s)", removeChats(ctx, label, dataDir, fail))
		note("removed %d image(s) it pulled or built", removeOwnImages(ctx, label, registryHosts(dataDir), fail))
	}
	if len(errs) > 0 {
		return done, errors.Join(errs...)
	}
	if why := sharedDocker(ctx, false); why != "" {
		note("kept the base image and Switchboard's build cache: %s", why)
	} else {
		removeBase(ctx, func(what string, e error) { note("left %s: %v", what, e) }, note)
	}
	return done, nil
}

// agentLabel is the host label of the containers of the agent whose data directory this is (the one
// with its instance, only: the bare one is also a twin's, from a copied data directory, and core's
// ownership check finds this agent's older containers by their workspace mount). "": never paired.
func agentLabel(dataDir string) string {
	b, err := os.ReadFile(filepath.Join(dataDir, "id"))
	id := strings.TrimSpace(string(b))
	if err != nil || !validID(id) {
		return ""
	}
	if inst := readInstance(dataDir); inst != "" {
		return "machine:" + id + "@" + inst
	}
	return "machine:" + id
}

// registryHosts are the registry names the agent pulled images under.
func registryHosts(dataDir string) map[string]bool {
	hosts := map[string]bool{}
	for _, f := range []string{"registry-port", "registry-port.old"} {
		if b, err := os.ReadFile(filepath.Join(dataDir, f)); err == nil {
			for _, p := range strings.Fields(string(b)) {
				if regPortRe.MatchString(p) {
					hosts["127.0.0.1:"+p] = true
				}
			}
		}
	}
	return hosts
}

// removeChats removes the agent's chat containers, and says how many.
func removeChats(ctx context.Context, label, dataDir string, fail func(string, error)) int {
	boxes, err := core.HostContainers(ctx, label, dataDir)
	if err != nil {
		fail("listing containers", err)
	}
	n := 0
	for id := range boxes {
		if _, err := core.Docker(ctx, "rm", "-f", "-v", id); err != nil {
			fail("removing container "+id, err)
		} else {
			n++
		}
	}
	return n
}

// InstallOwner is the user whose install dataDir is, with that user's home, when this runs as
// root (sudo) for an install that ran as another user; "" otherwise (this user's own).
func InstallOwner(dataDir string) (owner, home string) {
	if dataDir == "" {
		return "", ""
	}
	o := chatdev.OtherOwner(dataDir)
	if o == "" {
		return "", ""
	}
	u, err := user.Lookup(o)
	if err != nil {
		u, err = user.LookupId(o)
	}
	if err != nil || !filepath.IsAbs(u.HomeDir) || filepath.Clean(u.HomeDir) == "/" {
		return "", ""
	}
	return o, u.HomeDir
}

// UserCtl is systemctl's arguments for the user manager of the install's owner: this user's
// own (--user), or another user's when root acts for it (--machine=<user>@.host --user: root's
// own --user never reaches it).
func UserCtl(owner string) []string {
	if owner == "" {
		return []string{"--user"}
	}
	return []string{"--machine=" + owner + "@.host", "--user"}
}

// legacyServerUnit and legacyBin are the control plane's unit and the binary from before the
// single binary (switchboardd); a machine set up then runs ~/.local/bin/switchboardd machine,
// and still does after it took the single binary over that file (cli's legacyArgs). Kept for
// the migration from pre-1.0 builds.
const (
	legacyServerUnit = "switchboardd.service"
	legacyBin        = "switchboardd"
)

// serverHere says whether this user runs a control plane: set up by setup-host.sh or `swbctl
// setup server` (its unit is here, and it shares the binary), and whether one is enabled from
// elsewhere too (it shares the Docker). Both units count, the single binary's and switchboardd's.
func serverHere(confHome string) (user, any bool) {
	for _, u := range []string{hostsvc.ServerUnit, legacyServerUnit} {
		if exists(filepath.Join(confHome, "systemd", "user", u)) {
			user = true
		}
		if exists(filepath.Join(confHome, "systemd", "user", "default.target.wants", u)) {
			any = true
		}
	}
	return user, user || any
}

// isMachineUnit says whether a switchboard-machine.service is the one Switchboard wrote: it runs
// `swbctl machine serve`, or (set up before the single binary) `switchboardd machine`.
func isMachineUnit(content string) bool {
	return strings.Contains(content, hostsvc.MachineExec) || strings.Contains(content, legacyBin+" machine")
}

// ownBinary says whether exe, the running program, is the binary Switchboard installed under
// home: ~/.local/bin/swbctl, or ~/.local/bin/switchboardd for a machine from before the single
// binary.
func ownBinary(exe, home string) (string, bool) {
	for _, b := range []string{hostsvc.BinPath(home), filepath.Join(home, ".local", "bin", legacyBin)} {
		if samePath(exe, b) {
			return b, true
		}
	}
	return "", false
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// agentDataDir: dir is a machine agent's data directory, safe to remove whole (it has the
// identity and registry port the agent keeps in it, and isn't the home directory or a
// top-level one).
func agentDataDir(dir, home string) bool {
	if !safeToRemove(dir, home) {
		return false
	}
	// (a control plane's data directory has a machine-id too, but no registry proxy port)
	return exists(filepath.Join(dir, "machine-id")) && exists(filepath.Join(dir, "registry-port"))
}

// agentRunDir: dir is the agent's runtime directory (…/sbm or /tmp/sbm-<uid>).
func agentRunDir(dir, home string) bool {
	return safeToRemove(dir, home) && strings.HasPrefix(filepath.Base(dir), "sbm")
}

func safeToRemove(dir, home string) bool {
	if dir == "" || !filepath.IsAbs(dir) {
		return false
	}
	c := filepath.Clean(dir)
	return c != "/" && filepath.Dir(c) != "/" && c != filepath.Clean(home) && !strings.HasPrefix(filepath.Clean(home), c+"/")
}

// readInstance is the pairing instance kept in the data directory (pairingInstance), without
// making one.
func readInstance(dataDir string) string {
	b, err := os.ReadFile(filepath.Join(dataDir, "instance"))
	if err != nil {
		return ""
	}
	id, _, _ := strings.Cut(strings.TrimSpace(string(b)), " ")
	if len(id) != 16 || !validID(id) {
		return ""
	}
	return id
}

// removeOwnImages removes the images pulled under this agent's registry names (by name: a
// tag another owner shares stays theirs) and those built here with its host label.
func removeOwnImages(ctx context.Context, label string, hosts map[string]bool, fail func(string, error)) int {
	n := 0
	if len(hosts) > 0 {
		out, err := core.Docker(ctx, "images", "-a", "--digests", "--format", "{{.Repository}}|{{.Tag}}|{{.Digest}}")
		if err != nil {
			fail("listing images", err)
		}
		for _, line := range strings.Fields(out) {
			f := strings.Split(line, "|")
			if len(f) != 3 {
				continue
			}
			full, tag, digest := f[0], f[1], f[2]
			host, repo, _ := strings.Cut(full, "/")
			if !hosts[host] || !core.ValidRegistryRepo(repo) {
				continue
			}
			var names []string
			if core.ValidDigest(digest) {
				names = append(names, full+"@"+digest)
			}
			if tag != "<none>" && tag != "" {
				names = append(names, full+":"+tag)
			}
			removed := false
			for _, name := range names { // (one at a time: removing one name may take the other)
				if _, err := core.Docker(ctx, "rmi", name); err == nil {
					removed = true
				}
			}
			if removed {
				n++
			}
		}
	}
	if label != "" {
		out, err := core.Docker(ctx, "images", "-a", "-q", "--no-trunc", "--filter", "label=switchboard.host="+label)
		if err != nil {
			fail("listing images", err)
		}
		for _, id := range uniq(strings.Fields(out)) {
			if _, err := core.Docker(ctx, "rmi", "-f", id); err != nil {
				fail("removing image "+id, err)
			} else {
				n++
			}
		}
	}
	return n
}

// sharedDocker says why this Docker still serves another Switchboard (a control plane, or
// another agent), or "".
func sharedDocker(ctx context.Context, server bool) string {
	if server {
		return "a control plane runs on this computer"
	}
	if out, err := core.Docker(ctx, "ps", "-a", "-q", "--filter", "label=switchboard=1"); err != nil {
		return "couldn't list containers"
	} else if strings.TrimSpace(out) != "" {
		return "other Switchboard containers run on this Docker"
	}
	out, err := core.Docker(ctx, "images", "-a", "--format", "{{.Repository}}")
	if err != nil {
		return "couldn't list images"
	}
	for _, r := range strings.Fields(out) {
		host, repo, _ := strings.Cut(r, "/")
		if (strings.HasPrefix(r, "switchboard/") && r != "switchboard/base") ||
			(strings.HasPrefix(host, "127.0.0.1:") && strings.HasPrefix(repo, "sb/")) {
			return "another Switchboard's images are on this Docker"
		}
	}
	return ""
}

// removeBase removes the base image (by tag: one a container still uses stays), Switchboard's
// untagged leftovers and its build cache.
func removeBase(ctx context.Context, fail func(string, error), note func(string, ...any)) {
	out, err := core.Docker(ctx, "images", "switchboard/base", "--format", "{{.Repository}}:{{.Tag}}")
	if err != nil {
		fail("listing images", err)
		return
	}
	for _, ref := range strings.Fields(out) {
		if strings.HasSuffix(ref, ":<none>") {
			continue
		}
		if _, err := core.Docker(ctx, "rmi", ref); err != nil {
			fail("removing "+ref, err)
		} else {
			note("removed the base image %s", ref)
		}
	}
	_, _ = core.Docker(ctx, "image", "prune", "-f", "--filter", "label=switchboard=1")
	if err := core.PruneAllBuildCache(ctx); err != nil {
		fail("Switchboard's build cache", err)
	} else {
		note("removed Switchboard's build cache")
	}
}

func uniq(s []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range s {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

// samePath: two spellings of one file (links resolved where they exist).
func samePath(a, b string) bool {
	real := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		return filepath.Clean(p)
	}
	return real(a) == real(b)
}

func runCmd(ctx context.Context, name string, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}
