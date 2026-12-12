package core

// Package caches shared by a project's chats. Every agent started with empty caches and
// downloaded its project's dependencies again: "go: downloading" in 36 calls across 31 chats
// of the live server, 11 of them past the shell tool's timeout. A project now has one cache
// directory, mounted in each of its chats (not coordinators, which have no shell) at
// /sb/cache, and the package managers are pointed into it by their own environment variables:
// only those whose caches are safe for several processes at once (Go's module and build
// caches lock their files; npm's cache is content-addressed; pip and uv write atomically, uv
// locks; Composer and Bundler keep downloaded archives). The project's own environment
// variables override these (they come later in the env file).
//
// Not shared: pnpm's store (its variable, npm_config_store_dir, makes npm warn on every run);
// Yarn classic, Maven and Cargo (their caches aren't known to be safe across containers at
// once; Cargo's home also holds its config and binaries); and Gradle. Gradle can't share a live
// cache between containers (its lock hand-over pings the lock's owner over localhost, which
// another container's network can't reach), and its read-only cache has to be a consistent
// copy of a whole cache taken while no build writes it: merging chats' downloads into one
// would freeze its index files at their first version, or copy one mid-write. Each chat keeps
// its own Gradle home, as before.
//
// What one chat puts there, the project's other chats use, including chats with more rights
// (access-decisions.md, "A project's chats share package caches"). Each project has its own; a
// project's deletion removes it, ClearProjectCache empties it, and the hourly sweep empties one
// past cacheLimit (sweepCaches).

import (
	"context"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const cacheMount = "/sb/cache"

// cacheLimit: a project's cache past this is emptied by the hourly sweep (a variable for tests).
var cacheLimit int64 = 20 << 30

// cacheEnv points the package managers at the project's cache.
func cacheEnv() []string {
	return []string{
		"GOMODCACHE=" + cacheMount + "/go/mod",
		"GOCACHE=" + cacheMount + "/go/build",
		"npm_config_cache=" + cacheMount + "/npm",
		"PIP_CACHE_DIR=" + cacheMount + "/pip",
		"UV_CACHE_DIR=" + cacheMount + "/uv",
		"COMPOSER_CACHE_DIR=" + cacheMount + "/composer",
		"BUNDLE_USER_CACHE=" + cacheMount + "/bundler",
	}
}

// cacheDirs makes a project's cache directory (as this user: Docker would make a missing one
// as root).
func cacheDirs(paths ChatPaths) error {
	if paths.Cache == "" {
		return nil
	}
	if err := os.MkdirAll(paths.Cache, 0o700); err != nil {
		return fmt.Errorf("the project's cache: %v", err)
	}
	if err := chatOwns(paths.owner(), paths.Cache); err != nil { // (chats write it; what's in it was handed over with the project's files: ClaimProject)
		return fmt.Errorf("the project's cache: %v", err)
	}
	return nil
}

// cacheArgs mounts it read-write.
func cacheArgs(paths ChatPaths) []string {
	if paths.Cache == "" {
		return nil
	}
	return []string{"-v", paths.Cache + ":" + cacheMount}
}

var clearingMu sync.Map // project id → *sync.Mutex

// emptyCache removes what's in a cache directory and keeps the directory: running chats have
// it mounted, and one removed would leave them a deleted directory to write in. What this user
// can't remove (Go's module cache is read-only) goes in a root container that mounts the
// directory itself, never an entry of it: running chats name its entries, and one swapped for
// a link between the two would have Docker mount what the link points to.
func emptyCache(dir, image string) error {
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var first error
	for _, en := range entries {
		if err := os.RemoveAll(filepath.Join(dir, en.Name())); err != nil && first == nil {
			first = err
		}
	}
	if first == nil || image == "" {
		return first
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if _, derr := docker(ctx, "run", "--rm", "--pull=never", "--network", "none", "--user", "0:0",
		"--cap-drop", "ALL", "--cap-add", "DAC_OVERRIDE", "--security-opt", "no-new-privileges",
		"--label", "switchboard=1", "-v", dir+":/x", image, "sh", "-c", "rm -rf /x/* /x/.[!.]* /x/..?*"); derr != nil {
		return first
	}
	if rest, err := os.ReadDir(dir); err != nil || len(rest) > 0 {
		return first
	}
	return nil
}

// ClearProjectCache empties a project's package caches on this server (a machine's go with the
// project). Running chats download again.
func (e *Engine) ClearProjectCache(projectID string) error {
	if _, err := e.st.Project(projectID); err != nil {
		return err
	}
	mu, _ := clearingMu.LoadOrStore(projectID, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	defer mu.(*sync.Mutex).Unlock()
	return emptyCache(filepath.Join(e.projectDir(projectID), "cache"), e.images.BaseTag())
}

// cacheSize is how much a cache directory holds (links not followed).
func cacheSize(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

// sweepCaches empties, once an hour, a project's cache that grew past cacheLimit (nothing
// else trims npm's, pip's, Composer's or Go's module cache).
func (e *Engine) sweepCaches() {
	projects, err := e.st.Projects()
	if err != nil {
		return
	}
	for _, p := range projects {
		dir := filepath.Join(e.projectDir(p.ID), "cache")
		if size := cacheSize(dir); size > cacheLimit {
			if err := e.ClearProjectCache(p.ID); err != nil {
				log.Printf("project %s cache (%d MB): %v", p.ID, size>>20, err)
				continue
			}
			log.Printf("project %s cache emptied: %d MB, past the %d GB limit", p.ID, size>>20, cacheLimit>>30)
		}
	}
}
