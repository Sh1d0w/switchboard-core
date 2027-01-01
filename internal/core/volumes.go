package core

import (
	"context"
	"encoding/csv"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
)

// Where the machine agent runs in a container (a Mac's helper), what chats mount is in Docker
// volumes the agent has at the paths Docker keeps them at, so a path here is Docker's path too and
// containers mount folders by path, as anywhere. A Docker app whose daemon refuses those paths
// gets the same folders by volume and subpath instead: bindArgs, for every docker command.

// subpathVolumes are the volumes to mount by subpath: path here -> name (nil: by path).
var subpathVolumes atomic.Pointer[map[string]string]

// UseVolumes says which volumes this process's data is in (path here -> name), and tries, with
// image, whether containers can mount their folders by path.
func UseVolumes(ctx context.Context, volumes map[string]string, image string) error {
	for _, m := range []*map[string]string{nil, &volumes} {
		subpathVolumes.Store(m)
		var failed error
		for at := range volumes {
			if failed = mountsHere(ctx, at, image); failed != nil {
				break
			}
		}
		if failed == nil {
			return nil
		}
		if m != nil {
			return fmt.Errorf("this Docker's containers can't mount folders of its volumes: %w", failed)
		}
	}
	return nil
}

// mountsHere: a container that mounts a folder of at sees that very folder.
func mountsHere(ctx context.Context, at, image string) error {
	dir, err := os.MkdirTemp(at, ".mount-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	want, err := mountWant(dir, "/m")
	if err != nil {
		return err
	}
	out, err := docker(ctx, "run", "--rm", "--network", "none", "-v", dir+":/m:ro", "--entrypoint", "stat", image, "-c", "%d:%i", "/m")
	if err != nil {
		return err
	}
	if out != want.seen() {
		return fmt.Errorf("%s is another folder in a container", at)
	}
	return nil
}

// bindArgs is args with each `-v path:…` of a volume to mount by subpath as that mount. (Only -v:
// a `--mount type=bind` of such a path stays one. A -v path:/target after the image is taken for
// Docker's too: no caller passes one.)
func bindArgs(args []string) ([]string, error) {
	m := subpathVolumes.Load()
	if m == nil {
		return args, nil
	}
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		if args[i] == "-v" && i+1 < len(args) {
			mount, err := subpathMount(*m, args[i+1])
			if err != nil {
				return nil, err
			}
			if mount != "" {
				out = append(out, "--mount", mount)
				i++
				continue
			}
		}
		out = append(out, args[i])
	}
	return out, nil
}

// subpathMount is bind as a --mount ("": it isn't a folder of one of the volumes).
func subpathMount(volumes map[string]string, bind string) (string, error) {
	src, dst, _ := strings.Cut(bind, ":")
	dst, mode, _ := strings.Cut(dst, ":")
	if !strings.HasPrefix(dst, "/") { // (a container's own -v)
		return "", nil
	}
	for at, name := range volumes {
		rel, err := filepath.Rel(at, src)
		if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
			continue
		}
		fields := []string{"type=volume", "src=" + name, "dst=" + dst}
		if rel != "." {
			fields = append(fields, "volume-subpath="+rel)
		}
		switch mode {
		case "", "rw":
		case "ro":
			fields = append(fields, "readonly")
		default:
			return "", fmt.Errorf("the mount %s: no such mode by subpath", bind)
		}
		var b strings.Builder
		w := csv.NewWriter(&b) // (as Docker reads it: a path may have a comma)
		if err := w.Write(fields); err != nil {
			return "", err
		}
		w.Flush()
		return strings.TrimSuffix(b.String(), "\n"), nil
	}
	return "", nil
}
