// Package images embeds the base image's build context.
package images

import "embed"

//go:embed base
var Files embed.FS
