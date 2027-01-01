package daemon

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/hostlimit"
	"github.com/Sh1d0w/switchboard-core/internal/machine"
	"github.com/Sh1d0w/switchboard-core/internal/machine/upstream"
	"github.com/Sh1d0w/switchboard-core/internal/osutil"
)

// onMac: this computer runs its chats in a Docker app's VM (mac.go).
const onMac = runtime.GOOS == "darwin"

// machineFlags are `swbctl machine serve|uninstall`'s -data and -run.
func machineFlags(name string) (*flag.FlagSet, *string, *string) {
	fs := flag.NewFlagSet("machine "+name, flag.ContinueOnError)
	home, _ := os.UserHomeDir()
	dataDefault := filepath.Join(osutil.XDGDir(os.Getenv, "XDG_DATA_HOME", filepath.Join(home, ".local", "share")), "switchboard-machine")
	runDefault := filepath.Join(os.TempDir(), "sbm-"+strconv.Itoa(os.Getuid()))
	if x := osutil.XDGDir(os.Getenv, "XDG_RUNTIME_DIR", ""); x != "" {
		runDefault = filepath.Join(x, "sbm")
	}
	data := fs.String("data", dataDefault, "data directory (repositories, chat workspaces)")
	run := fs.String("run", runDefault, "runtime directory for sockets and secrets (tmpfs, short path)")
	return fs, data, run
}

// MachineServe is `swbctl machine serve`: this computer as one of a control plane's machines.
// SB_SERVER (the control plane's address) and SB_TOKEN (this machine's token) come from the
// environment, as the installer writes them (SB_PLAIN_OK=1: plain HTTP is fine); SB_TOKEN_FILE
// (or the data directory's own token file) holds a rotated token and wins over SB_TOKEN at
// start — and when a token is refused, the agent picks up a new one from either file while it
// runs (an Owner's rotate instructions work without a restart). It returns
// machine.ErrRemoved when the control plane removed this machine (exit 3: the service doesn't
// restart on it). A self-update re-execs the new binary with os.Args and doesn't return.
func MachineServe(args []string) error {
	fs, data, run := machineFlags("serve")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return usageErr("swbctl machine serve takes -data and -run only, not %q", fs.Arg(0))
	}
	if len(filepath.Join(*run, "t", "t0123456789", "egress.sock")) > 100 {
		return fmt.Errorf("runtime dir %q is too long for unix sockets; pass a shorter -run", *run)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// The token: the file the last rotation kept it in (SB_TOKEN_FILE, or this machine's data
	// directory) when there is one, else the env's (what the installer wrote). A token is
	// validated to its shape (sbm_ + 64 hex) wherever it is read: it goes into the env file
	// the service manager loads verbatim.
	tokenFile := os.Getenv("SB_TOKEN_FILE")
	if tokenFile == "" {
		tokenFile = filepath.Join(*data, "token")
	}
	tok := os.Getenv("SB_TOKEN")
	if !core.ValidMachineToken(tok) {
		tok = ""
	}
	if b, err := os.ReadFile(tokenFile); err == nil {
		if t := strings.TrimSpace(string(b)); core.ValidMachineToken(t) {
			tok = t // a rotated token outlives the env file's
		}
	}
	up, err := upstream.New(os.Getenv("SB_SERVER"), tok, tokenFile, os.Getenv("SB_PLAIN_OK") == "1")
	if err != nil {
		return err
	}
	if onMac {
		return macServe(ctx, up)
	}
	a := &machine.Agent{Up: up, DataDir: *data, RunDir: *run}
	go hostlimit.Here().Keep(ctx) // the chats' slice's memory ceiling, and this process out of the OOM killer's way
	err = a.Run(ctx)
	if errors.Is(err, machine.ErrRemoved) {
		log.Print(err)
	}
	return err
}

// MachineCheck is `swbctl machine check`: can this computer reach SB_SERVER as the machine
// service would.
func MachineCheck(args []string) error {
	fs := flag.NewFlagSet("machine check", flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: swbctl machine check   (no arguments: it reads SB_SERVER and SB_PLAIN_OK, and checks this computer can reach that server)")
	}
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if len(fs.Args()) > 0 {
		return usageErr("swbctl machine check takes no arguments (it reads SB_SERVER and SB_PLAIN_OK)")
	}
	msg, err := upstream.CheckServer(strings.TrimRight(os.Getenv("SB_SERVER"), "/"), os.Getenv("SB_PLAIN_OK") == "1")
	if err != nil {
		return err
	}
	fmt.Fprintln(Stdout, msg)
	return nil
}

// MachineUninstall is `swbctl machine uninstall`: it stops the machine service and removes what
// Switchboard put on this computer as a machine (machine.Uninstall), for a machine whose control
// plane is gone. Removing it in the app does the same by itself.
func MachineUninstall(args []string) error {
	fs, data, run := machineFlags("uninstall")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return usageErr("swbctl machine uninstall takes -data and -run only, not %q", fs.Arg(0))
	}
	if onMac {
		return macUninstall()
	}
	// (run with sudo for an install that ran as another user: that user's manager runs it)
	owner, _ := machine.InstallOwner(*data)
	if out, err := exec.Command("systemctl", append(machine.UserCtl(owner), "stop", "switchboard-machine")...).CombinedOutput(); err != nil {
		// (another user's manager that doesn't run runs no service of theirs either)
		if s := strings.TrimSpace(string(out)); !strings.Contains(s, "not loaded") && !strings.Contains(s, "not found") &&
			!(owner != "" && strings.Contains(s, "Failed to connect to bus")) {
			// (uninstalling under a running machine service would race it)
			return fmt.Errorf("couldn't stop the service switchboard-machine, so nothing was removed: %v: %s", err, s)
		}
	}
	done, err := machine.Uninstall(context.Background(), *data, *run)
	for _, d := range done {
		fmt.Fprintln(Stdout, d)
	}
	if err != nil {
		return fmt.Errorf("left behind:\n%v\nRun it again once that's fixed (as a user who can use Docker)", err)
	}
	fmt.Fprintln(Stdout, "Done: Switchboard is gone from this computer (Docker and the network were left as they were).")
	return nil
}
