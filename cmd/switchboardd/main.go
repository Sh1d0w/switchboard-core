// switchboardd is the Switchboard control plane, which also runs chats on this computer.
// `switchboardd machine` instead makes this computer one of a control plane's machines.
// `switchboardd machine uninstall` removes what that put here (a removed machine does it by itself).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"switchboard/internal/api"
	"switchboard/internal/core"
	"switchboard/internal/listen"
	"switchboard/internal/machine"
	"switchboard/internal/store"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "machine" {
		runMachine()
		return
	}
	if len(os.Args) > 1 && (os.Args[1] == "restore" || os.Args[1] == "backup-reset") {
		run := runRestore
		if os.Args[1] == "backup-reset" {
			run = runBackupReset
		}
		if err := run(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "switchboardd "+os.Args[1]+":", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "check-network" { // the setup script asks before installing
		if err := checkNetwork(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && (os.Args[1] == "version" || os.Args[1] == "-version" || os.Args[1] == "--version") {
		fmt.Println(core.Build)
		return
	}
	runDefault := filepath.Join(os.TempDir(), "switchboard-"+strconv.Itoa(os.Getuid()))
	if x := os.Getenv("XDG_RUNTIME_DIR"); x != "" {
		runDefault = filepath.Join(x, "switchboard")
	}

	var nf netFlags
	nf.register(flag.CommandLine)
	addr := &nf.addr
	data := flag.String("data", dataDefault(), "data directory")
	run := flag.String("run", runDefault, "runtime directory for sockets (tmpfs, short path)")
	repo := flag.String("repo", "", "use runner/ and images/ from this Switchboard checkout instead of the built-in ones (development)")
	idle := flag.Duration("idle-stop", 30*time.Minute, "stop chat containers idle this long")
	flag.Parse()

	// The control plane and this computer's machine daemon run in one process. It always
	// listens on loopback; network.go adds the rest.
	nw, err := nf.network()
	if err != nil {
		log.Fatal(err)
	}
	var srv *http.Server
	var mesh *listen.Mesh
	if len(nf.specs) > 0 { // mesh listeners: refused now if unsafe, before anything starts
		if err := listen.Precheck(nf.specs, nf.allow); err != nil {
			log.Fatal(err)
		}
		mesh = listen.NewMesh(nf.specs, nf.allow, func(l net.Listener) { _ = srv.Serve(l) })
		nw.Mesh = mesh
		core.DenyNets(mesh.Denied) // agents may not reach the mesh
	}
	unlock, err := core.LockDataDir(*data) // (before a restore is put in place)
	if err != nil {
		log.Fatal(err)
	}
	defer unlock()
	// a restore the app prepared (on this new, empty server) goes in place before anything opens
	if done, aside, err := core.FinishPendingRestore(*data); err != nil {
		log.Fatalf("putting the restored backup in place: %v", err)
	} else if done {
		log.Printf("restored from a backup (the data from before is in %s)", aside)
	}
	if err := os.MkdirAll(*data, 0o700); err != nil {
		log.Fatal(err)
	}
	runnerDir, imagesDir, err := core.WriteAssets(filepath.Join(*data, "assets"))
	if err != nil {
		log.Fatal(err)
	}
	if *repo != "" {
		if _, err := os.Stat(filepath.Join(*repo, "runner", "main.ts")); err != nil {
			log.Fatalf("runner not found under %s", *repo)
		}
		runnerDir, imagesDir = filepath.Join(*repo, "runner"), filepath.Join(*repo, "images")
	}
	if len(filepath.Join(*run, "t", "t0123456789", "egress.sock")) > 100 {
		log.Fatalf("runtime dir %q is too long for unix sockets; pass a shorter --run", *run)
	}
	_ = os.Remove(filepath.Join(*data, "token")) // from when the API took one
	st, err := store.Open(filepath.Join(*data, "switchboard.db"))
	if err != nil {
		log.Fatal(err)
	}
	defer st.Close()
	// Keys and secrets are encrypted with a key kept outside the database file.
	vaultKey, err := store.LoadVaultKey(filepath.Join(*data, "vault.key"))
	if err != nil {
		log.Fatal(err)
	}
	if err := st.UseVaultKey(vaultKey); err != nil {
		log.Fatal(err)
	}
	eng, err := core.New(core.Config{
		DataDir: *data, RunDir: *run,
		RunnerDir: runnerDir, ImagesDir: imagesDir,
		UID: os.Getuid(), GID: os.Getgid(),
	}, st)
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	eng.AfterRestore()
	eng.Restore()
	go eng.StartWebSearch() // the built-in SearXNG, when it's in use
	go eng.Reconcile(ctx, *idle)
	go eng.RunAutomations(ctx)
	go eng.RunMemoryTidies(ctx)
	go eng.RunMcpKeepAlive(ctx) // connected tools' sign-ins, renewed weekly
	// usage samples for placing new chats, while there's a choice of machines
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
	srv = &http.Server{Handler: nw.HostGuard(api.NewWithNetwork(eng, nw, restart)), ReadHeaderTimeout: 10 * time.Second}
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	if mesh != nil {
		if err := mesh.Start(); err != nil {
			log.Fatal(err)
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
	log.Printf("switchboard listening on http://%s (data %s)", *addr, *data)
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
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
			err = syscall.Exec(exe, os.Args, os.Environ())
		}
		log.Fatalf("restart: %v", err)
	}
}

// uninstallMachine stops the machine agent's service and removes what Switchboard put on this
// computer as a machine (machine.Uninstall), for a machine whose control plane is gone. Removing
// it in the app does the same by itself.
func uninstallMachine(data, run string) {
	if out, err := exec.Command("systemctl", "--user", "stop", "switchboard-machine").CombinedOutput(); err != nil {
		if s := strings.TrimSpace(string(out)); !strings.Contains(s, "not loaded") && !strings.Contains(s, "not found") {
			// (uninstalling under a running agent would race it)
			fmt.Fprintf(os.Stderr, "Couldn't stop the service switchboard-machine, so nothing was removed: %v: %s\n", err, s)
			os.Exit(1)
		}
	}
	done, err := machine.Uninstall(context.Background(), data, run)
	for _, d := range done {
		fmt.Println(d)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "Left behind:\n%v\nRun it again once that's fixed (as a user who can use Docker).\n", err)
		os.Exit(1)
	}
	fmt.Println("Done: Switchboard is gone from this computer (Docker and the network were left as they were).")
}

func tailLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// runMachine runs the machine agent: SB_SERVER (the control plane's address) and SB_TOKEN
// (this machine's token) come from the environment, as the installer writes them.
func runMachine() {
	if len(os.Args) > 2 && os.Args[2] == "check" { // as the agent would reach SB_SERVER
		msg, err := machine.CheckServer(strings.TrimRight(os.Getenv("SB_SERVER"), "/"), os.Getenv("SB_PLAIN_OK") == "1")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println(msg)
		return
	}
	fs := flag.NewFlagSet("machine", flag.ExitOnError)
	home, _ := os.UserHomeDir()
	dataDefault := filepath.Join(home, ".local", "share", "switchboard-machine")
	if x := os.Getenv("XDG_DATA_HOME"); x != "" {
		dataDefault = filepath.Join(x, "switchboard-machine")
	}
	runDefault := filepath.Join(os.TempDir(), "sbm-"+strconv.Itoa(os.Getuid()))
	if x := os.Getenv("XDG_RUNTIME_DIR"); x != "" {
		runDefault = filepath.Join(x, "sbm")
	}
	data := fs.String("data", dataDefault, "data directory (repositories, chat workspaces)")
	run := fs.String("run", runDefault, "runtime directory for sockets and secrets (tmpfs, short path)")
	uninstall := len(os.Args) > 2 && os.Args[2] == "uninstall"
	if uninstall {
		_ = fs.Parse(os.Args[3:])
	} else {
		_ = fs.Parse(os.Args[2:])
	}
	if uninstall { // what the agent does when its control plane removes it, run by hand
		uninstallMachine(*data, *run)
		return
	}
	if len(filepath.Join(*run, "t", "t0123456789", "egress.sock")) > 100 {
		log.Fatalf("runtime dir %q is too long for unix sockets; pass a shorter --run", *run)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	a := &machine.Agent{Server: os.Getenv("SB_SERVER"), Token: os.Getenv("SB_TOKEN"), DataDir: *data, RunDir: *run, PlainOK: os.Getenv("SB_PLAIN_OK") == "1"}
	if err := a.Run(ctx); errors.Is(err, machine.ErrRemoved) {
		log.Print(err)
		os.Exit(3) // the service doesn't restart on 3
	} else if err != nil {
		log.Fatal(err)
	}
}
