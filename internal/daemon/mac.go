package daemon

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/Sh1d0w/switchboard-core/internal/machine"
	"github.com/Sh1d0w/switchboard-core/internal/machine/macagent"
	"github.com/Sh1d0w/switchboard-core/internal/machine/upstream"
)

// logMax is how long the LaunchAgent's log may grow: launchd never cuts one.
const logMax = 10 << 20

// cappedLog is a log file, emptied when it has grown past max.
type cappedLog struct {
	f   *os.File
	max int64
}

func (c cappedLog) Write(p []byte) (int, error) {
	if fi, err := c.f.Stat(); err == nil && fi.Size() > c.max {
		_ = c.f.Truncate(0)
	}
	return c.f.Write(p)
}

// macServe is `swbctl machine serve` on a Mac, as its LaunchAgent runs it: the Mac's own agent
// (internal/machine/macagent). A removal ends it with everything of the install gone.
func macServe(ctx context.Context, up *upstream.Server) error {
	s, err := macagent.NewSetup(Stdout)
	if err != nil {
		return err
	}
	if f, err := os.OpenFile(s.Log(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
		defer log.SetOutput(log.Writer())
		log.SetOutput(cappedLog{f, logMax})
	}
	err = (&macagent.Agent{Up: up, Provider: s.Provider, Name: macagent.Name, DataDir: s.Data()}).Run(ctx)
	if !errors.Is(err, machine.ErrRemoved) {
		return err
	}
	log.Print(err)
	if err := s.RemoveFiles(); err != nil {
		return err
	}
	return s.Unload(context.WithoutCancel(ctx)) // (launchd ends this process with it)
}

// MachineInstall is `swbctl machine install` on a Mac: what the install commands of a server end
// with there (assets/install-machine.sh, scripts/add-machine.sh).
func MachineInstall(args []string) error {
	fs := flag.NewFlagSet("machine install", flag.ContinueOnError)
	server := fs.String("server", "", "the server's address")
	plainOK := fs.Bool("plain-ok", false, "plain http to the server's private mesh address is fine")
	tokenStdin := fs.Bool("token-stdin", false, "read the machine token from stdin (without it, the one it has is kept)")
	sig := fs.String("update-sig", "", "the file of this swbctl's release signature")
	accept := fs.Bool("accept-isolation", false, "accept the weaker isolation of chats on a Mac without being asked")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if *server == "" || fs.NArg() > 0 {
		return usageErr("swbctl machine install --server URL [--plain-ok] [--token-stdin] [--accept-isolation]")
	}
	if !onMac {
		return errors.New("swbctl machine install is for a Mac: on Linux, swbctl setup machine --here")
	}
	s, err := macagent.NewSetup(Stdout)
	if err != nil {
		return err
	}
	token := ""
	if *tokenStdin {
		token, _ = bufio.NewReader(os.Stdin).ReadString('\n')
		token = strings.TrimSpace(token)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return s.Install(ctx, macagent.Join{Server: *server, Token: token, PlainOK: *plainOK, UpdateSig: *sig, Agree: func(notice string) error {
		fmt.Fprintf(Stdout, "\n%s\n\n", notice)
		if *accept {
			return nil
		}
		return askYes()
	}})
}

// askYes asks on the terminal: stdin is the installer's script, or the token.
func askYes() error {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return errors.New("there is no terminal to accept this on: run it again with --accept-isolation")
	}
	defer tty.Close()
	fmt.Fprint(tty, "Type yes to run chats on this Mac: ")
	said, _ := bufio.NewReader(tty).ReadString('\n')
	if strings.TrimSpace(said) != "yes" {
		return errors.New("not accepted: nothing was installed")
	}
	return nil
}

func macUninstall() error {
	s, err := macagent.NewSetup(Stdout)
	if err != nil {
		return err
	}
	if err := s.Uninstall(context.Background()); err != nil {
		return err
	}
	fmt.Fprintln(Stdout, "Done: Switchboard is gone from this Mac (the Docker app was left as it was).")
	return nil
}
