package core

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Docker follows links in a bind mount's source on the host when it mounts it, and records
// the path as given (docker inspect shows the link, not where it led). The sources a chat's
// container mounts read-write from places an agent writes, or wrote, are directories the host
// made just before (the home's config parents; the repositories' mirrors), and no container
// can change their directory entries at that point (the chat's own container is removed
// first; no container mounts the mirrors' parent read-write). As a check on that, the host
// notes each one's device and inode before docker run, without following links, and the
// container must show the same at the mount point right after; otherwise it's removed.

// MountWant is a container path and the directory (device, inode) the host prepared for it.
type MountWant struct {
	Path     string
	Dev, Ino uint64
}

// mountWant is the directory host, as a container must see it at at.
func mountWant(host, at string) (MountWant, error) {
	fi, err := os.Lstat(host)
	if err != nil {
		return MountWant{}, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.IsDir() || !ok { // (a link Lstat sees as itself: never followed)
		return MountWant{}, fmt.Errorf("%s isn't a directory", host)
	}
	return MountWant{Path: at, Dev: uint64(st.Dev), Ino: st.Ino}, nil
}

// seen is w as `stat -c %d:%i` in the container says it.
func (w MountWant) seen() string { return fmt.Sprintf("%d:%d", dockerDev(w.Dev), w.Ino) }

// ChatMountWants lists the directories a chat's container must see at its read-write
// mounts of agent-written places.
func ChatMountWants(spec *ChatSpec, paths ChatPaths) ([]MountWant, error) {
	var want []MountWant
	add := func(host, at string) error {
		w, err := mountWant(host, at)
		if err == nil {
			want = append(want, w)
		}
		return err
	}
	for _, d := range homeParents {
		if err := add(filepath.Join(paths.Home, d), "/home/sb/"+d); err != nil {
			return nil, fmt.Errorf("the chat's ~/%s: %v", d, err)
		}
	}
	if paths.Browser != "" { // (the browser's downloads and uploads: its manager's folder, written by the agent and the browser)
		if err := add(paths.Browser, "/sb/browser"); err != nil {
			return nil, fmt.Errorf("the browser's files: %v", err)
		}
	}
	if !spec.Lean && paths.Cache != "" { // (the project's package caches: caches.go)
		if err := add(paths.Cache, cacheMount); err != nil {
			return nil, fmt.Errorf("the project's cache: %v", err)
		}
	}
	if !spec.Lean {
		for _, r := range spec.Repos {
			if err := add(filepath.Join(paths.Repos, r+".git"), "/sb/repos/"+r+".git"); err != nil {
				return nil, fmt.Errorf("the shared copy of %s: %v", r, err)
			}
		}
	}
	return want, nil
}

// VerifyChatMounts checks a just-started chat container's mounts against want; on a
// mismatch (or when it can't tell) the container is removed and the start fails.
func VerifyChatMounts(ctx context.Context, container string, want []MountWant) error {
	if len(want) == 0 {
		return nil
	}
	args := []string{"exec", container, "stat", "-c", "%d:%i", "--"}
	for _, w := range want {
		args = append(args, w.Path)
	}
	out, err := docker(ctx, args...)
	got := strings.Fields(out)
	if err == nil && len(got) != len(want) {
		err = fmt.Errorf("unexpected answer %q", out)
	}
	if err != nil {
		err = fmt.Errorf("couldn't check the chat's mounts: %v", err)
	} else {
		for i, w := range want {
			if got[i] != w.seen() {
				err = fmt.Errorf("%s in the chat's container isn't the directory Switchboard prepared (something put a link in its place, and Docker followed it): the chat was stopped", w.Path)
				break
			}
		}
	}
	if err != nil {
		rctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_, _ = docker(rctx, "rm", "-f", container)
	}
	return err
}
