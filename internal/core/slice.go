package core

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/hostlimit"
)

// cgroupFormat is `docker info`'s part that says how Docker groups its containers.
const cgroupFormat = "{{.CgroupDriver}}\t{{.CgroupVersion}}"

// sliceFor is the slice containers join on a Docker with that cgroup driver and version: only
// systemd's driver takes one by name (another refuses the container, or makes a plain group
// without a ceiling).
func sliceFor(driver, version string) string {
	if driver == "systemd" && version == "2" {
		return hostlimit.Slice
	}
	return ""
}

var chatSliceCache struct {
	sync.Mutex
	slice  string
	at     time.Time
	failed time.Time // when Docker last didn't answer
}

// ChatSlice is the slice this computer's chat containers and image builds join ("": Docker
// keeps its own place for them), asked again when Docker changed.
func ChatSlice(ctx context.Context) string {
	c := &chatSliceCache
	c.Lock()
	defer c.Unlock()
	if !c.at.IsZero() && !dockerChangedSince(c.at) {
		return c.slice
	}
	// (starts that waited here for a Docker that is down don't each wait for it again)
	if time.Since(c.failed) < 5*time.Second && !dockerChangedSince(c.failed) {
		return c.slice
	}
	at := time.Now()
	dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := docker(dctx, "info", "--format", cgroupFormat)
	if err != nil {
		if ctx.Err() == nil { // (not this caller giving up)
			c.failed = time.Now()
		}
		return c.slice
	}
	driver, version, _ := strings.Cut(strings.TrimSpace(out), "\t")
	c.slice, c.at = sliceFor(driver, version), at
	return c.slice
}

func sliceArgs(ctx context.Context) []string {
	if s := ChatSlice(ctx); s != "" {
		return []string{"--cgroup-parent", s}
	}
	return nil
}
