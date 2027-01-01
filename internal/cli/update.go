package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/api"
	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/hostsvc"
	"github.com/Sh1d0w/switchboard-core/internal/release"
	"github.com/Sh1d0w/switchboard-core/internal/ui/jsonui"
)

// `swbctl self-update` and `swbctl server update`: a verified release in place of this swbctl,
// or of the server's (docs/site/how-to/update.md).

// servicesUsing lists the running Switchboard units on this computer whose program is the file
// exe: the same file (os.SameFile, by inode), or one that was at exe's path when it started
// (replaced since). When it can't tell (systemctl fails: no user session, no systemd), it says
// so rather than answer "none" (tests replace it).
var servicesUsing = func(exe string) ([]string, error) {
	var out []string
	want, _ := os.Stat(exe)
	for _, u := range []string{hostsvc.ServerUnit, hostsvc.MachineUnit} {
		b, err := exec.Command("systemctl", "--user", "show", "--property=MainPID", "--value", u).Output()
		if err != nil {
			return nil, fmt.Errorf("can't ask systemd which Switchboard services run here (systemctl --user show %s: %v)", u, err)
		}
		pid := strings.TrimSpace(string(b))
		if pid == "" || pid == "0" {
			continue
		}
		if runsFile(pid, exe, want) {
			out = append(out, u)
		}
	}
	return out, nil
}

// runsFile says whether process pid runs the file exe (want: its stat): the same inode, or the
// path it was started from (" (deleted)" once replaced). exe is a resolved path, as selfPath
// gives it: the kernel names the file by its resolved path. A process that has ended runs
// nothing: false (its /proc/<pid>/exe is gone, a zombie's too).
func runsFile(pid, exe string, want os.FileInfo) bool {
	if fi, err := os.Stat("/proc/" + pid + "/exe"); err == nil && want != nil && os.SameFile(fi, want) {
		return true
	}
	p, err := os.Readlink("/proc/" + pid + "/exe")
	return err == nil && strings.TrimSuffix(p, " (deleted)") == exe
}

// restartUnit restarts a user unit (tests replace it).
var restartUnit = func(unit string) error {
	out, err := exec.Command("systemctl", "--user", "restart", unit).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl --user restart %s: %v %s", unit, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// selfPath is this program's file (tests replace it).
var selfPath = func() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(exe)
}

// checkRuns runs bin's `version` and wants version: the file runs here and is what it claims.
func checkRuns(ctx context.Context, bin, version string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "version").Output()
	if err != nil {
		return fmt.Errorf("the downloaded swbctl doesn't run here: %v", err)
	}
	if got := strings.TrimSpace(string(out)); got != version {
		return fmt.Errorf("the downloaded swbctl says it is %s, not %s", got, version)
	}
	return nil
}

func selfUpdateEntry(ctx context.Context, env *Env, args []string) error {
	fs := flag.NewFlagSet("self-update", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	to := fs.String("to", "", "")
	from := fs.String("from", "", "")
	restart := fs.Bool("restart", false, "")
	force := fs.Bool("force", false, "")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usagef("usage: swbctl self-update [--to VERSION|latest] [--from DIR] [--restart] [--force]")
	}
	explicit := *to != "" && *to != "latest"
	exe, err := selfPath()
	if err != nil {
		return err
	}
	if syscall.Access(filepath.Dir(exe), 2 /* W_OK */) != nil {
		return fmt.Errorf("%s is where only root writes (a package installed it?): update the package instead", exe)
	}
	// The file a running server runs: replaced under it, the server would change build at some
	// later restart, unannounced (its machines follow the build it runs: GET /machine/v1/binary
	// serves the running file). So it is replaced only together with a restart.
	var restartServer bool
	units, err := servicesUsing(exe)
	if err != nil && !*force {
		return fmt.Errorf("%v, so it can't tell whether a Switchboard server or machine runs %s: pass --force to replace it anyway", err, exe)
	}
	for _, u := range units {
		switch {
		case u == hostsvc.MachineUnit:
			return fmt.Errorf("this computer is a machine of a pool (%s runs %s): it takes its server's build by itself, "+
				"so update the server instead (swbctl server update, with SB_ADDR set to it)", u, exe)
		case !*restart:
			return fmt.Errorf("the Switchboard server on this computer (%s) runs %s, so replacing it changes the server too: "+
				"update it with `swbctl server update` (which replaces this file and restarts the server), or pass --restart "+
				"to replace it and restart %s", u, exe, u)
		default:
			restartServer = true
		}
	}
	f, err := newFetcher(env, *from)
	if err != nil {
		return err
	}
	want := *to
	if want == "" {
		want = "latest"
	}
	r, err := f.Get(ctx, want, release.Own())
	if err != nil {
		return err
	}
	if r.Version == core.Build {
		fmt.Fprintf(env.Stdout, "swbctl is %s already\n", r.Version)
		return nil
	}
	if c, ok := release.Compare(r.Version, core.Build); ok && c < 0 && !explicit {
		fmt.Fprintf(env.Stdout, "the latest release (%s) is older than this swbctl (%s): nothing to do (--to %s installs it anyway)\n", r.Version, core.Build, r.Version)
		return nil
	}
	// the bytes installed are the ones checked against the signed manifest (hashed again as they
	// are copied beside exe), run before they replace it; the release's signature beside them
	sig, err := os.ReadFile(r.UpdateSig)
	if err != nil {
		return err
	}
	probe := func(bin string) error { return checkRuns(ctx, bin, r.Version) }
	if restartServer {
		// the server's binary: the build it runs is kept as .prev until the new one answers its
		// /health, then as .old (release.PassTrial, in the server)
		err = release.Replace{Exe: exe, RunningSig: release.SigFor(exe, exe, release.Own()), Trial: r.Version, Probe: probe}.Do(r.Binary, r.SHA256, r.Size, sig)
	} else {
		err = release.Install(r.Binary, exe, r.SHA256, r.Size, sig, probe)
	}
	if err != nil {
		return fmt.Errorf("replacing %s: %v", exe, err)
	}
	kept := exe + ".old"
	if restartServer {
		kept = exe + ".prev, then .old once the server answers"
	}
	fmt.Fprintf(env.Stdout, "swbctl %s → %s (%s; the previous one is %s)\n", core.Build, r.Version, exe, kept)
	if restartServer {
		if err := restartUnit(hostsvc.ServerUnit); err != nil {
			// the new build is in place and on trial; the server still runs the old one, which
			// refuses further updates until the new one has started and answered its /health
			return fmt.Errorf("%s %s is installed, but restarting %s failed: %v; restart it (systemctl --user restart %s): "+
				"until the new build runs and answers, further updates are refused", filepath.Base(exe), r.Version, hostsvc.ServerUnit, err, hostsvc.ServerUnit)
		}
		fmt.Fprintf(env.Stdout, "restarted %s\n", hostsvc.ServerUnit)
	}
	return nil
}

func serverEntry(ctx context.Context, env *Env, args []string) error {
	if len(args) == 0 || args[0] != "update" {
		return usagef("usage: swbctl server update [--to VERSION|latest] [--from DIR | --binary FILE] [--json]")
	}
	return serverUpdate(ctx, env, args[1:])
}

// serverWait is how long `server update` waits for the server to come back as the new version.
var serverWait = 90 * time.Second

func serverUpdate(ctx context.Context, env *Env, args []string) (err error) {
	asJSON, args, err := jsonFlags(args)
	if err != nil {
		return err
	}
	ev := &events{}
	say := func(format string, a ...any) { fmt.Fprintf(env.Stdout, format+"\n", a...) }
	if asJSON {
		ev.s = jsonui.NewStream(env.Stdout)
		say = func(format string, a ...any) { fmt.Fprintf(env.Stderr, format+"\n", a...) }
		ev.hello("server update")
		defer func() { err = ev.fail(err) }()
	}
	fs := flag.NewFlagSet("server update", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	to := fs.String("to", "", "")
	from := fs.String("from", "", "")
	binary := fs.String("binary", "", "")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 || (*binary != "" && *from != "") {
		return usagef("usage: swbctl server update [--to VERSION|latest] [--from DIR | --binary FILE] [--json]")
	}
	var w struct {
		Version   string `json:"version"`
		Arch      string `json:"arch"`
		Updatable bool   `json:"updatable"`
		// its uploads are staging and the POST alone is confirmed (one card for an update);
		// an older server confirms each of the three requests
		OneConfirm bool `json:"update_one_confirm"`
	}
	if err := call("GET", "/whoami", nil, &w); err != nil {
		return err
	}
	if !release.Linux(w.Arch).Valid() {
		return fmt.Errorf("the server at %s says its CPU is %q: there is no release for it", base, w.Arch)
	}
	if !w.Updatable {
		return fmt.Errorf("the server at %s (%s) can't replace its own binary (a package installed it, or it can't restart itself): update it on its computer", base, w.Version)
	}

	var bin, sigFile, version, wantSum string
	if *binary != "" {
		// a build of your own: only a development server takes it (a release server wants a signature)
		bin, version = *binary, *to
		if version == "" || version == "latest" {
			if version, err = runVersion(ctx, bin); err != nil {
				return fmt.Errorf("%v: pass --to with the version %s says", err, bin)
			}
		}
	} else {
		explicit := *to != "" && *to != "latest"
		want := *to
		if want == "" {
			if want, err = ownRelease("--to"); err != nil {
				return err
			}
		}
		f, err := newFetcher(env, *from)
		if err != nil {
			return err
		}
		f.Progress = ev.progress("download")
		r, err := f.Get(ctx, want, release.Linux(w.Arch))
		if err != nil {
			return err
		}
		bin, sigFile, version, wantSum = r.Binary, r.UpdateSig, r.Version, r.SHA256
		if c, ok := release.Compare(version, w.Version); ok && c < 0 {
			if !explicit {
				say("the server (%s) is newer than %s: nothing to do", w.Version, version)
				ev.emit("result", "version", w.Version, "previous", w.Version, "server", base, "changed", false)
				ev.emit("done")
				return nil
			}
			if !release.IsDevBuild(w.Version) {
				return fmt.Errorf("release %s is older than the server at %s (%s): %v", version, base, w.Version, release.ErrDowngrade)
			}
		}
	}
	if version == w.Version {
		say("the server at %s is %s already", base, version)
		ev.emit("result", "version", version, "previous", w.Version, "server", base, "changed", false)
		ev.emit("done")
		return nil
	}
	say("updating the server at %s: %s → %s (linux/%s)", base, w.Version, version, w.Arch)
	binSum, err := upload("swbctl", bin, wantSum, ev.progress("upload"), !w.OneConfirm)
	if err != nil {
		return err
	}
	// the install names what it installs: the confirmation it asks for covers those bytes
	req := map[string]any{"version": version, "binary_sha256": binSum}
	if sigFile != "" {
		sigSum, err := upload(release.UpdateSigName, sigFile, "", nil, !w.OneConfirm)
		if err != nil {
			return err
		}
		req["sig_sha256"] = sigSum
	}
	// a pre-release named with --to is asked for on purpose: a server that isn't a pre-release
	// takes one only then (review S4)
	if *to != "" && *to != "latest" && release.IsPrerelease(version) {
		req["prerelease"] = true
	}
	if err := call("POST", "/server/update", req, nil); err != nil {
		return err
	}
	if err := waitForVersion(ctx, version); err != nil {
		return err
	}
	say("the server at %s is %s now (the previous build is kept beside it as swbctl.old once the new one answers, else swbctl.prev)", base, version)
	ev.emit("result", "version", version, "previous", w.Version, "server", base, "changed", true)
	ev.emit("done")
	return nil
}

// runVersion is a local file's `version` (it must run here).
func runVersion(ctx context.Context, bin string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "version").Output()
	if err != nil {
		return "", fmt.Errorf("%s doesn't run here (%v)", bin, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// upload PUTs a file to /server/update/<name> and gives its SHA-256. The file is opened once and
// hashed (with wantSum, checked to be the verified one), and those same bytes are sent (not the
// path opened again). On a server that confirms the upload itself (preconfirm: one from before
// update_one_confirm) the credential is bound to the body's hash, which is known before a byte
// goes up: a paired swbctl gets it first — a card is waited for on GET
// /auth/confirmations/{id} — and uploads the file once, instead of once to learn
// confirm_required and again on every poll while the card waits. Otherwise it sends straight
// away, and answers a confirm_required the same way.
func upload(name, path, wantSum string, progress func(done, total int64), preconfirm bool) (string, error) {
	target := api.CanonicalTarget("/api/v1/server/update/" + name)
	purpose := "swbctl PUT " + target
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if wantSum != "" && sum != wantSum {
		return "", fmt.Errorf("%s changed since it was checked against the signed manifest: not sent", path)
	}
	credential := func() (string, error) {
		cred, err := confirmCredential("PUT", target, sum, purpose, sayOut)
		if err != nil {
			return "", fmt.Errorf("uploading %s: %w", name, err)
		}
		if isCard(cred) {
			if err := awaitCard(context.Background(), cred, sayOut); err != nil {
				return "", fmt.Errorf("uploading %s: %w", name, err)
			}
		}
		return cred, nil
	}
	var cred string
	if preconfirm && deviceToken() != "" {
		if cred, err = credential(); err != nil {
			return "", err
		}
	}
	for {
		// a section of the open file per attempt: the request doesn't close the file, and a
		// second attempt sends the same bytes from the start
		var body io.Reader = io.NewSectionReader(f, 0, fi.Size())
		if progress != nil {
			body = &countingReader{r: body, total: fi.Size(), report: progress}
		}
		req, err := request(context.Background(), "PUT", "/server/update/"+name, body)
		if err != nil {
			return "", err
		}
		req.ContentLength = fi.Size()
		req.Header.Set("Content-Type", "application/octet-stream")
		if cred != "" {
			req.Header.Set("X-Switchboard-Confirm", cred)
		}
		resp, err := send(httpClient, req)
		if err != nil {
			if cred == "" && err.Error() == "confirm_required" {
				if cred, err = credential(); err != nil {
					return "", err
				}
				continue
			}
			return "", fmt.Errorf("uploading %s: %v", name, err)
		}
		resp.Body.Close()
		if progress != nil {
			progress(fi.Size(), fi.Size())
		}
		return sum, nil
	}
}

type countingReader struct {
	r           io.Reader
	done, total int64
	last        time.Time
	report      func(done, total int64)
}

func (c *countingReader) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	c.done += int64(n)
	if now := time.Now(); now.Sub(c.last) >= 200*time.Millisecond {
		c.last = now
		c.report(c.done, c.total)
	}
	return n, err
}

// versionPoll is the gap between waitForVersion's looks (tests shrink it).
var versionPoll = time.Second

// waitForVersion polls /health until the server answers as version.
func waitForVersion(ctx context.Context, version string) error {
	c := serverClient(5 * time.Second)
	deadline := time.Now().Add(serverWait)
	last := ""
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(versionPoll):
		}
		req, err := http.NewRequestWithContext(ctx, "GET", base+"/api/v1/health", nil)
		if err != nil {
			return err
		}
		req.Header.Set(api.ClientAPIHeader, strconv.Itoa(clientAPI))
		resp, err := c.Do(req)
		if err != nil {
			continue // restarting
		}
		var h struct {
			Version string `json:"version"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&h)
		resp.Body.Close()
		if h.Version == version {
			return nil
		}
		last = h.Version
	}
	if last != "" {
		return fmt.Errorf("the server at %s still says %s after %s, not %s: see its log (journalctl --user -u %s); "+
			"the build it ran before is kept beside it as swbctl.prev (docs: Update the server and app, \"Going back\")", base, last, serverWait, version, hostsvc.ServerUnit)
	}
	return fmt.Errorf("the server at %s didn't come back within %s: see its log (journalctl --user -u %s)", base, serverWait, hostsvc.ServerUnit)
}

// installSelfEntry is `swbctl install-self <file> [--sig F]`: this swbctl put in place of the
// program at file (a server's ~/.local/bin/swbctl) the way every update is (release.Install):
// copied beside it while hashed, renamed over it, with its release's signature F beside it (none:
// a stale one goes), and the build there before kept as <file>.old with its own signature; one
// update of the file at a time (its lock). setup-host.sh installs a server's swbctl this way
// (review S8), never by copying over it.
func installSelfEntry(ctx context.Context, env *Env, args []string) error {
	fs := flag.NewFlagSet("install-self", flag.ContinueOnError)
	sigPath := fs.String("sig", "", "")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 || pos[0] == "" {
		return usagef("usage: swbctl install-self <file> [--sig SWBCTL.SIG]")
	}
	self, err := selfPath()
	if err != nil {
		return err
	}
	dst, err := filepath.Abs(pos[0])
	if err != nil {
		return err
	}
	if a, err := filepath.EvalSymlinks(dst); err == nil {
		if a == self {
			return fmt.Errorf("%s is this swbctl itself", dst)
		}
		dst = a
	}
	sum, size, err := release.FileSHA256(self)
	if err != nil {
		return err
	}
	var sig []byte
	if *sigPath != "" {
		f, err := os.Open(*sigPath)
		if err != nil {
			return err
		}
		sig, err = io.ReadAll(io.LimitReader(f, release.MaxUpdateSig+1))
		f.Close()
		if err != nil {
			return err
		}
		if len(sig) > release.MaxUpdateSig {
			return fmt.Errorf("%s is over %d KB: not a release's manifest and signature", *sigPath, release.MaxUpdateSig>>10)
		}
		// it must vouch for these very bytes: a server serves it to its machines as this build's
		if _, err := release.CheckSigned(sum, size, release.Own(), sig); err != nil {
			return fmt.Errorf("%s isn't this swbctl's release signature: %v", *sigPath, err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if err := release.Install(self, dst, sum, size, sig, nil); err != nil {
		return err
	}
	fmt.Fprintf(env.Stdout, "installed swbctl %s as %s\n", core.Build, dst)
	return nil
}
