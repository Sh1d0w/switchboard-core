//go:build !linux

package sidecar

import (
	"context"
	"net"
	"os"
	"path/filepath"
)

// (sidecars run on Linux only: these keep the packages building elsewhere)

// ErrNotOurs: what's there isn't the launcher's own file.
var ErrNotOurs = os.ErrPermission

func DialBeneath(ctx context.Context, root string, uid int, rel ...string) (net.Conn, error) {
	return DialUnix(ctx, filepath.Join(append([]string{root}, rel...)...))
}

func OpenFileBeneath(root string, rel ...string) (*os.File, error) {
	return OpenNoFollow(filepath.Join(append([]string{root}, rel...)...))
}

func RemoveBeneath(root string, name string, dir ...string) error {
	return os.Remove(filepath.Join(append(append([]string{root}, dir...), name)...))
}

// SizeTooDeep is what SizeBeneath answers on Linux for a folder nested past what it enters.
const SizeTooDeep = 1 << 50

// SizeBeneath is the space the folder root/rel… takes (sizes, links not followed).
func SizeBeneath(root string, rel ...string) int64 {
	var n int64
	_ = filepath.WalkDir(filepath.Join(append([]string{root}, rel...)...), func(p string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}
