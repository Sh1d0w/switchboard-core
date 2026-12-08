package cli

import (
	"flag"
	"fmt"
	"strings"
)

// multi is a repeatable string flag.
type multi []string

func (m *multi) String() string { return strings.Join(*m, ",") }

func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

// parse lets flags appear anywhere among positional args.
func parse(fs *flag.FlagSet, args []string) []string {
	var pos []string
	for len(args) > 0 {
		_ = fs.Parse(args)
		args = fs.Args()
		if len(args) > 0 {
			pos = append(pos, args[0])
			args = args[1:]
		}
	}
	return pos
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
