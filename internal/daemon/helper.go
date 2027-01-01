package daemon

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/machine"
	"github.com/Sh1d0w/switchboard-core/internal/machine/link"
	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// MachineHelper is `swbctl machine helper`: the machine agent in a container of a Mac's Docker app,
// started by that Mac's own agent (internal/machine/macagent), which holds the token.
func MachineHelper(args []string) error {
	fs := flag.NewFlagSet("machine helper", flag.ContinueOnError)
	socket := fs.String("link", "", "the socket this computer's links come to")
	image := fs.String("image", "", "this container's image")
	label := fs.String("label", "", "the label of what it makes for its chats")
	volumes := map[string]string{} // path -> name
	folder := func(name, usage string) *string {
		at := new(string)
		fs.Func(name, usage+" (<volume>:<its path>)", func(v string) error {
			vol, path, ok := strings.Cut(v, ":")
			if !ok || vol == "" || !strings.HasPrefix(path, "/") {
				return usageErr("%q isn't <volume>:<path>", v)
			}
			*at, volumes[path] = path, vol
			return nil
		})
		return at
	}
	data, run, secrets := folder("data", "the data directory"), folder("run", "the sockets"), folder("secrets", "the secrets (tmpfs)")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if *socket == "" || *image == "" || *label == "" || len(volumes) != 3 || fs.NArg() > 0 {
		return usageErr("swbctl machine helper is run by swbctl machine serve on a Mac")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	if err := core.UseVolumes(ctx, volumes, *image); err != nil {
		return err
	}
	h, err := link.Listen(ctx, *socket, func(err error) { cancel(err) })
	if err != nil {
		return err
	}
	a := &machine.Agent{Up: h, Host: h, DataDir: *data, RunDir: *run, SecretDir: *secrets,
		Boxes: &sidecar.Boxes{Docker: core.Docker, Image: *image, Label: *label}}
	if err := a.Run(ctx); err != nil {
		return err
	}
	if err := context.Cause(ctx); errors.Is(err, link.ErrOtherBuild) {
		return err // (Docker starts it again, to serve what its computer is now)
	}
	return nil
}

// MachineLink is `swbctl machine link <socket>`, in the helper's container: a link's far end.
func MachineLink(args []string) error {
	if len(args) != 1 {
		return usageErr("swbctl machine link <socket>")
	}
	return link.Pipe(args[0], os.Stdin, os.Stdout)
}

// MachineClear is `swbctl machine clear <data>`, in the helper's container: the chats' containers
// and images gone, before the computer removes the helper and its volumes.
func MachineClear(args []string) error {
	if len(args) != 1 {
		return usageErr("swbctl machine clear <data directory>")
	}
	done, err := machine.RemoveWork(context.Background(), args[0])
	for _, d := range done {
		fmt.Fprintln(Stdout, d)
	}
	return err
}
