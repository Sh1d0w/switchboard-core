//go:build !linux

package chatdev

import (
	"context"
	"net"
	"os"
	"path/filepath"
)

// (devices run on Linux only: these keep the package building elsewhere)

func dialBeneath(ctx context.Context, root string, uid int, rel ...string) (net.Conn, error) {
	return dialUnix(ctx, filepath.Join(append([]string{root}, rel...)...))
}

func openFileBeneath(root string, rel ...string) (*os.File, error) {
	return openNoFollow(filepath.Join(append([]string{root}, rel...)...))
}

func removeBeneath(root string, name string, dir ...string) error {
	return os.Remove(filepath.Join(append(append([]string{root}, dir...), name)...))
}
