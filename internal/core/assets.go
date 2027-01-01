package core

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/images"
	"github.com/Sh1d0w/switchboard-core/runner"
)

// The runner and the base image's build context are compiled into the binary and written
// out at start, so a machine needs nothing but the binary.

// ProtocolVersion changes when the control plane and machines stop understanding each other.
// 2: images come from the control plane's registry; 3: consult agents (consult_config);
// 4: machines build their projects' images (the "build" command, a start's image mark and
// answer; only the base image comes from the registry); 5: agents' browser (the "browser"
// command, the browser kind of "resource" and "screen", a start's browser options, the
// browser's capability, resources and refusals in reports); 6: machine token rotation (a
// token's 90 days, then a 30-day rotate-only grace; hello says rotate_required, and
// POST /machine/v1/token/rotate gives the machine its new token); 7: Claude Code for a
// Claude subscription (a start's claude and claude_model, its answer's image_id); 8: the
// "device" command's or_api, or_profile and keep (a start that names no version or shape,
// and a consult's); 9: Macs as machines (hello's os says which swbctl one takes, and its
// reports what it can never run)
const ProtocolVersion = 9

// Version identifies this build's runner, base image and protocol: a machine and its control
// plane must match. RunnerVersion identifies this build's runner alone. Chat containers are
// labelled with the one they were started with (switchboard.runner): one adopted after an
// upgrade that runs an older runner is restarted when its chat is next given work (ctl.go).
// (Both from one read of the embedded files.)
var Version, RunnerVersion = assetsVersions()

func assetsVersions() (version, runnerVersion string) {
	all, runnerOnly := sha256.New(), sha256.New()
	all.Write([]byte{ProtocolVersion})
	hashFiles(io.MultiWriter(all, runnerOnly), runner.Files)
	hashFiles(all, images.Files)
	return hex.EncodeToString(all.Sum(nil))[:12], hex.EncodeToString(runnerOnly.Sum(nil))[:12]
}

// hashFiles writes every file's name and bytes, in name order.
func hashFiles(h io.Writer, f fs.FS) {
	var names []string
	_ = fs.WalkDir(f, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			names = append(names, p)
		}
		return nil
	})
	sort.Strings(names)
	for _, n := range names {
		b, _ := fs.ReadFile(f, n)
		_, _ = h.Write([]byte(n + "\x00"))
		_, _ = h.Write(b)
	}
}

// WriteAssets makes sure this version's runner and images/ are under dir/<Version> and
// returns their paths. A version's directory is written once and never changed, since
// running containers mount the runner; other versions go once a week old.
func WriteAssets(dir string) (runnerDir, imagesDir string, err error) {
	final := filepath.Join(dir, Version)
	runnerDir, imagesDir = filepath.Join(final, "runner"), filepath.Join(final, "images")
	if _, err := os.Stat(filepath.Join(final, ".complete")); err == nil {
		pruneAssets(dir)
		return runnerDir, imagesDir, nil
	}
	defer pruneAssets(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", err
	}
	tmp, err := os.MkdirTemp(dir, ".new-")
	if err != nil {
		return "", "", err
	}
	defer os.RemoveAll(tmp)
	for _, x := range []struct {
		src fs.FS
		dst string
	}{{runner.Files, filepath.Join(tmp, "runner")}, {images.Files, filepath.Join(tmp, "images")}} {
		err := fs.WalkDir(x.src, ".", func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			out := filepath.Join(x.dst, p)
			if d.IsDir() {
				return os.MkdirAll(out, 0o755)
			}
			b, err := fs.ReadFile(x.src, p)
			if err != nil {
				return err
			}
			mode := fs.FileMode(0o644)
			if strings.HasPrefix(p, "bin/") { // the runner's commands (bin/git: runner/guests.ts agentPath)
				mode = 0o755
			}
			return os.WriteFile(out, b, mode)
		})
		if err != nil {
			return "", "", err
		}
	}
	if err := os.WriteFile(filepath.Join(tmp, ".complete"), nil, 0o644); err != nil {
		return "", "", err
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		return "", "", err
	}
	_ = os.RemoveAll(final) // an incomplete earlier attempt
	if err := os.Rename(tmp, final); err != nil {
		return "", "", err
	}
	return runnerDir, imagesDir, nil
}

// pruneAssets removes versions replaced over a week ago (they may still serve containers
// started before: a version's week starts when another one takes over), and unfinished
// writes.
func pruneAssets(dir string) {
	_ = os.Remove(filepath.Join(dir, Version, ".superseded")) // in use again
	entries, _ := os.ReadDir(dir)
	for _, d := range entries {
		path := filepath.Join(dir, d.Name())
		marker := filepath.Join(path, ".superseded")
		if d.IsDir() && d.Name() != Version && !strings.HasPrefix(d.Name(), ".") && !exists(marker) {
			_ = os.WriteFile(marker, nil, 0o644)
			continue
		}
		if strings.HasPrefix(d.Name(), ".new-") {
			if fi, err := d.Info(); err == nil && time.Since(fi.ModTime()) > 24*time.Hour {
				_ = os.RemoveAll(path)
			}
			continue
		}
		if fi, err := os.Stat(filepath.Join(path, ".superseded")); err == nil && d.Name() != Version && time.Since(fi.ModTime()) > 7*24*time.Hour {
			_ = os.RemoveAll(path)
		}
	}
}
