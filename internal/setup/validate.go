package setup

import (
	"errors"
	"regexp"
	"strings"
)

// The same expressions as Sh1d0w/switchboard:src/hostsetup.cpp and setup-host.sh's valid_net:
// what reaches the remote command line is a closed set.
var (
	targetRe = regexp.MustCompile(`^[A-Za-z0-9._@-]+$`) // never an option or shell text
	loginRe  = regexp.MustCompile(`^https://[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?(:[0-9]{1,5})?$`)
	ifaceRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,14}$`)
	cidrRe   = regexp.MustCompile(`^[0-9a-fA-F.:]+/[0-9]{1,3}$`)
)

// ErrTarget is what an unusable SSH target is told.
var ErrTarget = errors.New("enter the computer's SSH address, like user@host or a name from your SSH config")

// ValidateTarget checks an SSH target ("user@host" or a name from ~/.ssh/config): letters,
// digits and ._@- only, and never starting with '-' (it goes on ssh's command line).
func ValidateTarget(target string) error {
	t := strings.TrimSpace(target)
	if t == "" || !targetRe.MatchString(t) || strings.HasPrefix(t, "-") {
		return ErrTarget
	}
	return nil
}

// NetworkArgs are the network arguments setup-host.sh is given after the mode, or nil when
// they can't be (they go into the remote command line). mode is "server" or "machine";
// network: "tailscale", "headscale" (arg: the login server, https://…), "mesh" (arg: the
// interface; cidr: the peers' network, optional) or "local" for a server, "tailscale" or
// "none" for a machine.
func NetworkArgs(mode, network, arg, cidr string) []string {
	a := strings.TrimSpace(arg)
	c := strings.TrimSpace(cidr)
	if strings.ContainsAny(arg+cidr, "\n\r") {
		return nil
	}
	if c != "" && (mode != "server" || network != "mesh" || !cidrRe.MatchString(c)) {
		return nil
	}
	switch mode {
	case "server":
		switch network {
		case "tailscale", "local":
			if a == "" {
				return []string{network}
			}
		case "headscale":
			a = strings.TrimSuffix(a, "/")
			if loginRe.MatchString(a) {
				return []string{network, a}
			}
		case "mesh":
			if ifaceRe.MatchString(a) {
				if c != "" {
					return []string{network, a, c}
				}
				return []string{network, a}
			}
		}
	case "machine":
		if (network == "tailscale" || network == "none") && a == "" {
			return []string{network}
		}
	}
	return nil
}

// ValidLoginServer and ValidIface are NetworkArgs's checks, for prompts that check as typed.
func ValidLoginServer(s string) error {
	if !loginRe.MatchString(strings.TrimSuffix(strings.TrimSpace(s), "/")) {
		return errors.New("a Headscale server's address, like https://headscale.example.com")
	}
	return nil
}

func ValidIface(s string) error {
	if !ifaceRe.MatchString(strings.TrimSpace(s)) {
		return errors.New("an interface name, like wg0 (letters, digits, _ . -, at most 15)")
	}
	return nil
}

func ValidCIDR(s string) error {
	if s = strings.TrimSpace(s); s != "" && !cidrRe.MatchString(s) {
		return errors.New("a network like 10.8.0.0/24, or leave it empty")
	}
	return nil
}

// Line is one parsed progress line of setup-host.sh.
type Line struct {
	Kind    string // step, auth, sign, need, result; "" when it isn't one
	ID      string // step
	State   string // step: run|ok|skip|fail
	Text    string // step
	URL     string // auth
	NodeKey string // sign
	TLPub   string // sign, maybe ""
	What    string // need: "sudo"
	Key     string // result
	Value   string // result
}

var (
	// (links and values: printable ASCII only, so a control character never gets through)
	stepRe    = regexp.MustCompile(`^@step ([!-~]+) (run|ok|skip|fail) ?(.*)$`)
	authRe    = regexp.MustCompile(`^@auth (https://login\.tailscale\.com/[!-~]+)$`)
	anyAuthRe = regexp.MustCompile(`^@auth (https://[!-~]+)$`)
	resultRe  = regexp.MustCompile(`^@result ([a-z]+)=([!-~]*)$`)
	signRe    = regexp.MustCompile(`^@sign (nodekey:[0-9a-f]{64})(?: (tlpub:[0-9a-f]{64}))?$`)
	needRe    = regexp.MustCompile(`^@need (sudo)$`)
)

// ParseLine parses one progress line from setup-host.sh:
//
//	@step <id> <run|ok|skip|fail> <text>   @auth <url>   @sign <nodekey> [<tlpub>]
//	@need sudo                             @result <key>=<value>
//
// A sign-in link (@auth) counts only on login.tailscale.com or, given one, the Headscale
// login server (the script checks this too, and the app a third time before opening it).
// @sign's keys are checked: they go on a command line. A step's text is Cleaned; a link, key or
// result with a control character in it isn't one.
func ParseLine(line, loginServer string) Line {
	if m := anyAuthRe.FindStringSubmatch(line); m != nil && loginServer != "" && strings.HasPrefix(m[1], loginServer+"/") {
		return Line{Kind: "auth", URL: m[1]}
	}
	if m := signRe.FindStringSubmatch(line); m != nil {
		return Line{Kind: "sign", NodeKey: m[1], TLPub: m[2]}
	}
	if m := stepRe.FindStringSubmatch(Clean(line)); m != nil {
		return Line{Kind: "step", ID: m[1], State: m[2], Text: strings.TrimSpace(m[3])}
	}
	if m := authRe.FindStringSubmatch(line); m != nil {
		return Line{Kind: "auth", URL: m[1]}
	}
	if m := resultRe.FindStringSubmatch(line); m != nil {
		return Line{Kind: "result", Key: m[1], Value: m[2]}
	}
	if m := needRe.FindStringSubmatch(line); m != nil {
		return Line{Kind: "need", What: m[1]}
	}
	return Line{}
}

// AllowedAuthURL is ParseLine's allow-list on its own, for a view about to open a link.
func AllowedAuthURL(url, loginServer string) bool {
	return ParseLine("@auth "+url, loginServer).Kind == "auth"
}
