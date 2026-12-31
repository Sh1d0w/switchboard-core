package setup

import (
	"fmt"

	"github.com/Sh1d0w/switchboard-core/internal/ui"
)

// Every question the setup can ask, each with the flag (or stdin line) that answers it.
// AllPrompts lists them for the test that runs each with its flag and no terminal.

const (
	PromptWhere       = "where"
	PromptTarget      = "target"
	PromptNetwork     = "network"
	PromptLoginServer = "login-server"
	PromptIface       = "iface"
	PromptCIDR        = "cidr"
	PromptServerURL   = "server"
	PromptToken       = "token"
	PromptConfirm     = "confirm"
	PromptSudo        = "sudo"
	PromptSign        = "sign"
)

// Network choices, each with one line about who can reach the server on it.
var serverNetworks = []ui.Option{
	{Value: "tailscale", Label: "Tailscale", Help: "Only your own devices signed in to your tailnet. The easiest choice."},
	{Value: "headscale", Label: "Headscale", Help: "Only devices on your own Headscale server's network."},
	{Value: "mesh", Label: "A mesh you run", Help: "Only devices on your WireGuard, NetBird, ZeroTier or Nebula mesh."},
	{Value: "local", Label: "This computer only", Help: "Nothing else can reach it; you connect through an SSH tunnel."},
}

var hereNetworks = []ui.Option{
	{Value: "local", Label: "This computer only", Help: "Only apps on this computer can reach it. The quickest start: no admin rights needed."},
	{Value: "tailscale", Label: "Tailscale", Help: "Your own devices on your tailnet too (installs what's missing; may ask for your password)."},
	{Value: "headscale", Label: "Headscale", Help: "Devices on your own Headscale server's network too."},
	{Value: "mesh", Label: "A mesh you run", Help: "Devices on your WireGuard, NetBird, ZeroTier or Nebula mesh too."},
}

var machineNetworks = []ui.Option{
	{Value: "tailscale", Label: "Tailscale", Help: "Joins your tailnet, where your server is (installs Tailscale if needed)."},
	{Value: "none", Label: "It's already on the server's network", Help: "A mesh or Headscale network you set up there yourself."},
}

func promptWhere(serverOnly bool) ui.Prompt {
	p := ui.NewPrompt(PromptWhere, "server --here, server <ssh-target> or machine <ssh-target>", ui.KindSelect, "What would you like to set up?")
	p.Missing = "what to set up isn't given"
	p.Options = []ui.Option{
		{Value: "here", Label: "Switchboard on this computer", Help: "Runs here; the apps on this computer connect to it."},
		{Value: "server", Label: "Switchboard on another computer", Help: "A server or a computer at home, reached over SSH with your keys."},
		{Value: "machine", Label: "A machine for my server", Help: "Another computer that runs agents' chats for a server you have."},
	}
	if serverOnly {
		p.Title = "Where should Switchboard run?"
		p.Options = p.Options[:2]
		p.Flag = "--here or <ssh-target>"
		p.Missing = "the computer to set up isn't given"
	}
	p.Default = "here"
	return p
}

func promptTarget(mode string, hosts []string) ui.Prompt {
	p := ui.NewPrompt(PromptTarget, "<ssh-target>", ui.KindText, "Which computer?")
	p.Help = "Its SSH address, like me@box or a name from your SSH config. Your own SSH keys are used."
	if mode == "machine" {
		p.Title = "Which computer should join?"
	}
	p.Missing = "the computer's SSH address isn't given"
	p.Placeholder = "me@box"
	p.Suggestions = hosts
	p.Validate = ValidateTarget
	return p
}

func promptNetwork(mode string, here bool) ui.Prompt {
	p := ui.NewPrompt(PromptNetwork, "--network", ui.KindSelect, "Who should be able to reach it?")
	p.Missing = "the network isn't chosen"
	switch {
	case mode == "machine":
		p.Title = "How does it reach your server?"
		p.Options, p.Choices, p.Default = machineNetworks, "tailscale|none", "tailscale"
	case here:
		p.Options, p.Choices, p.Default = hereNetworks, "local|tailscale|headscale|mesh", "local"
	default:
		p.Options, p.Choices, p.Default = serverNetworks, "tailscale|headscale|mesh|local", "tailscale"
	}
	p.Help = "Only devices you pair can use Switchboard, and it is never on a LAN or the internet."
	return p
}

func promptLoginServer() ui.Prompt {
	p := ui.NewPrompt(PromptLoginServer, "--login-server", ui.KindText, "Your Headscale server")
	p.Help = "Its address. Sign-in links open only there."
	p.Missing, p.Choices = "the Headscale server isn't given", "https://…"
	p.Placeholder = "https://headscale.example.com"
	p.Validate = ValidLoginServer
	return p
}

func promptIface() ui.Prompt {
	p := ui.NewPrompt(PromptIface, "--iface", ui.KindText, "The mesh's network interface")
	p.Help = "Switchboard listens only there. NetBird is usually wt0, WireGuard wg0, ZeroTier zt…"
	p.Missing, p.Choices = "the mesh's interface isn't given", "wg0"
	p.Placeholder = "wg0"
	p.Validate = ValidIface
	return p
}

func promptCIDR() ui.Prompt {
	p := ui.NewPrompt(PromptCIDR, "--cidr", ui.KindText, "The peers' network (optional)")
	p.Help = "Only for an interface with a /32 address: the network your devices are on, like 10.8.0.0/24."
	p.Missing, p.Choices = "the peers' network isn't given", "10.8.0.0/24"
	p.Placeholder = "leave empty if unsure"
	p.Optional = true
	p.Validate = ValidCIDR
	return p
}

func promptServerURL(def string) ui.Prompt {
	p := ui.NewPrompt(PromptServerURL, "--server", ui.KindText, "Your server's address")
	p.Help = "As the apps use it: https://box.tailnet.ts.net, or http:// to its mesh address."
	p.Missing, p.Choices = "the server's address isn't given", "URL"
	p.Placeholder = "https://box.tailnet.ts.net"
	p.Default = def
	return p
}

func promptToken() ui.Prompt {
	p := ui.NewPrompt(PromptToken, "--token-stdin", ui.KindSecret, "Machine token")
	p.Help = "From Switchboard: Settings > Machines > Add machine. It is sent to that computer over SSH and not kept here."
	p.Missing = "the machine token isn't given"
	p.Choices = "(one line on stdin)"
	return p
}

// promptHereToken: why is what was wrong with the last one ("": it's the first).
func promptHereToken(why string) ui.Prompt {
	p := promptToken()
	p.Help = "From Switchboard: Settings > Machines > Add a machine. Only your user on this computer can read it."
	if why != "" {
		p.Help = why + " " + p.Help
	}
	return p
}

func promptConfirm(lines [][2]string, command string) ui.Prompt {
	p := ui.NewPrompt(PromptConfirm, "--yes", ui.KindConfirm, "Ready to set it up?")
	p.Missing = "the summary isn't confirmed"
	p.Lines, p.Command = lines, command
	p.Default = "yes"
	p.Help = "Nothing is removed. If it stops, running the same command again continues."
	return p
}

// promptSudo: why is what was wrong with the last one ("": it's the first).
func promptSudo(where, why string) ui.Prompt {
	p := ui.NewPrompt(PromptSudo, "--sudo-stdin", ui.KindSecret, fmt.Sprintf("Password for sudo on %s", where))
	p.Help = "It is sent to that computer over SSH for this setup and not kept."
	if where == "this computer" {
		p.Title = "Your password for sudo"
		p.Help = "It is used for this setup only and not kept."
	}
	if why != "" {
		p.Help = why + " " + p.Help
	}
	p.Missing = where + " needs the sudo password"
	p.Choices = "(one line on stdin)"
	return p
}

func promptSign(peer string) ui.Prompt {
	p := ui.NewPrompt(PromptSign, "--sign-here", ui.KindConfirm, fmt.Sprintf("Sign %s from this computer?", peer))
	p.Help = "This computer is one of your tailnet's signing devices and sees it waiting. Sign it only if that's the computer you're setting up."
	p.Missing = "Tailnet Lock's signature isn't given"
	p.Optional = true
	p.Default = "no"
	return p
}

// AllPrompts is every prompt the engine can emit, for tests.
func AllPrompts() []ui.Prompt {
	return []ui.Prompt{
		promptWhere(false), promptWhere(true), promptTarget("server", nil), promptTarget("machine", nil),
		promptNetwork("server", false), promptNetwork("server", true), promptNetwork("machine", false),
		promptLoginServer(), promptIface(), promptCIDR(), promptServerURL(""), promptToken(), promptHereToken(""),
		promptConfirm(nil, ""), promptSudo("me@box", ""), promptSudo("this computer", ""), promptSign("box"),
	}
}
