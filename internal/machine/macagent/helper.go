package macagent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/Sh1d0w/switchboard-core/images"
)

// The helper is one container in the provider's VM: the machine agent, with the provider's Docker
// socket (the only container that has it) and three volumes. Chats mount folders of these from
// where Docker keeps them, so the helper has each at that same path.

// linkSocket is in the helper's own file system, where no chat reaches.
const linkSocket = "/run/sb-link.sock"

// volume is one of the helper's: its name's suffix, and the option of the helper's that says where
// it is.
type volume struct {
	suffix, flag string
	opts         []string
}

// (sockets aren't on the tmpfs: one is made anew when its last container ends, and the chats that
// run on would keep the old one's)
var volumes = []volume{
	{"data", "-data", nil},
	{"run", "-run", nil},
	{"secrets", "-secrets", []string{"--opt", "type=tmpfs", "--opt", "device=tmpfs", "--opt", "o=mode=0700"}},
}

func (a *Agent) container() string { return a.Name + "-helper" }

func (a *Agent) label() string { return "switchboard.helper=" + a.Name }

// ensureHelper has a helper of this build running.
func (a *Agent) ensureHelper(ctx context.Context, program string) error {
	image, err := a.helperImage(ctx, program)
	if err != nil {
		return err
	}
	// (a helper that ended on its own is started again by Docker; one someone stopped, here)
	is, err := a.docker(ctx, "ps", "-a", "--filter", "name=^/"+a.container()+"$", "--format", "{{.Image}}\t{{.State}}")
	if err != nil {
		return err
	}
	switch was, state, _ := strings.Cut(is, "\t"); {
	case was == image && state == "running":
		return nil
	case was == image:
		_, err := a.docker(ctx, "start", a.container())
		return err
	case was != "":
		log.Printf("replacing the helper (%s); its chats go on", was)
		if _, err := a.docker(ctx, "rm", "-f", a.container()); err != nil {
			return err
		}
	}
	args := []string{"run", "-d", "--name", a.container(), "--label", a.label(), "--restart", "unless-stopped", "--init",
		// (the chats' figures and the engines' peers are read from the VM's processes and groups)
		"--pid", "host", "--cgroupns", "host", "--oom-score-adj", "-500",
		"--log-opt", "max-size=10m", "--log-opt", "max-file=3",
		"-v", "/var/run/docker.sock:/var/run/docker.sock"}
	run := []string{image, "machine", "helper", "-link", linkSocket, "-image", image, "-label", a.label()}
	for _, v := range volumes {
		name := a.Name + "-" + v.suffix
		if _, err := a.docker(ctx, append(append([]string{"volume", "create", "--label", a.label()}, v.opts...), name)...); err != nil {
			return err
		}
		at, err := a.docker(ctx, "volume", "inspect", "--format", "{{.Mountpoint}}", name)
		if err != nil {
			return err
		}
		args, run = append(args, "-v", name+":"+at), append(run, v.flag, name+":"+at)
	}
	if _, err := a.docker(ctx, append(args, run...)...); err != nil {
		return err
	}
	log.Printf("started the helper (%s)", image)
	a.removeOldImages(ctx, image)
	return nil
}

// helperImage is the image of the helper whose swbctl is program: named by what it is built from,
// so it is built once, and another build's is another.
func (a *Agent) helperImage(ctx context.Context, program string) (string, error) {
	dir, err := os.MkdirTemp("", "sb-helper-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	h := sha256.New()
	def, err := fs.Sub(images.VM, "vm")
	if err != nil {
		return "", err
	}
	if err := os.CopyFS(dir, def); err != nil {
		return "", err
	}
	in, err := os.Open(program)
	if err != nil {
		return "", err
	}
	defer in.Close()
	out, err := os.OpenFile(filepath.Join(dir, "swbctl"), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o755)
	if err != nil {
		return "", err
	}
	_, err = io.Copy(io.MultiWriter(out, h), in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	dockerfile, err := fs.ReadFile(def, "Dockerfile")
	if err != nil {
		return "", err
	}
	h.Write(dockerfile)
	image := a.Name + "-helper:" + hex.EncodeToString(h.Sum(nil))[:16]
	if _, err := a.docker(ctx, "image", "inspect", "--format", "{{.Id}}", image); err == nil {
		return image, nil
	}
	log.Printf("building the helper's image %s", image)
	if _, err := a.docker(ctx, "build", "-q", "--target", "sbvm-helper", "--label", a.label(), "-t", image, dir); err != nil {
		return "", fmt.Errorf("the helper's image: %w", err)
	}
	return image, nil
}

// removeOldImages removes the earlier builds' helper images.
func (a *Agent) removeOldImages(ctx context.Context, keep string) {
	out, err := a.docker(ctx, "images", a.Name+"-helper", "--format", "{{.Repository}}:{{.Tag}}")
	if err != nil {
		log.Print(err)
		return
	}
	for _, ref := range strings.Fields(out) {
		if ref != keep {
			_, _ = a.docker(ctx, "rmi", ref) // (an engine that still runs on it keeps it; the next start tries again)
		}
	}
}

// clearHelper has the helper remove the chats' containers and images. (Its agent is idle: nothing
// links to it.)
func (a *Agent) clearHelper(ctx context.Context) error {
	is, err := a.docker(ctx, "ps", "-aq", "--filter", "name=^/"+a.container()+"$")
	if err != nil || is == "" {
		return err
	}
	at, err := a.docker(ctx, "volume", "inspect", "--format", "{{.Mountpoint}}", a.Name+"-data")
	if err != nil {
		return err
	}
	if _, err := a.docker(ctx, "start", a.container()); err != nil {
		return err
	}
	_, err = a.docker(ctx, "exec", a.container(), "swbctl", "machine", "clear", at)
	return err
}

// RemoveHelper removes the helper, every container it made for its chats, its volumes and its
// images.
func (a *Agent) RemoveHelper(ctx context.Context) error {
	for _, k := range []struct{ list, rm []string }{
		{[]string{"ps", "-aq", "--filter", "label=" + a.label()}, []string{"rm", "-f", "-v"}},
		{[]string{"volume", "ls", "-q", "--filter", "label=" + a.label()}, []string{"volume", "rm"}},
		{[]string{"images", "-q", "--filter", "label=" + a.label()}, []string{"rmi", "-f"}},
	} {
		out, err := a.docker(ctx, k.list...)
		if err != nil {
			return err
		}
		if ids := strings.Fields(out); len(ids) > 0 {
			if _, err := a.docker(ctx, append(k.rm, ids...)...); err != nil {
				return err
			}
		}
	}
	return nil
}
