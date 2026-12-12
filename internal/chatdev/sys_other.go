//go:build !linux

package chatdev

import "io/fs"

// allocated is the space a file takes on disk (its size where blocks can't be read).
func allocated(fi fs.FileInfo) int64 { return fi.Size() }

func statGid(fs.FileInfo) int { return -1 }
