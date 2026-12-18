// Package images embeds the base image's build context, the guest image's of Docker for
// agents (internal/chatvm) and the root folder's of agents' browser (internal/chatweb), apart:
// a change of the guest's or the browser's doesn't change the base image's files or this
// build's version (core.Version).
package images

import "embed"

//go:embed base
var Files embed.FS

//go:embed vm
var VM embed.FS

//go:embed browser
var Browser embed.FS
