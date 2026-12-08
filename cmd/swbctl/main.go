// swbctl is Switchboard in one binary: the server (swbctl serve), a machine of its pool
// (swbctl machine serve), the server's own maintenance (restore, backup-reset, network check)
// and the client for all of it (chats, projects, providers, machines…). `swbctl help` lists
// every command; internal/cli has them.
package main

import (
	"os"

	"github.com/Sh1d0w/switchboard-core/internal/cli"
)

func main() {
	os.Exit(cli.Main(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
