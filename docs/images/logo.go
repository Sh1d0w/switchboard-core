// Package images embeds the PNG of Switchboard's logo (logo.png, rendered from logo.svg by
// scripts/logo-png.sh), which the GitHub App setup pages offer as the app's logo.
package images

import _ "embed"

// LogoPNG is logo.png: 512x512.
//
//go:embed logo.png
var LogoPNG []byte
