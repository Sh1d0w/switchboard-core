package macagent

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Provider is the Docker app whose Linux VM runs the helper and the chats.
type Provider interface {
	Name() string // as MachineInfo.Provider says it
	// Command is the docker CLI against it.
	Command(ctx context.Context, args ...string) *exec.Cmd
	// Start starts it; it needn't answer yet when this returns.
	Start(ctx context.Context) error
}

// DockerDesktop is Docker Desktop, by its own context: another Docker may be the CLI's default.
type DockerDesktop struct{}

// desktopBin is where Docker Desktop keeps its docker command and the credential helpers that
// command runs: a LaunchAgent's PATH has no links to them.
const desktopBin = "/Applications/Docker.app/Contents/Resources/bin"

func (DockerDesktop) Name() string { return "docker-desktop" }

func (DockerDesktop) cli(ctx context.Context, args ...string) *exec.Cmd {
	cli := desktopBin + "/docker"
	if _, err := os.Stat(cli); err != nil {
		cli = "docker"
	}
	cmd := exec.CommandContext(ctx, cli, args...)
	cmd.Env = append(os.Environ(), "PATH="+desktopBin+":/usr/local/bin:"+os.Getenv("PATH"))
	return cmd
}

func (d DockerDesktop) Command(ctx context.Context, args ...string) *exec.Cmd {
	return d.cli(ctx, append([]string{"--context", "desktop-linux"}, args...)...)
}

func (d DockerDesktop) Start(ctx context.Context) error {
	out, err := d.cli(ctx, "desktop", "start", "--detach").CombinedOutput()
	if err != nil {
		return fmt.Errorf("docker desktop start: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// docker runs a docker command and returns its trimmed output.
func (a *Agent) docker(ctx context.Context, args ...string) (string, error) {
	var errb strings.Builder
	cmd := a.Provider.Command(ctx, args...)
	cmd.Stderr = &errb
	out, err := cmd.Output()
	if err != nil {
		said := strings.TrimSpace(errb.String())
		return "", fmt.Errorf("docker %s: %v: %s", args[0], err, said[max(0, len(said)-2000):]) // (a build's last lines)
	}
	return strings.TrimSpace(string(out)), nil
}

// providerRetry is how often a Docker that is down is asked again.
var providerRetry = 3 * time.Second

// waitProvider waits until the provider answers, and gives its VM's CPU. It is started once in
// this agent's life: one the user quit later stays quit until they start it.
func (a *Agent) waitProvider(ctx context.Context) (arch string, err error) {
	for said := false; ; {
		arch, err := a.docker(ctx, "version", "--format", "{{.Server.Arch}}")
		if err == nil {
			return arch, nil
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if !a.started {
			a.started = true
			log.Printf("starting %s", a.Provider.Name())
			if err := a.Provider.Start(ctx); err != nil {
				log.Print(err)
			}
		} else if !said {
			said = true
			log.Printf("waiting for %s: %v", a.Provider.Name(), err)
		}
		if err := sleep(ctx, providerRetry); err != nil {
			return "", err
		}
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-time.After(d):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
