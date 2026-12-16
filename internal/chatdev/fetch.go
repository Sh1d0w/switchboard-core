package chatdev

import (
	"context"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// Downloads: over HTTPS from Google's repository (dl.google.com), through internal/sidecar's
// Fetch (resumed, checked by size and SHA-256 before anything is unpacked).

// ErrChecksum: a downloaded archive isn't the pinned one.
var ErrChecksum = sidecar.ErrChecksum

// allowedHost: pinned URLs only ever point at Google's repository (tests add theirs).
var allowedHost = func(u string) bool { return strings.HasPrefix(u, "https://dl.google.com/android/repository/") }

// fetch downloads a pinned archive to path (resuming path+".part"), reporting bytes done.
func fetch(ctx context.Context, a Archive, path string, progress func(done, total int64)) error {
	return sidecar.Fetch(ctx, sidecar.Download{URL: a.URL, Size: a.Size, SHA256: a.SHA256}, path, allowedHost, progress)
}

// unpack unzips zp into dest (made through dest+".tmp", renamed into place).
func unpack(zp, dest string) error { return sidecar.Unpack(zp, dest) }
