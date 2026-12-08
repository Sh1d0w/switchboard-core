package cli

import (
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
)

// commandPaths are every command and subcommand `swbctl help` names, as word paths ("project
// create", "machine serve", "inbox"): each usage line and each " | " alternative, with and
// without its command's name in front (a few made-up paths only exercise the dispatchers'
// "unknown subcommand", which must not run anything either).
func commandPaths() [][]string {
	word := regexp.MustCompile(`^[a-z][a-z-]*$`)
	seen := map[string]bool{}
	var out [][]string
	add := func(p []string) {
		k := strings.Join(p, " ")
		if !seen[k] {
			seen[k] = true
			out = append(out, p)
		}
	}
	type entry struct{ name, usage string }
	var entries []entry
	for _, c := range commands {
		entries = append(entries, entry{c.Name, c.Usage})
	}
	// the dispatchers' own usage texts name subcommands the help leaves out (mcp on|off, …)
	for _, u := range []string{machineUsage, automationUsage, mcpUsage, projectMcpUsage, setupUsage} {
		u = strings.TrimPrefix(strings.TrimPrefix(u, "usage:"), "\n")
		u = strings.ReplaceAll(u, "usage: ", "")
		for _, line := range strings.Split(u, "\n") {
			line = strings.TrimSpace(line)
			if f := strings.Fields(line); len(f) > 1 && f[0] == "swbctl" {
				entries = append(entries, entry{f[1], line})
			}
		}
	}
	for _, c := range entries {
		add([]string{c.name})
		for _, line := range strings.Split(c.usage, "\n") {
			if !strings.HasPrefix(line, "swbctl ") {
				continue // (a continuation: explanation, not a command)
			}
			line, _, _ = strings.Cut(line, "  ") // (the command, without its description)
			var first []string
			for i, alt := range strings.Split(line, " | ") {
				f := strings.Fields(alt)
				if len(f) > 0 && f[0] == "swbctl" {
					f = f[1:]
				}
				var p []string
				for _, w := range f {
					w = strings.TrimLeft(w, "[(")
					if !word.MatchString(w) {
						break
					}
					p = append(p, w)
				}
				if len(p) == 0 {
					continue
				}
				if i == 0 {
					first = p
				} else if len(first) > 1 && p[0] != first[0] { // "machine add … | list": machine list
					p = append(append([]string{}, first[:len(first)-1]...), p...)
				}
				add(p)
				if p[0] != c.name {
					add(append([]string{c.name}, p...))
				}
			}
		}
	}
	// written as "pause|resume|run|rm|runs <id>" or only in an error's usage
	for _, p := range []string{"automation pause", "automation resume", "automation run", "automation rm",
		"schedule add", "schedule list", "schedule run", "schedule rm", "advisor off"} {
		add(strings.Fields(p))
	}
	return out
}

// `-h` (or --help) and a flag the command doesn't take, anywhere on the line, never run a
// command: it exits 0 or 2, and asks nothing of the server, the release downloads or the
// computer (no ssh, systemctl or docker can be found).
func TestHelpAndBogusFlagsRunNothing(t *testing.T) {
	var mu sync.Mutex
	var hits []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits = append(hits, r.Method+" "+r.URL.Path)
		mu.Unlock()
		http.Error(w, "not here", http.StatusTeapot)
	}))
	defer srv.Close()
	oldBase := base
	base = srv.URL // (read from SB_ADDR once, at start)
	t.Cleanup(func() { base = oldBase })
	home := t.TempDir()
	t.Setenv("SB_ADDR", srv.URL)
	t.Setenv("SB_RELEASE_TEST_URL", srv.URL)
	t.Setenv("SB_SERVER", srv.URL)
	t.Setenv("HOME", home)
	for _, x := range []string{"XDG_DATA_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR"} {
		t.Setenv(x, filepath.Join(home, x))
	}
	t.Setenv("PATH", t.TempDir()) // nothing to run: a command that got through would fail, not act
	t.Setenv("SB_GITHUB_TOKEN", "")
	t.Setenv("GH_TOKEN", "")

	paths := commandPaths()
	if len(paths) < 50 {
		t.Fatalf("only %d command paths found in the help: %v", len(paths), paths)
	}
	ran := 0
	for _, p := range paths {
		for _, tail := range [][]string{
			{"-h"}, {"--help"}, {"x1", "-h"}, {"x1", "x2", "--help"},
			{"--bogus-flag"}, {"x1", "--bogus-flag"}, {"x1", "x2", "--bogus-flag=1"},
		} {
			args := append(append([]string{}, p...), tail...)
			mu.Lock()
			hits = nil
			mu.Unlock()
			code, out, errs := runMain(t, args...)
			ran++
			mu.Lock()
			got := hits
			mu.Unlock()
			help := tail[len(tail)-1] == "-h" || tail[len(tail)-1] == "--help"
			// -h right after a command's words: its help (0). A flag it doesn't take: a usage
			// error (2). -h after other words is 0 or 2: those words may be an unknown subcommand.
			switch {
			case help && len(tail) == 1 && lookup(p[0]) != nil:
				if code != ExitOK {
					t.Errorf("swbctl %s: exit %d (want 0, the help): %s", strings.Join(args, " "), code, strings.TrimSpace(errs))
				}
			case !help:
				if code != ExitUsage {
					t.Errorf("swbctl %s: exit %d (want 2): %s", strings.Join(args, " "), code, strings.TrimSpace(errs))
				}
			default:
				if code != ExitOK && code != ExitUsage {
					t.Errorf("swbctl %s: exit %d (want 0 or 2): %s", strings.Join(args, " "), code, strings.TrimSpace(errs))
				}
			}
			if len(got) > 0 {
				t.Errorf("swbctl %s reached the server: %v", strings.Join(args, " "), got)
			}
			if help && code == ExitOK && !strings.Contains(out, "usage") && !strings.Contains(out, "swbctl") && !strings.Contains(out, "-") {
				t.Errorf("swbctl %s: exit 0 but no help: %q", strings.Join(args, " "), out)
			}
		}
	}
	// nothing was written in the home or data folders
	var made []string
	_ = filepath.Walk(home, func(path string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() {
			made = append(made, path)
		}
		return nil
	})
	if len(made) > 0 {
		t.Errorf("files left behind: %v", made)
	}
	t.Logf("%d command lines over %d command paths", ran, len(paths))
}

// A command's -h prints its own lines of the help, and exits 0.
func TestCommandHelp(t *testing.T) {
	for args, want := range map[string]string{
		"self-update -h":          "swbctl self-update [--to VERSION|latest]",
		"server update --help":    "swbctl server update [--to VERSION|latest]",
		"rm -h":                   "swbctl rm <chat-id>",
		"project create x --help": "swbctl project create <name>",
		"approve -h":              "approve <inbox-id> [--always]",
		"automations -h":          "swbctl automation add",
		"machine -h":              "swbctl machine add <name>",
	} {
		code, out, errs := runMain(t, strings.Fields(args)...)
		if code != ExitOK || !strings.Contains(out, want) || !strings.HasPrefix(out, "usage:") {
			t.Errorf("swbctl %s: %d %q %q", args, code, out, errs)
		}
	}
	code, out, errs := runMain(t, "release", "verify", "x", "--bogus")
	if code != ExitUsage || out != "" || !strings.Contains(errs, "swbctl release verify: flag provided but not defined: -bogus") {
		t.Errorf("release verify --bogus: %d %q %q", code, out, errs)
	}
}

// A message that starts with a dash (a markdown list) is read as a flag; the usage error says
// how to pass it, and `--` does.
func TestDashTextHint(t *testing.T) {
	fs := flag.NewFlagSet("send", flag.ContinueOnError)
	_, err := parse(fs, []string{"th_1", "- a list item"})
	if err == nil || !strings.Contains(err.Error(), "put -- before text that starts with -") {
		t.Fatalf("no hint: %v", err)
	}
	if _, err := parse(flag.NewFlagSet("send", flag.ContinueOnError), []string{"th_1", "--bogus"}); err == nil || strings.Contains(err.Error(), "put --") {
		t.Fatalf("a real bad flag gets the hint: %v", err)
	}
	pos, err := parse(flag.NewFlagSet("send", flag.ContinueOnError), []string{"th_1", "--", "- a list item"})
	if err != nil || len(pos) != 2 || pos[1] != "- a list item" {
		t.Fatalf("-- didn't pass it: %v %q", err, pos)
	}
}
