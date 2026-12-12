// Package images embeds the base image's build context, and the guest image's of Docker for
// agents (internal/chatvm), apart: a change of the guest's doesn't change the base image's
// files or this build's version (core.Version).
package images

import "embed"

//go:embed base
var Files embed.FS

//go:embed vm
var VM embed.FS
