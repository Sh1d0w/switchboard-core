// Package cli is swbctl: every command, from one registry. The usage text is generated from
// the registry, so a command can't be missing from it. Client commands (one file per noun)
// talk to a server's API at SB_ADDR (client.go); the serving and on-this-computer verbs
// (serve, machine serve|check|uninstall, restore, backup-reset, network check) are
// internal/daemon's.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/daemon"
	"github.com/Sh1d0w/switchboard-core/internal/machine"
	"github.com/Sh1d0w/switchboard-core/internal/ui"
)

// cmdOut is where the API commands write (Main sets it to its env's Stdout, as it sets their
// stderr writers, hintOut and secretOut, to its Stderr: swbctl writes where it was told). New
// commands write to env.Stdout and env.Stderr directly.
var cmdOut io.Writer = os.Stdout

// Env is what a command runs with.
type Env struct {
	Stdin          *os.File
	Stdout, Stderr *os.File
	Getenv         func(string) string
}

// Command is one top-level command. Usage is its lines in `swbctl help` (each line starts
// with "swbctl "; continuation lines with spaces); empty hides it (an alias).
type Command struct {
	Name, Group, Usage string
	Run                func(ctx context.Context, env *Env, args []string) error
}

// ExitError ends swbctl with Code (Err, when set, is printed first).
type ExitError struct {
	Code int
	Err  error
}

func (e *ExitError) Error() string {
	if e.Err == nil {
		return fmt.Sprintf("exit %d", e.Code)
	}
	return e.Err.Error()
}

func (e *ExitError) Unwrap() error { return e.Err }

// usageError is a command line a command can't take: exit 2.
type usageError struct{ msg string }

func (e *usageError) Error() string { return e.msg }

func usagef(format string, a ...any) error { return &usageError{fmt.Sprintf(format, a...)} }

// Exit codes, one table for all commands (internal/ui's; docs/site/reference/swbctl.md).
const (
	ExitOK          = ui.ExitOK
	ExitFailed      = ui.ExitFailed
	ExitUsage       = ui.ExitUsage       // usage, or a missing answer
	ExitRemoved     = ui.ExitRemoved     // machine serve: removed from the pool (the service doesn't restart on it)
	ExitNeedsSudo   = ui.ExitNeedsSudo   // setup: needs sudo and none was given
	ExitInterrupted = ui.ExitInterrupted // Ctrl+C, SIGTERM
)

// groups, in the order `swbctl help` shows them
var groups = []string{
	"Chats and agents",
	"Projects",
	"Models and providers",
	"Memory, skills and artifacts",
	"Automations",
	"Connected tools",
	"Setting up",
	"Machines",
	"The server (on its own computer)",
	"Releases and updates",
	"swbctl",
}

// commands is the registry. Each noun's file holds its code; this is only the table. (Set in
// init: help's entry reads it.)
var commands []Command

func init() {
	commands = []Command{
		{"chat", "Chats and agents", `swbctl chat new <project-id> [--coordinator] [--model ID] [--title T] [--wait] [--allow push,pr] [message]`, plain(chatCmd)},
		{"send", "Chats and agents", `swbctl send <chat-id> <message> [--wait] [--allow push,pr] [--mention MODEL-ID]...
                                                     --wait: follow until it and its agents finish
                                                     (chat new: only with a message)
                                                     --allow: your message permits pushing (push),
                                                     opening a PR (pr), or both (push,pr)
                                                     --mention: @mention that model (repeatable): the
                                                     coordinator runs the work on it, any other chat
                                                     asks it as a consult agent; the server adds the @token`, plain(sendCmd)},
		{"chats", "Chats and agents", `swbctl chats <project-id>                           tree of chats and agents`, plain(chatsCmd)},
		{"log", "Chats and agents", `swbctl log <chat-id>                                transcript`, plain(logCmd)},
		{"audit", "Chats and agents", `swbctl audit <chat-id> [--network] [--failed] [--find TEXT] [--json]
                                                     the commands its agent ran; --network: the hosts
                                                     it reached; --json: JSON Lines`, plain(auditCmd)},
		{"mail", "Chats and agents", `swbctl mail <chat-id> [<mail-id>] [--limit N] [--offset N]
                                                     stored messages and reports of a chat (ids, kinds,
                                                     sizes; default 50 newest, at most 200); with
                                                     <mail-id>: print one whole — a long message stays
                                                     stored after its sender ends or is archived`, plain(mailCmd)},
		{"watch", "Chats and agents", `swbctl watch <project-id>                           live activity of the whole project`, plain(watchCmd)},
		{"stop", "Chats and agents", `swbctl stop <chat-id> [--tree]`, plain(stopCmd)},
		{"end-consult", "Chats and agents", `swbctl end-consult <chat-id>                        end a consult agent: everything of it freed, its
                                                       chat kept read only`, plain(endConsultCmd)},
		{"compact", "Chats and agents", `swbctl compact <chat-id>                            summarise the chat's context now (after its turn)`, named("compact", compactCmd)},
		{"clear", "Chats and agents", `swbctl clear <chat-id>                              clear the chat's context: its agent's next turn
                                                       starts afresh (the transcript stays)`, named("clear", compactCmd)},
		{"rm", "Chats and agents", `swbctl rm <chat-id>                                 delete a chat and its agents, with all they made`, plain(rmCmd)},
		{"model", "Chats and agents", `swbctl model <chat-id> <model-id>                   switch a chat to another model`, plain(modelCmd)},
		{"effort", "Chats and agents", `swbctl effort <chat-id> <level|default>             a chat's reasoning effort (low, medium, high,
                                                       xhigh, max… as its model takes; default: none)`, plain(effortCmd)},
		{"inbox", "Chats and agents", `swbctl inbox                                        what waits for you, across all projects
swbctl answer <inbox-id> <text>
swbctl approve <inbox-id> [--always] | deny <inbox-id>
                                                     --always: a connected tool's call, and allow that tool from now on`, plain(inboxCmd)},
		{"answer", "Chats and agents", "", plain(answerCmd)},
		{"approve", "Chats and agents", "", named("approve", approveCmd)},
		{"deny", "Chats and agents", "", named("deny", approveCmd)},
		{"project", "Projects", `swbctl project create <name> [project flags]
swbctl project set <id> [project flags]             change only the settings you name
      project flags: [--repo [name=]url[#branch]]... [--model ID] [--bootstrap-file F] [--start-hook-file F]
                     [--env K=V]... [--network open|restricted|none] [--allow host,*.host,@npm]
                     [--machine-label L]... [--fallback-model ID] [--agent-model ID|""] [--agent-effort LEVEL|""]
                     [--stage SLOT=MODEL[:EFFORT]|SLOT=none]... [--advisor ID|off]
                     (--fallback-model: switch to it when the provider keeps rate limiting;
                      --agent-model: the model agents start on unless one is named; "" the
                      model of the chat that starts them; --agent-effort: that model's reasoning effort;
                      --stage: a stage agent, SLOT planner, advisor, tester or reviewer: its model and
                      reasoning effort (none set unless you do); --advisor: the advisor's model alone)
swbctl project list | show <id>
swbctl project secret <id> <NAME> [--value-stdin] [--scope chat|start|build]
                                                       the value: asked for without echo on a terminal,
                                                       or all of stdin with --value-stdin
swbctl project registry-login <id> <host> --username U [--password-stdin]
                                                       the project's login for a registry (gcr.io, ghcr.io,
                                                       docker.io…): the image cache pulls its private images
                                                       with it, for this project's chats. Use a pull-only
                                                       token or account. The password: asked for without echo
                                                       on a terminal, or all of stdin with --password-stdin
                                                       (a key file: --username _json_key)
swbctl project registry-login <id> [rm <host>]       list the project's registry logins, or remove one
swbctl project build <id> [--force]
swbctl project resync <id> [<repository>]           check the server's shared copy of a repository (or of all) thoroughly and repair it
swbctl project cache-clear <id>                     empty the project's shared package caches on this server (Go, npm, pip…)
swbctl project rm <id>                              delete a project with everything in it
swbctl project mcp list|on|off|attach|detach|policy|calls <project> …   a project's connected tools`, plain(projectCmd)},

		{"provider", "Models and providers", `swbctl provider add <name> <base-url> [--key-stdin]   add an OpenAI-compatible endpoint
swbctl provider add <name> --kind anthropic|openai|google|openrouter|claude-subscription [--key-stdin]   add a vendor's API
                                                       the key: asked for without echo on a terminal, or
                                                       one line on stdin with --key-stdin (--key KEY
                                                       still works, but lands in your shell history)
swbctl provider enable <id> <model>...              the OpenRouter models to offer (others stay in its catalog)
swbctl provider list | rm <id>`, plain(providerCmd)},
		{"models", "Models and providers", `swbctl models [--test <model-id>] [--resolve NAME]   list models / run the capability test / resolve a name`, plain(modelsCmd)},

		{"memory", "Memory, skills and artifacts", `swbctl memory <project-id> [path]
swbctl memory tidy <project-id> [--wait]            tidy memory now: merge duplicates, drop stale facts
swbctl memory revert <project-id> <commit>...       undo memory commits (newest first) with a new one`, plain(memoryCmd)},
		{"skills", "Memory, skills and artifacts", `swbctl skills <project-id> [name]                   list a project's skills (as /name), or show one`, plain(skillsCmd)},
		{"skill", "Memory, skills and artifacts", `swbctl skill save <project-id> <name> <file.md>     add or replace a project skill (frontmatter + text)
swbctl skill rm <project-id> <name>                 (a skill name may start with / or not)
swbctl skill import <project-id> <github-url> [--yes]  fetch a skill's folder from GitHub, show it, install it
swbctl skill file <project-id> <name> <path>        print one of a skill's files`, plain(skillCmd)},
		{"artifacts", "Memory, skills and artifacts", `swbctl artifacts <project-id> [words]               list (or search) a project's artifacts`, plain(artifactsCmd)},
		{"artifact", "Memory, skills and artifacts", `swbctl artifact <id> | artifact rm <id>...          show one, or delete some for good`, plain(artifactCmd)},

		{"automation", "Automations", `swbctl automation add <project> --name N (--cron "0 9 * * 1-5" | --once "2026-12-01 09:00") "instructions"
                     [--tz Z] [--repo R]... [--model ID] [--mode agent|chat] [--notify never|attention|always]
                     [--after archive|keep] [--allow-push] [--allow-pr] [--allow-mcp-ask] [--paused]
                                                     an agent on a timetable
swbctl automation list [project] | set <id> [--task "instructions"] [flags] | pause|resume|run|rm|runs <id>
swbctl automation preview (--cron C | --once T) [--tz Z]       next runs of a timetable`, plain(automationCmd)},
		{"automations", "Automations", "", plain(automationCmd)},
		{"schedule", "Automations", `swbctl schedule add|list|run|rm …                   (older form of automation)`, plain(scheduleCmd)},

		{"mcp", "Connected tools", `swbctl mcp list | catalog | connect <id> [--port N] | disconnect <id> | rm <id> | tools <id>
                                                     connected tools (remote MCP servers)
swbctl mcp add <name> <url> [--preset ID] [--scope global|project:<id>] [--on]
               (--oauth [--client-id ID [--client-secret-stdin]] | --key-stdin [--header H]
                [--scheme bearer|basic|raw] | --none)
                                                       (no choice on a terminal: the key is asked for
                                                       without echo; --key KEY still works, but lands
                                                       in your shell history)
swbctl mcp on <id> | off <id>                       a global server's switch for every project`, plain(mcpCmd)},

		{"setup", "Setting up", `swbctl setup                                        the wizard (on a terminal): this computer, another
                                                       over SSH, or a machine for your server
swbctl setup server <ssh-target> [--network tailscale|headscale|mesh|local] [--login-server URL]
                      [--iface IF] [--cidr CIDR] [--binary PATH]   a server on another computer, over SSH
swbctl setup server --here [--network local|tailscale|headscale|mesh]   a server on this computer
swbctl setup machine <ssh-target> [--network tailscale|none] [--server URL] [--name N | --token-stdin]
                       [--plain-ok]                    a machine for the server at SB_ADDR (or --server)
swbctl setup machine --here [--server URL] [--token-stdin] [--plain-ok]   this computer, for that server
      answers: --yes --sudo-stdin --token-stdin --sign-here --no-open   (a missing one: exit 2, naming it)
      output:  --json [--schema 1] | --plain | --no-input | --no-color   (swbctl setup -h)`, setupEntry},

		{"machine", "Machines", `the pool, through the server's API:
swbctl machine add <name> [--label L]... [--capacity N]   another computer to run chats on
swbctl machine list | drain <id> | resume <id> | rm <id> [--now]  (drain pauses it; rm drains, then uninstalls it from the machine; --now doesn't wait)
swbctl machine rotate <id>                    a machine's new token, shown once (an expired machine's way back:
                                                       put it on the machine, or re-enrol it; a healthy machine
                                                       rotates itself at its hello)
swbctl machine docker-no-vm <id> on|off            Docker for agents without a VM where it has no KVM
                                                       (weaker isolation; off by default)
swbctl machine image-cache <id> SIZE|default       how much its image cache keeps (20GB by default)
this computer, as one of a server's machines:
swbctl machine serve [-data DIR] [-run DIR]         the machine service (SB_SERVER, SB_TOKEN, SB_PLAIN_OK
                                                       from the environment; exit 3: removed from the pool)
swbctl machine check                                can this computer reach SB_SERVER as the service would
swbctl machine uninstall [-data DIR] [-run DIR]     remove what Switchboard put here as a machine
                                                       (for a machine whose server is gone)
sudo swbctl machine setup --kvm [--user U]          what Docker for agents needs here: QEMU, virtiofsd,
                                                       the vsock module, U in the kvm group
sudo swbctl machine setup --limits [--memory SIZE]  the most memory all chats here may use together
                                                       (24G, 75%; left out: what suits this computer)`, machineEntry},

		{"auth", "The server (on its own computer)", `swbctl auth claim [--secret-file F | --secret-stdin] [--name N]   claim a new server (the bootstrap secret)
swbctl auth pair --code XXXX-XXXX [--name N]                       pair with a code from the server's screen
swbctl auth code [--scope device|owner] [--caps approve] [--minutes N] [--confirm TOKEN]
                                                                                       a pairing code for a new device (Owner;
                                                                                                            an Owner-scope code: a confirmation, raised and waited for)
swbctl auth devices | revoke <device-id> [--confirm TOKEN]           the server's devices; revoke one
                                                                                       (an Owner device: a confirmation, raised and waited for)
swbctl auth confirmations | answer <id> --approve|--deny           the confirmations waiting; answer one (another Owner device)
swbctl auth confirm --purpose P --method M --path /api/v1/… [--body-file F | --body B]
                                                                                       a confirm token for a request (scripts)
swbctl auth token                                                  this computer's device token (for scripts)
on the server's computer:
swbctl auth bootstrap [--rotate] | recover                         the bootstrap secret; a new one (all devices lost)
swbctl auth enforce                                                refuse unpaired requests`, authEntry},

		{"vault", "The server (on its own computer)", `swbctl vault status                                the vault key's metadata (no key texts)
swbctl vault export --out FILE [--secret SBO-…]          the server's vault keys, to a file (0600) to keep offline
swbctl vault rotate [--secret SBO-…]                     a new key: everything re-sealed; export again after
swbctl vault forget --key ID… | --all [--secret SBO-…]   forget retired keys (their archives can't be restored any more)`, vaultEntry},

		{"serve", "The server (on its own computer)", `swbctl serve [-addr 127.0.0.1:7777] [-public-url URL]... [-listen-iface IF]... [-allow-cidr CIDR]...
               [-allow-tap] [-network KIND] [-data DIR] [-run DIR] [-repo DIR] [-idle-stop 30m]
                                                     the control plane (swbctl serve -h: every flag)`, serveEntry},
		{"restore", "The server (on its own computer)", `swbctl restore [-data DIR] [-force] [-backup NAME|latest | -file F.sbbk] [-config FILE] [-key-file FILE]
swbctl restore -list [-config FILE]
                                                     bring a server back from a backup (swbctl restore -h)`, daemonEntry(daemon.Restore)},
		{"backup-reset", "The server (on its own computer)", `swbctl backup-reset [-data DIR]                     turn backups off and forget their key (a lost key)`, daemonEntry(daemon.BackupReset)},
		{"network", "The server (on its own computer)", `swbctl network                                      how the server at SB_ADDR is reached
swbctl network check [serve's network flags]        whether serve would start with them (url=, sources= lines)`, networkEntry},
		{"docker-config", "The server (on its own computer)", `swbctl docker-config live-restore [<daemon.json>]   Docker's settings (default /etc/docker/daemon.json)
                                                       with live-restore on, on stdout, the rest kept
                                                       (how the setup turns it on)
  swbctl docker-config dns [<daemon.json>]            the same with dns set to 8.8.8.8 and 8.8.4.4
                                                       (where image builds have no DNS server they can reach)
  swbctl docker-config update [--move-docker-anyway]   as root: the setup's Docker step on this computer
                                                       (Docker CE, kept up to date, live-restore on;
                                                       --move-docker-anyway: though containers that
                                                       aren't Switchboard's run: the restart may stop them)`, dockerConfigEntry},
		{"uploads", "The server (on its own computer)", `swbctl uploads [set [--max-file SIZE] [--max-message SIZE]]
                                                     the largest file, and message, the server at SB_ADDR
                                                       takes (default 4GB and 8GB; SIZE: bytes, 500MB, 4GB)`, plain(uploadsCmd)},

		{"server", "Releases and updates", `swbctl server update [--to VERSION|latest] [--from DIR | --binary FILE] [--json]
                                                     put a signed release on the server at SB_ADDR
                                                       (default: this swbctl's version) and restart it;
                                                       --binary: a build of your own (development
                                                       servers started with -allow-unsigned-updates)`, serverEntry},
		{"self-update", "Releases and updates", `swbctl self-update [--to VERSION|latest] [--from DIR] [--restart] [--force]
                                                     replace this swbctl with a signed release (default:
                                                       the latest), keeping the old one as <file>.old;
                                                       --restart: also restart the server on this
                                                       computer that runs this file; --force: replace
                                                       it even when it can't tell whether a server or
                                                       machine runs this file`, selfUpdateEntry},
		{"install-self", "Releases and updates", `swbctl install-self <file> [--sig F]               put this swbctl at <file>, the one there kept as
                                                       <file>.old, with its release signature F beside
                                                       it (how the setup installs a server's swbctl)`, installSelfEntry},
		{"release", "Releases and updates", `swbctl release fetch [--arch A] [--version V|latest] [--from DIR] [--json]
                                                     download a signed release's swbctl into the cache
                                                       (~/.cache/switchboard/releases) and check it
swbctl release verify <manifest.json | file> [--all] [--manifest PATH]
                                                     check a release's signature and files
swbctl release verify --update-sig SWBCTL.SIG <swbctl>
                                                     check a swbctl against its swbctl.sig (as a
                                                       server keeps it)
swbctl release sign <manifest.json>                 the release job's signing step (key in SB_RELEASE_KEY)`, releaseEntry},

		{"version", "swbctl", `swbctl version [--json | --compare A B]             this build; its levels (--json); or how version A
                                                       compares with B: older, same, newer or unknown`, versionEntry},
		{"help", "swbctl", `swbctl help                                         this text (SB_ADDR: the server, default http://127.0.0.1:7777)`, helpEntry},
	}
	commands = append(commands, unitCommands...)
}

func plain(f func([]string) error) func(context.Context, *Env, []string) error {
	return func(_ context.Context, _ *Env, args []string) error { return f(args) }
}

func named(name string, f func(string, []string) error) func(context.Context, *Env, []string) error {
	return func(_ context.Context, _ *Env, args []string) error { return f(name, args) }
}

func daemonEntry(f func([]string) error) func(context.Context, *Env, []string) error {
	return func(_ context.Context, _ *Env, args []string) error { return f(args) }
}

func lookup(name string) *Command {
	for i := range commands {
		if commands[i].Name == name {
			return &commands[i]
		}
	}
	return nil
}

// Usage is `swbctl help`, generated from the registry.
func Usage() string {
	var b strings.Builder
	b.WriteString("swbctl — Switchboard from the terminal: the server, its machines and the client\n")
	for _, g := range groups {
		fmt.Fprintf(&b, "\n%s\n", g)
		for _, c := range commands {
			if c.Group != g || c.Usage == "" {
				continue
			}
			for _, line := range strings.Split(c.Usage, "\n") {
				if !strings.HasPrefix(line, " ") { // (continuation lines carry their own indent)
					line = "  " + line
				}
				b.WriteString(line + "\n")
			}
		}
	}
	b.WriteString("\nWith no command, on a terminal: the setup wizard, or a menu once a server is known.\n")
	b.WriteString("Exit codes: 0 done, 1 failed, 2 usage or a missing answer, 3 removed from the pool (machine serve),\n" +
		"10 needs sudo and none was given (setup), 130 interrupted.\n")
	return b.String()
}

func helpEntry(_ context.Context, env *Env, args []string) error {
	if _, err := noFlags("help", args); err != nil {
		return err
	}
	_, err := io.WriteString(env.Stdout, Usage())
	return err
}

// progName is the name this program was started as (tests replace it).
var progName = func() string { return filepath.Base(os.Args[0]) }

// legacyArgs maps the command lines of switchboardd, the server and machine binary from before
// the single binary, onto swbctl's. A machine set up then runs `~/.local/bin/switchboardd
// machine` from its unit; when its control plane moves to the single binary, the machine takes
// the new binary over that same file and re-execs that same command line (internal/machine/
// update.go), which would otherwise be a usage error, restarted for ever. So, for a program
// named switchboardd only:
//
//	switchboardd machine [flags]   → swbctl machine serve [flags]
//	switchboardd [flags]           → swbctl serve [flags]   (the old server's form)
//	switchboardd check-network …   → swbctl network check …
//
// Everything else (machine check|uninstall, restore, backup-reset, version) is the same.
// Kept for the migration from pre-1.0 builds.
func legacyArgs(name string, args []string) []string {
	if name != "switchboardd" {
		return args
	}
	switch {
	case len(args) == 0:
		return []string{"serve"}
	case args[0] == "version" || args[0] == "-version" || args[0] == "--version":
		return args
	case strings.HasPrefix(args[0], "-"):
		return append([]string{"serve"}, args...)
	case args[0] == "machine" && (len(args) == 1 || strings.HasPrefix(args[1], "-")):
		return append([]string{"machine", "serve"}, args[1:]...)
	case args[0] == "check-network":
		return append([]string{"network", "check"}, args[1:]...)
	}
	return args
}

// Main runs swbctl with args (os.Args[1:]) and returns its exit code.
func Main(args []string, stdin, stdout, stderr *os.File) int {
	env := &Env{Stdin: stdin, Stdout: stdout, Stderr: stderr, Getenv: os.Getenv}
	cmdOut, hintOut, secretOut, secretIn = stdout, stderr, stderr, stdin
	daemon.Stdout, daemon.Stderr = stdout, stderr
	args = legacyArgs(progName(), args)
	if len(args) == 0 && homeWanted(env) {
		return exitCode(homeEntry(context.Background(), env), stderr)
	}
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(stdout, Usage())
		return ExitOK
	}
	name := args[0]
	if name == "--version" || name == "-version" {
		name = "version"
	}
	c := lookup(name)
	if c == nil {
		fmt.Fprintf(stderr, "swbctl: unknown command %q (swbctl help lists them)\n", args[0])
		return ExitUsage
	}
	// `swbctl <command> -h`: its usage, before it can do anything. Commands with help of their
	// own (setup's, the serving verbs' list of every flag) answer it themselves.
	if len(args) > 1 && isHelpFlag(args[1]) && !ownHelp[c.Name] {
		fmt.Fprint(stdout, commandUsage(c))
		return ExitOK
	}
	// (no signal handling here: Ctrl+C ends a client command at once, as it always has; the
	// serving verbs catch SIGINT and SIGTERM themselves, to stop cleanly)
	err := c.Run(context.Background(), env, args[1:])
	if errors.Is(err, errHelp) { // -h further on: parse stopped the command before it did anything
		fmt.Fprint(stdout, commandUsage(c))
		return ExitOK
	}
	return exitCode(err, stderr)
}

// ownHelp are the commands that print their own help for -h (with every flag).
var ownHelp = map[string]bool{"setup": true, "serve": true, "restore": true, "backup-reset": true}

func isHelpFlag(a string) bool { return a == "-h" || a == "-help" || a == "--help" }

// commandUsage is a command's lines of `swbctl help`; for a hidden alias (answer, approve,
// deny, automations), the entry that names it, else the whole help.
func commandUsage(c *Command) string {
	u := c.Usage
	if u == "" {
		for _, o := range commands {
			if o.Usage != "" && (strings.Contains(o.Usage, " "+c.Name+" ") || strings.HasPrefix(c.Name, o.Name)) {
				u = o.Usage
				break
			}
		}
	}
	if u == "" {
		return Usage()
	}
	var b strings.Builder
	b.WriteString("usage:\n")
	for _, line := range strings.Split(u, "\n") {
		if !strings.HasPrefix(line, " ") {
			line = "  " + line
		}
		b.WriteString(line + "\n")
	}
	b.WriteString("(swbctl help: every command; SB_ADDR: the server, default http://127.0.0.1:7777)\n")
	return b.String()
}

// exitCode prints err (if any) and maps it to the exit-code table.
func exitCode(err error, stderr io.Writer) int {
	if err == nil {
		return ExitOK
	}
	var ee *ExitError
	if errors.As(err, &ee) {
		if ee.Err != nil {
			fmt.Fprintln(stderr, "error:", ee.Err)
		}
		return ee.Code
	}
	if errors.Is(err, flag.ErrHelp) {
		return ExitOK // (a serving verb printed its flags for -h)
	}
	if errors.Is(err, machine.ErrRemoved) {
		return ExitRemoved // (machine serve logged it)
	}
	var ue *usageError
	var due *daemon.UsageError
	if errors.As(err, &ue) || errors.As(err, &due) {
		fmt.Fprintln(stderr, err)
		return ExitUsage
	}
	fmt.Fprintln(stderr, "error:", err)
	return ExitFailed
}
