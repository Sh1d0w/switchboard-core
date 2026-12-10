// Package runner embeds the in-container runner (TypeScript, run by Node's type stripping),
// so every machine gets the same runner as the control plane.
package runner

import "embed"

//go:embed *.ts opencode-plugin motion/*.ts motion/*.js video/*.ts graphic/*.ts graphic/*.js graphic/*.css bin
var Files embed.FS
