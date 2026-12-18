// Package site embeds the user guide (this directory's pages, without the reference and the
// contributors' pages), which Operator's docs tool reads: what it says about Switchboard comes
// from the same pages the user reads.
package site

import "embed"

// Guide is the user guide's pages, by their path here (concepts/operator.md).
//
//go:embed index.md faq.md glossary.md troubleshooting.md getting-started/*.md concepts/*.md how-to/*.md
var Guide embed.FS
