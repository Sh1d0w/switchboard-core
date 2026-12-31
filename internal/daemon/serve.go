// Package daemon is swbctl's long-running and on-this-computer verbs: `swbctl serve` (the
// control plane, which also runs chats on this computer), `swbctl machine serve|check|uninstall`
// (this computer as one of a control plane's machines), `swbctl restore`, `swbctl backup-reset`
// and `swbctl network check`. internal/cli registers them; nothing here imports it.
package daemon

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/api"
	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/hostlimit"
	"github.com/Sh1d0w/switchboard-core/internal/listen"
	"github.com/Sh1d0w/switchboard-core/internal/logring"
	"github.com/Sh1d0w/switchboard-core/internal/osutil"
	"github.com/Sh1d0w/switchboard-core/internal/release"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Serve is `swbctl serve [flags]`: the control plane, which also runs chats on this computer.
// It returns when the server stops; an update's restart re-execs the installed binary with
// the same command line (os.Args, so `swbctl serve …` again) and doesn't return.
func Serve(args []string) error {
	runDefault := filepath.Join(os.TempDir(), "switchboard-"+strconv.Itoa(os.Getuid()))
	if x := osutil.XDGDir(os.Getenv, "XDG_RUNTIME_DIR", ""); x != "" {
		runDefault = filepath.Join(x, "switchboard")
	}

	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	var nf netFlags
	nf.register(fs)
	addr := &nf.addr
	data := fs.String("data", dataDefault(), "data directory")
	run := fs.String("run", runDefault, "runtime directory for sockets (tmpfs, short path)")
	repo := fs.String("repo", "", "use runner/ and images/ from this Switchboard checkout instead of the built-in ones (development)")
	idle := fs.Duration("idle-stop", 30*time.Minute, "stop chat containers idle this long")
	allowUnsigned := fs.Bool("allow-unsigned-updates", false, "a development build installs any uploaded update, unsigned too (development; a release build ignores it)")
	authMode := fs.String("auth", "", "device auth mode: locked or enforced (empty: keep the stored one; a new server is locked until its first claim)")
	grace := fs.String("grace", "", "ignored: the grace period was removed")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return usageErr("swbctl serve takes flags only (swbctl serve -h), not %q", fs.Arg(0))
	}
	// The server's own log goes to stderr (the journal) and is kept in memory too, for
	// GET /api/v1/log: what is logged before the engine is up waits, and is masked with every
	// credential and scrubbed like the lines after it (core.Config.Log).
	logRing := logring.NewHeld(logring.DefaultBytes)
	log.SetOutput(io.MultiWriter(logRing, os.Stderr))
	// A release build ignores the flag rather than refusing it: an update restarts the server
	// with the same command line, so a development server started with it that is updated to a
	// release must still start (access-decisions.md, 2026-12-09).
	if *allowUnsigned && !release.IsDevBuild(core.Build) {
		log.Printf("updates: -allow-unsigned-updates ignored: %s is a release build, which installs only signed releases", core.Build)
		*allowUnsigned = false
	}

	// The control plane and this computer's machine daemon run in one process. It always
	// listens on loopback; network.go adds the rest.
	nw, err := nf.network()
	if err != nil {
		return err
	}
	var srv *http.Server
	var mesh *listen.Mesh
	if len(nf.specs) > 0 { // mesh listeners: refused now if unsafe, before anything starts
		if err := listen.Precheck(nf.specs, nf.allow); err != nil {
			return err
		}
		mesh = listen.NewMesh(nf.specs, nf.allow, func(l net.Listener) { _ = srv.Serve(l) })
		nw.Mesh = mesh
		core.DenyNets(mesh.Denied) // agents may not reach the mesh
	}
	unlock, err := core.LockDataDir(*data) // (before a restore is put in place)
	if err != nil {
		return err
	}
	defer unlock()
	// a restore the app prepared (on this new, empty server) goes in place before anything opens
	if done, aside, err := core.FinishPendingRestore(*data); err != nil {
		return fmt.Errorf("putting the restored backup in place: %v", err)
	} else if done {
		log.Printf("restored from a backup (the data from before is in %s)", aside)
	}
	if err := os.MkdirAll(*data, 0o700); err != nil {
		return err
	}
	runnerDir, imagesDir, err := core.WriteAssets(filepath.Join(*data, "assets"))
	if err != nil {
		return err
	}
	if *repo != "" {
		if _, err := os.Stat(filepath.Join(*repo, "runner", "main.ts")); err != nil {
			return fmt.Errorf("runner not found under %s", *repo)
		}
		runnerDir, imagesDir = filepath.Join(*repo, "runner"), filepath.Join(*repo, "images")
	}
	if len(filepath.Join(*run, "t", "t0123456789", "egress.sock")) > 100 {
		return fmt.Errorf("runtime dir %q is too long for unix sockets; pass a shorter -run", *run)
	}
	_ = os.Remove(filepath.Join(*data, "token")) // from when the API took one
	st, err := store.Open(filepath.Join(*data, "switchboard.db"))
	if err != nil {
		return err
	}
	defer st.Close()
	// Keys and secrets are encrypted with a key kept outside the database file.
	if err := openVault(st, *data); err != nil {
		return err
	}
	chatUID, chatGID := core.ResolveChatUser() // (root: the sb-chat user, never uid 0)
	core.SetChatUser(chatUID, chatGID)
	eng, err := core.New(core.Config{
		DataDir: *data, RunDir: *run,
		RunnerDir: runnerDir, ImagesDir: imagesDir,
		UID: chatUID, GID: chatGID,
		Log: logRing,
	}, st)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Device auth: the mode and the bootstrap secret (minted and printed to the
	// terminal the first time). Before anything serves.
	if *grace != "" {
		fmt.Fprintln(os.Stderr, "switchboard: warning: -grace was removed and is ignored: take it out of the service's command")
	}
	if _, err := eng.InitAuth(*authMode, os.Stderr); err != nil {
		return err
	}
	if err := eng.RemoveWorkflows(); err != nil { // (before Restore takes a workflow's chats back as consults)
		return fmt.Errorf("removing workflows: %w", err)
	}
	eng.AfterRestore()
	eng.Restore()
	go eng.SweepRemovedRepos(ctx) // the server's own start: leftovers of removals done before there was a sweep
	go eng.StartWebSearch()       // the built-in SearXNG, when it's in use
	go eng.Reconcile(ctx, *idle)
	go eng.RunResources(ctx) // Docker for agents: this server's chats' VMs
	go eng.RunDevices(ctx)   // Android devices: this server's chats' devices
	go eng.RunBrowsers(ctx)  // agents' browser: this server's chats' browsers, every machine's idle rule
	go eng.RunAutomations(ctx)
	go eng.RunOperatorFollow(ctx) // news of the chats Operator gave work to
	go eng.RunMemoryTidies(ctx)
	go eng.RunMcpKeepAlive(ctx)   // connected tools' sign-ins, renewed weekly
	go hostlimit.Here().Keep(ctx) // the chats' slice's memory ceiling, and this process out of the OOM killer's way
	// usage samples, for placing new chats and for each machine's pressure
	go eng.SampleMachines(ctx)
	// backups run only once the user turned them on
	go eng.RunBackups(ctx)
	go eng.RefreshEffortsOnce(ctx) // models stored before effort levels were read get them
	eng.TestUntestedModels()       // self-hosted models never tested (in the background)
	go func() {                    // build the base image early so the first chat starts fast
		bctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
		defer cancel()
		if _, _, err := eng.EnsureBaseImage(bctx, func(s string) { log.Print(strings.TrimSpace(tailLines(s, 3))) }); err != nil {
			log.Printf("base image: %v", err)
		}
	}()

	// An update restarts the server: it stops as on SIGTERM (chats keep running), then runs
	// what's installed now in its place.
	var restarting atomic.Bool
	restart := func() { restarting.Store(true); stop() }
	srv = &http.Server{Handler: nw.HostGuard(api.NewWithNetwork(eng, nw, api.Updates{Restart: restart, AllowUnsigned: *allowUnsigned})), ReadHeaderTimeout: 10 * time.Second}
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	if mesh != nil {
		if err := mesh.Start(); err != nil {
			return err
		}
		go mesh.Run(ctx) // checks the interfaces again every 30 seconds
	}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	log.Printf("switchboard %s listening on http://%s (data %s)", core.Build, *addr, *data)
	log.Printf("updates: %s", release.UpdateMode(core.Build, *allowUnsigned))
	go warnUnsigned()
	go passTrial(ctx, "http://"+ln.Addr().String())
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-stopped // requests in flight finish (5 seconds at most)
	log.Print("stopped (chat containers keep running and reconnect on next start)")
	// eng.Close (stop background work, wait for it, close the chats' sockets) isn't called
	// here on purpose: it waits for every background job, and some (a container start, a
	// workspace check, git on a slow remote) take minutes or don't stop with their context,
	// so a stop or an update's restart could hang. Exiting ends them as it always has; the
	// containers reconnect on the next start. Wire it in only with a bound on the wait.
	if restarting.Load() {
		exe, err := os.Executable()
		if err == nil {
			exe, err = filepath.EvalSymlinks(exe)
		}
		if err == nil {
			st.Close()
			log.Printf("restarting %s", exe)
			// the whole command line (swbctl serve -addr …), not only serve's flags
			err = syscall.Exec(exe, os.Args, os.Environ())
		}
		return fmt.Errorf("restart: %v", err)
	}
	return nil
}

func tailLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// openVault loads the vault key and turns on encryption, finishing a rotation the server
// didn't survive: when the key in use can't open what's sealed (a column value or a settings
// row) and a rotation's next key is there, that one opened the database (the re-seal
// committed before the rename), so it becomes the key. A .next whose re-seal never committed
// (it's one transaction) is dropped.
func openVault(st *store.Store, dataDir string) error {
	keyPath := filepath.Join(dataDir, "vault.key")
	nextPath := keyPath + ".next"
	k, err := store.LoadVaultKey(keyPath)
	if err != nil {
		return err
	}
	first := st.UseVaultKey(k)
	if first == nil {
		first = st.CheckSealedSetting()
	}
	if first == nil {
		if _, serr := os.Stat(nextPath); serr == nil {
			_ = os.Remove(nextPath)
			_ = st.DeleteSettings(store.VaultRotatingKey)
			st.LogAuthAudit("", "vault", "rotate", "abandoned (its re-seal never committed)", "")
			return nil
		}
		// the key in use opens the database and no rotation's key waits: a marker left
		// behind (a crash or a failed delete after the rotation finished, or a lost unsynced
		// delete) is stale, and would refuse every later rotation for good
		if st.Setting(store.VaultRotatingKey) != "" {
			if err := st.DeleteSettings(store.VaultRotatingKey); err != nil {
				// (the server works without it; only a rotation stays refused until a start clears it)
				log.Printf("vault: a finished rotation's marker couldn't be cleared: %v", err)
			} else {
				st.LogAuthAudit("", "vault", "rotate", "stale marker cleared (the rotation had finished)", "")
			}
		}
		return nil
	}
	if _, serr := os.Stat(nextPath); serr != nil {
		return first
	}
	nb, nerr := os.ReadFile(nextPath)
	if nerr != nil || len(nb) != 32 {
		return fmt.Errorf("%v (and the half-finished rotation's key, %s, can't be read)", first, nextPath)
	}
	if uerr := st.UseVaultKey(nb); uerr != nil {
		return fmt.Errorf("%v (and neither does the half-finished rotation's %s)", first, nextPath)
	}
	if cerr := st.CheckSealedSetting(); cerr != nil {
		return fmt.Errorf("%v (and the half-finished rotation's %s doesn't open the settings either)", cerr, nextPath)
	}
	if rerr := os.Rename(nextPath, keyPath); rerr != nil {
		return rerr
	}
	// the adopted key is in place; making the rename durable is best-effort (a failure here
	// can only matter to a power loss in the next moments)
	if ferr := store.FsyncDir(dataDir); ferr != nil {
		log.Printf("vault: the adopted key is in place, but its directory didn't fsync (%v)", ferr)
	}
	_ = st.DeleteSettings(store.VaultRotatingKey)
	st.LogAuthAudit("", "vault", "rotate", "finished (adopted after an interrupted run)", "")
	return nil
}

// passTrial: once this server answers its own /health, an update to this build that was on
// trial has passed (release.PassTrial): the build it replaced becomes swbctl.old, the last
// known-good one. A server that never answers leaves the trial open, and swbctl.prev in place
// to go back to by hand (docs/site/how-to/update.md, "Going back").
func passTrial(ctx context.Context, base string) {
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		return
	}
	if _, err := os.Stat(exe + ".trial"); err != nil {
		return // no update on trial
	}
	// until it passes or the server stops (an open trial refuses the next update, so this keeps
	// trying: every second for a minute, then every 30 seconds), also when ending it failed
	c := &http.Client{Timeout: 5 * time.Second}
	for i := 0; ctx.Err() == nil; i++ {
		if resp, err := c.Get(base + "/api/v1/health"); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				passed, err := release.PassTrial(exe, core.Build)
				if err == nil {
					if passed {
						log.Printf("update: %s answers /health: the build before it is kept as %s.old", core.Build, filepath.Base(exe))
					}
					return
				}
				log.Printf("update: ending the trial of %s: %v", core.Build, err)
			}
		}
		wait := time.Second
		if i >= 60 {
			wait = 30 * time.Second
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}

// warnUnsigned: a server that isn't a development build serves its machines the release's
// signature kept beside its binary (GET /machine/v1/binary.sig); without one, machines that
// aren't development builds won't follow it. Said once at startup (hashing the binary takes a
// moment, so not in the way of serving).
func warnUnsigned() {
	if release.IsDevBuild(core.Build) {
		return
	}
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		return
	}
	if release.SigFor(release.RunningBinary(), exe, runtime.GOARCH) == nil {
		log.Printf("updates: no release signature for this build beside %s (%s.sig): machines that aren't development builds won't take it; put release %s's swbctl.sig there (docs: Update the server and app, \"By hand\")", exe, filepath.Base(exe), core.Build)
	}
}
