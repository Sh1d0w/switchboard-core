package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
)

// multi is a repeatable string flag.
type multi []string

func (m *multi) String() string { return strings.Join(*m, ",") }

func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

// errHelp is -h, -help or --help on a command: Main prints the command's usage and exits 0,
// and the command does nothing.
var errHelp = errors.New("help asked for")

// parse lets flags appear anywhere among positional args. A flag the command doesn't take is a
// usage error (exit 2), and -h or --help is errHelp: either way the command must return the
// error before it does anything. (`--` makes the one argument after it positional.)
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	fs.Init(fs.Name(), flag.ContinueOnError) // never os.Exit from inside a command
	fs.SetOutput(io.Discard)                 // (Main prints the usage, from the registry)
	var pos []string
	for len(args) > 0 {
		if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
			return nil, errHelp
		} else if err != nil {
			if _, bad, ok := strings.Cut(err.Error(), "not defined: "); ok && strings.ContainsAny(bad, " \t\n") {
				// a message that starts with a dash (a markdown list), not a flag
				return nil, usagef("swbctl %s: %v (put -- before text that starts with -)", fs.Name(), err)
			}
			return nil, usagef("swbctl %s: %v", fs.Name(), err)
		}
		args = fs.Args()
		if len(args) > 0 {
			pos = append(pos, args[0])
			args = args[1:]
		}
	}
	return pos, nil
}

// noFlags is parse for a command that takes no flags: its arguments, or the usage error for a
// word that looks like a flag (so `swbctl rm --bogus` never deletes a chat called --bogus).
func noFlags(name string, args []string) ([]string, error) {
	return parse(flag.NewFlagSet(name, flag.ContinueOnError), args)
}

// grantOf reads --allow: a comma-separated list of exactly "push" and "pr".
func grantOf(allow string) (map[string]bool, error) {
	g := map[string]bool{"push": false, "pr": false}
	for _, a := range strings.Split(allow, ",") {
		a = strings.ToLower(strings.TrimSpace(a))
		if a == "" {
			continue
		}
		if _, ok := g[a]; !ok {
			return nil, fmt.Errorf("--allow takes push, pr or push,pr, not %q", a)
		}
		g[a] = true
	}
	return g, nil
}

func need(pos []string, n int, what string) error {
	if len(pos) < n {
		return usagef("usage: swbctl %s", what)
	}
	return nil
}

// noFlagsIn is noFlags in place: *args becomes the arguments, `--` taken out.
func noFlagsIn(name string, args *[]string) error {
	pos, err := noFlags(name, *args)
	if err == nil {
		*args = pos
	}
	return err
}

// flaglessSub is noFlagsIn for a dispatcher's subcommands that take no flags: when (*args)[0]
// is one of subs, the rest of *args is read by noFlags.
func flaglessSub(cmd string, args *[]string, subs ...string) error {
	if len(*args) == 0 || !slices.Contains(subs, (*args)[0]) {
		return nil
	}
	rest, err := noFlags(cmd+" "+(*args)[0], (*args)[1:])
	if err == nil {
		*args = append([]string{(*args)[0]}, rest...)
	}
	return err
}
