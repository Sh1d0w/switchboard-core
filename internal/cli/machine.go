package cli

import (
	"context"
	"flag"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/chatvm"
	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/daemon"
	"github.com/Sh1d0w/switchboard-core/internal/hostlimit"
)

const machineUsage = "usage: swbctl machine add <name> [--label L]... [--capacity N] | list | drain <id> | resume <id> | rotate <id> | rm <id> [--now]\n" +
	"       swbctl machine docker-no-vm <id> on|off   (Docker for agents without a VM where it has no KVM: weaker isolation)\n" +
	"       swbctl machine image-cache <id> SIZE|default   (how much its image cache keeps: 20GB by default)\n" +
	"       swbctl machine serve [-data DIR] [-run DIR] | check | uninstall [-data DIR] [-run DIR]   (this computer as one of a server's machines)\n" +
	"       swbctl machine install --server URL [--plain-ok] [--token-stdin] [--accept-isolation]   (this Mac as one, in Docker Desktop's VM)\n" +
	"       sudo swbctl machine setup --kvm [--user U] | swbctl machine setup --kvm --check   (what Docker for agents needs here)\n" +
	"       sudo swbctl machine setup --limits [--memory SIZE]   (the most memory all chats here may use together)"

// machineEntry is `swbctl machine …`: the pool through the API (add, list, drain, resume, rm),
// and this computer as a machine (serve, check, uninstall: internal/daemon). The two sets of
// verbs don't overlap, so they share the noun.
func machineEntry(_ context.Context, _ *Env, args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "serve":
			return daemon.MachineServe(args[1:])
		case "check":
			return daemon.MachineCheck(args[1:])
		case "uninstall":
			return daemon.MachineUninstall(args[1:])
		case "helper": // (this and the next two: a Mac's, in its Docker app, run by the Mac's own agent)
			return daemon.MachineHelper(args[1:])
		case "link":
			return daemon.MachineLink(args[1:])
		case "clear":
			return daemon.MachineClear(args[1:])
		case "install":
			return daemon.MachineInstall(args[1:])
		case "setup":
			return machineSetup(args[1:])
		}
	}
	return machineCmd(args)
}

func machineCmd(args []string) error {
	if err := flaglessSub("machine", &args, "list", "drain", "resume", "rotate", "docker-no-vm", "image-cache"); err != nil {
		return err
	}
	if len(args) == 0 {
		return usagef("%s", machineUsage)
	}
	switch args[0] {
	case "add":
		fs := flag.NewFlagSet("machine add", flag.ContinueOnError)
		var labels multi
		fs.Var(&labels, "label", "a label projects can ask for (repeatable)")
		capacity := fs.Int("capacity", 4, "how many chats it runs at once")
		pos, err := parse(fs, args[1:])
		if err != nil {
			return err
		}
		if err := need(pos, 1, "machine add <name>"); err != nil {
			return err
		}
		var r struct {
			Machine map[string]any `json:"machine"`
			Token   string         `json:"token"`
			Install string         `json:"install"`
		}
		if err := call("POST", "/machines", map[string]any{"name": strings.Join(pos, " "), "labels": []string(labels), "capacity": *capacity}, &r); err != nil {
			return err
		}
		fmt.Fprintf(cmdOut, "machine %v added. On it (Linux on x86-64 or arm64, or a Mac with Apple silicon and Docker Desktop), run:\n\n  %s\n\nand give it this token when asked (shown only now):\n\n  %s\n", r.Machine["id"], r.Install, r.Token)
		if strings.Contains(r.Install, "127.0.0.1") || strings.Contains(r.Install, "localhost") {
			fmt.Fprintln(cmdOut, "\nNote: that address only works on this computer. Make the server reachable on your mesh\n(swbctl setup server, or -public-url / -listen-iface: see the docs, Networks) for the right one,\nor forward the port to the machine over SSH (ssh -N -L 7777:127.0.0.1:7777 <server>).")
		}
		return nil
	case "list":
		var ms []map[string]any
		if err := call("GET", "/machines", nil, &ms); err != nil {
			return err
		}
		idW := colWidth(16, ms, func(m map[string]any) any { return m["id"] })
		nameW := colWidth(20, ms, func(m map[string]any) any { return m["name"] })
		for _, m := range ms {
			status := "offline"
			if on, _ := m["online"].(bool); on {
				status = "online"
			}
			labels := []string{}
			if ls, ok := m["labels"].([]any); ok {
				for _, l := range ls {
					labels = append(labels, fmt.Sprint(l))
				}
			}
			leads := ""
			if n, _ := m["orchestrators"].(float64); n == 1 {
				leads = " + 1 orchestrator"
			} else if n > 1 {
				leads = fmt.Sprintf(" + %v orchestrators", n)
			}
			build := ""
			if info, ok := m["info"].(map[string]any); ok && info["build"] != nil {
				build = fmt.Sprint("  build ", info["build"])
			}
			if o, ok := m["outdated"].(map[string]any); ok {
				status = "outdated"
				if self, _ := o["self_update"].(bool); self {
					build = fmt.Sprintf("  runs %v: updating itself to the server's", o["build"])
				} else {
					build = fmt.Sprintf("  runs %v on %v: update it by hand", o["build"], o["arch"])
				}
				if why, _ := o["reason"].(string); why != "" {
					build += " (" + why + ")"
				}
			}
			fmt.Fprintf(cmdOut, "%-*v %-*v %-8s %-9v %v/%v chats%s  %s%s\n", idW, m["id"], nameW, m["name"], status, m["state"], m["running"], m["capacity"], leads, strings.Join(labels, ","), build)
		}
		return nil
	case "drain", "resume":
		if err := need(args[1:], 1, "machine "+args[0]+" <id>"); err != nil {
			return err
		}
		state := map[string]string{"drain": "draining", "resume": "active"}[args[0]]
		return call("PATCH", "/machines/"+args[1], map[string]string{"state": state}, nil)
	case "docker-no-vm":
		if len(args) != 3 || args[2] != "on" && args[2] != "off" {
			return usagef("swbctl machine docker-no-vm <id> on|off")
		}
		var m struct {
			DockerNoVM *bool `json:"docker_no_vm"`
		}
		if err := call("PATCH", "/machines/"+url.PathEscape(args[1]), map[string]bool{"docker_no_vm": args[2] == "on"}, &m); err != nil {
			return err
		}
		if m.DockerNoVM == nil {
			return fmt.Errorf("this server has no Docker without a VM: update it")
		}
		if *m.DockerNoVM {
			fmt.Fprintln(cmdOut, "Docker without a VM is on for that machine: where it has no KVM, each chat's Docker runs as a rootless engine of its own (weaker isolation than a VM).")
		} else {
			fmt.Fprintln(cmdOut, "Docker without a VM is off for that machine: its chats' engines stop.")
		}
		return nil
	case "image-cache":
		if len(args) != 3 {
			return usagef("swbctl machine image-cache <id> SIZE|default   (SIZE: 50GB, 1024GB…)")
		}
		var n int64
		if args[2] != "default" {
			var err error
			if n, err = parseByteSize(args[2]); err != nil {
				return err
			}
		}
		var m struct {
			DockerCacheMax *int64 `json:"docker_cache_max"`
		}
		if err := call("PATCH", "/machines/"+url.PathEscape(args[1]), map[string]int64{"docker_cache_max": n}, &m); err != nil {
			return err
		}
		if m.DockerCacheMax == nil {
			return fmt.Errorf("this server can't set the image cache's size: update it")
		}
		if *m.DockerCacheMax == 0 {
			fmt.Fprintln(cmdOut, "That machine's image cache keeps up to 20 GB (the default).")
		} else {
			fmt.Fprintf(cmdOut, "That machine's image cache keeps up to %s.\n", byteSize(*m.DockerCacheMax))
		}
		return nil
	case "rotate":
		pos, err := parse(flag.NewFlagSet("machine rotate", flag.ContinueOnError), args[1:])
		if err != nil {
			return err
		}
		if err := need(pos, 1, "machine rotate <id>"); err != nil {
			return err
		}
		var r struct {
			Token string `json:"token"`
		}
		if err := call("POST", "/machines/"+url.PathEscape(pos[0])+"/rotate", map[string]any{}, &r); err != nil {
			return err
		}
		fmt.Fprint(cmdOut, machineRotatedText(r.Token))
		return nil
	case "rm":
		fs := flag.NewFlagSet("machine rm", flag.ContinueOnError)
		nowFlag := fs.Bool("now", false, "stop its chats instead of waiting for them")
		pos, err := parse(fs, args[1:]) // (--now before or after the id)
		if err != nil {
			return err
		}
		if err := need(pos, 1, "machine rm <id> [--now]"); err != nil {
			return err
		}
		now := *nowFlag
		path := "/machines/" + url.PathEscape(pos[0])
		if now {
			path += "?force=1"
		}
		var r struct {
			Removed bool `json:"removed"`
		}
		if err := call("DELETE", path, nil, &r); err != nil {
			return err
		}
		if r.Removed {
			fmt.Fprintln(cmdOut, "removed: its chats stopped; it uninstalls itself when it next connects (Docker and the network stay)")
		} else if now {
			fmt.Fprintln(cmdOut, "its chats are stopping; it leaves the pool in a moment")
		} else {
			fmt.Fprintln(cmdOut, "draining: it takes no new chats; once its running ones finish it is removed and uninstalls itself")
		}
		return nil
	}
	return usagef("%s", machineUsage)
}

// machineRotatedText is what `swbctl machine rotate` prints: the new token, and where it goes.
// The paths are the machine's (its service user's), not this computer's — the command runs
// wherever the Owner is — so they're written as the machine reads them.
func machineRotatedText(token string) string {
	return "new machine token (shown only now):\n\n  " + token + "\n\n" + `The old token stops working. On the machine, put this one in SB_TOKEN in the env file of
the user its service runs as: ~/.config/switchboard-machine/env (or
$XDG_CONFIG_HOME/switchboard-machine/env), or in the file that env file's SB_TOKEN_FILE
names. A running machine picks it up within 5 minutes (or restart switchboard-machine
there; or re-enrol it with swbctl machine add). A healthy machine doesn't need this: it
rotates itself at its hello.
`
}

// kvmCheckLine is what setup-host.sh reads: "ready", "fix <reason>" (setup --kvm can fix it) or
// "none <reason>".
func kvmCheckLine(c chatvm.Capability) string {
	switch {
	case c.Tier == chatvm.TierVM:
		return "ready"
	case c.Fix != "":
		return "fix " + c.Reason
	case c.Offer == chatvm.TierCompose:
		return "none " + c.Reason + "; Docker without a VM can be turned on for it in Settings > Machines"
	}
	return "none " + c.Reason
}

// machineSetup is `swbctl machine setup --kvm [--user U]` (as root): what Docker for agents
// needs on this computer (chatvm.SetupKVM). The apps show it, with this swbctl's path, as the
// fix of a machine that can't run it yet. With --check (as the machine service's user) it only
// says whether that is all there. With --limits: the memory ceiling all chats here share
// (hostlimit): --memory, or the one it has, or what suits this computer (--memory auto).
func machineSetup(args []string) error {
	fs := flag.NewFlagSet("machine setup", flag.ContinueOnError)
	kvm := fs.Bool("kvm", false, "")
	who := fs.String("user", "", "")
	check := fs.Bool("check", false, "")
	limits := fs.Bool("limits", false, "")
	memory := fs.String("memory", "", "")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if !*kvm && !*limits || len(pos) != 0 || *check && (*who != "" || *limits) || !*kvm && *who != "" || !*limits && *memory != "" {
		return usagef("usage: sudo swbctl machine setup --kvm [--user U] | swbctl machine setup --kvm --check | sudo swbctl machine setup --limits [--memory SIZE]")
	}
	if *check {
		chatUser := ""
		if os.Geteuid() == 0 {
			chatUser = core.ChatUserName
		}
		fmt.Fprintln(cmdOut, kvmCheckLine(chatvm.Probe(chatUser)))
		return nil
	}
	if *limits {
		if err := hostlimit.Here().Setup(context.Background(), os.Stdout, *memory); err != nil {
			return err
		}
	}
	if !*kvm {
		return nil
	}
	return chatvm.SetupKVM(os.Stdout, *who)
}
