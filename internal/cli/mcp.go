package cli

import (
	"bufio"
	"flag"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"
)

const mcpUsage = `usage:
  swbctl mcp list                                        connected tool servers: scope, status, projects using them
  swbctl mcp catalog                                     the built-in presets
  swbctl mcp add <name> <url> [--preset ID] [--scope global|project:<id>] [--on]
                (--oauth [--client-id ID [--client-secret-stdin]] | --key-stdin [--header H] [--scheme bearer|basic|raw] | --none)
                                                        no choice on a terminal: the key is asked for without echo
                                                        --client-id on a terminal: its secret too (empty: none)
                                                        --scope project:<id>: that project's own; --on: a global one on for every project
  swbctl mcp on <id> | off <id>                          a global server's switch for every project
  swbctl mcp connect <id> [--port 33418]                 sign in: open the address shown, then paste the address the browser ended on
  swbctl mcp disconnect <id> | rm <id>
  swbctl mcp tools <id>                                  re-list a server's tools`

const projectMcpUsage = `usage:
  swbctl project mcp list <project>                      the servers it sees, and whether each is on for it
  swbctl project mcp on <project> <server> | off <project> <server>
  swbctl project mcp attach <project> <server> [--off]   (the same as on, or off)
  swbctl project mcp detach <project> <server>           forget its choices for a global server: it follows the global switch
  swbctl project mcp policy <project> <server> <tool>=allow|ask|off...
  swbctl project mcp calls <project> [--limit N]`

func mcpCmd(args []string) error {
	if err := flaglessSub("mcp", &args, "list", "on", "off", "catalog", "disconnect", "rm", "tools"); err != nil {
		return err
	}
	usage := usagef("%s", mcpUsage)
	if len(args) == 0 {
		return usage
	}
	sub, args := args[0], args[1:]
	switch sub {
	case "list":
		var xs []map[string]any
		if err := call("GET", "/mcp/servers", nil, &xs); err != nil {
			return err
		}
		for _, x := range xs {
			detail := ""
			if d, _ := x["status_detail"].(string); d != "" {
				detail = " — " + d
			}
			fmt.Fprintf(cmdOut, "%v  %-16v %-24v %-18s %-11v %v tools, %d projects%s\n", x["id"], x["slug"], x["host"], mcpScopeWords(x), x["status"], x["tool_count"], len(asList(x["projects"])), detail)
		}
		return nil
	case "on", "off":
		if err := need(args, 1, "mcp "+sub+" <id>"); err != nil {
			return err
		}
		return call("PATCH", "/mcp/servers/"+args[0], map[string]any{"global_on": sub == "on"}, nil)
	case "catalog":
		var out struct {
			Presets []map[string]any `json:"presets"`
		}
		if err := call("GET", "/mcp/catalog", nil, &out); err != nil {
			return err
		}
		for _, p := range out.Presets {
			fmt.Fprintf(cmdOut, "%-10v %-22v %v\n           %v\n", p["id"], p["name"], p["url"], p["notes"])
		}
		return nil
	case "add":
		fs := flag.NewFlagSet("mcp add", flag.ContinueOnError)
		preset := fs.String("preset", "", "a catalog id")
		oauth := fs.Bool("oauth", false, "sign in in the browser (swbctl mcp connect)")
		none := fs.Bool("none", false, "the server needs no sign-in")
		key := fs.String("key", "", "a key or token (lands in your shell history: leave it out to be asked, or use --key-stdin)")
		keyStdin := fs.Bool("key-stdin", false, "read the key or token as one line from stdin")
		header := fs.String("header", "Authorization", "the header the key goes in")
		scheme := fs.String("scheme", "bearer", "bearer, basic (user:token) or raw")
		clientID := fs.String("client-id", "", "a client id registered with the service")
		clientSecret := fs.String("client-secret", "", "its secret (lands in your shell history: leave it out to be asked, or use --client-secret-stdin)")
		clientSecretStdin := fs.Bool("client-secret-stdin", false, "read the client's secret as one line from stdin")
		scope := fs.String("scope", "global", "global, or project:<id> (that project's own)")
		on := fs.Bool("on", false, "a global server: on for every project now")
		pos, err := parse(fs, args)
		if err != nil {
			return err
		}
		if err := need(pos, 2, "mcp add <name> <url> (--oauth | --key-stdin | --none)"); err != nil {
			return err
		}
		if (*clientSecret != "" || *clientSecretStdin) && *clientID == "" {
			return usagef("--client-secret goes with --client-id")
		}
		if *clientSecretStdin && *keyStdin {
			return usagef("give --key-stdin or --client-secret-stdin, not both (a key signs in by header, a client by OAuth)")
		}
		body := map[string]any{"name": pos[0], "url": pos[1], "preset": *preset, "scope": *scope, "global_on": *on}
		var keyValue string
		if *key != "" || *keyStdin || !*none && !*oauth && *clientID == "" {
			// a key: from --key (warned), stdin, or asked for on a terminal when no other way
			// to sign in was chosen
			v, asked, err := secretArg("--key", *key, *keyStdin, "Key or token for "+pos[0]+" (empty: cancel; --oauth signs in in the browser, --none needs no sign-in): ")
			if err != nil {
				return err
			}
			if asked && v == "" && (*key != "" || *keyStdin) {
				return usagef("the key is empty")
			}
			keyValue = v
		}
		switch {
		case keyValue != "":
			body["auth"] = "header"
			body["header"] = map[string]string{"name": *header, "scheme": *scheme, "value": keyValue}
		case *none:
			body["auth"] = "none"
		case *oauth || *clientID != "":
			body["auth"] = "oauth"
			if *clientID != "" {
				// its secret: --client-secret (warned), stdin, or asked for on a terminal (empty: none)
				secret, _, err := secretArg("--client-secret", *clientSecret, *clientSecretStdin, "Client secret for "+*clientID+" (empty: none): ")
				if err != nil {
					return err
				}
				if secret == "" && *clientSecretStdin {
					return usagef("the client secret is empty (a client without one needs no --client-secret-stdin)")
				}
				body["client"] = map[string]string{"id": *clientID, "secret": secret}
			}
		default:
			return usagef("choose --oauth, --key-stdin or --none (or run it on a terminal to be asked for the key)")
		}
		var x map[string]any
		if err := call("POST", "/mcp/servers", body, &x); err != nil {
			return err
		}
		fmt.Fprintf(cmdOut, "%v (%v): %v", x["id"], x["slug"], x["status"])
		if body["auth"] == "oauth" {
			fmt.Fprintf(cmdOut, " — sign in with: swbctl mcp connect %v", x["id"])
		}
		fmt.Fprintln(cmdOut)
		return nil
	case "connect":
		fs := flag.NewFlagSet("mcp connect", flag.ContinueOnError)
		port := fs.Int("port", 33418, "the loopback port the service sends the browser back to")
		pos, err := parse(fs, args)
		if err != nil {
			return err
		}
		if err := need(pos, 1, "mcp connect <id>"); err != nil {
			return err
		}
		var st struct {
			URL         string   `json:"url"`
			State       string   `json:"state"`
			CallbackURL string   `json:"callback_url"`
			Scopes      []string `json:"scopes"`
		}
		cb := fmt.Sprintf("http://127.0.0.1:%d/callback", *port)
		if err := call("POST", "/mcp/servers/"+pos[0]+"/auth", map[string]string{"callback_url": cb}, &st); err != nil {
			return err
		}
		if len(st.Scopes) > 0 {
			fmt.Fprintf(cmdOut, "It will ask for: %s\n", strings.Join(st.Scopes, " "))
		}
		fmt.Fprintf(cmdOut, "Open this address in a browser and sign in:\n\n  %s\n\n", st.URL)
		fmt.Fprintf(cmdOut, "The browser then goes to %s… (the page may not load: that's fine).\nPaste the whole address it ended on: ", st.CallbackURL)
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && strings.TrimSpace(line) == "" {
			_ = call("DELETE", "/mcp/auth/"+url.PathEscape(st.State), nil, nil)
			return fmt.Errorf("no address given; the sign-in was cancelled")
		}
		var x map[string]any
		if err := call("POST", "/mcp/auth/complete", map[string]string{"state": st.State, "redirect": strings.TrimSpace(line)}, &x); err != nil {
			return err
		}
		fmt.Fprintf(cmdOut, "%v: %v, %v tools\n", x["name"], x["status"], x["tool_count"])
		return nil
	case "disconnect":
		if err := need(args, 1, "mcp disconnect <id>"); err != nil {
			return err
		}
		return call("POST", "/mcp/servers/"+args[0]+"/disconnect", nil, nil)
	case "rm":
		if err := need(args, 1, "mcp rm <id>"); err != nil {
			return err
		}
		return call("DELETE", "/mcp/servers/"+args[0], nil, nil)
	case "tools":
		if err := need(args, 1, "mcp tools <id>"); err != nil {
			return err
		}
		var ch map[string][]string
		if err := call("POST", "/mcp/servers/"+args[0]+"/refresh-tools", nil, &ch); err != nil {
			return err
		}
		fmt.Fprintf(cmdOut, "added: %s\nremoved: %s\nchanged: %s\n", strings.Join(ch["added"], ", "), strings.Join(ch["removed"], ", "), strings.Join(ch["changed"], ", "))
		return nil
	}
	return usage
}

// mcpScopeWords: "global, on" / "global, off" / "project pj_…".
func mcpScopeWords(x map[string]any) string {
	if pid, _ := x["project_id"].(string); pid != "" {
		return "project " + pid
	}
	if on, _ := x["global_on"].(bool); on {
		return "global, on"
	}
	return "global, off"
}

func asList(v any) []any {
	l, _ := v.([]any)
	return l
}

func projectMcpCmd(args []string) error {
	if err := flaglessSub("project mcp", &args, "list", "on", "off", "detach", "policy"); err != nil {
		return err
	}
	usage := usagef("%s", projectMcpUsage)
	if len(args) > 0 && isHelpFlag(args[0]) {
		return errHelp
	}
	if len(args) < 2 {
		return usage
	}
	if isHelpFlag(args[1]) {
		return errHelp
	}
	if strings.HasPrefix(args[1], "-") { // (a flag where the project goes: attach's and calls' flags come after it)
		return usage
	}
	sub, project, args := args[0], args[1], args[2:]
	switch sub {
	case "list":
		var out struct {
			Servers []map[string]any `json:"servers"`
			Network string           `json:"network"`
			Context struct {
				Servers int `json:"servers"`
				Tools   int `json:"tools"`
				Chars   int `json:"chars"`
			} `json:"context"`
		}
		if err := call("GET", "/projects/"+project+"/mcp", nil, &out); err != nil {
			return err
		}
		if out.Network == "none" {
			fmt.Fprintln(cmdOut, "(Turned off: this project has no network access.)")
		} else if out.Context.Servers > 0 {
			fmt.Fprintf(cmdOut, "Agents' instructions list %d tools of %d servers (%d characters).\n", out.Context.Tools, out.Context.Servers, out.Context.Chars)
		}
		for _, s := range out.Servers {
			on := "on"
			if e, _ := s["enabled"].(bool); !e {
				on = "off"
			}
			why := "this project's own"
			if pid, _ := s["project_id"].(string); pid == "" {
				switch c, _ := s["choice"].(string); {
				case c != "":
					why = "global, " + on + " here"
				case s["global_on"] == true:
					why = "global, on everywhere"
				default:
					why = "global, off everywhere"
				}
			}
			fmt.Fprintf(cmdOut, "%v %v [%s: %s] %v · %v allowed · %v ask · %v off\n", s["id"], s["slug"], on, why, s["status"], s["allowed"], s["asked"], s["off"])
			for _, t := range asList(s["tools"]) {
				tm, _ := t.(map[string]any)
				flags := ""
				for _, f := range []string{"new", "changed", "destructive", "too_large"} {
					if b, _ := tm[f].(bool); b {
						flags += " " + f
					}
				}
				fmt.Fprintf(cmdOut, "    %-6v %-32v %v%s\n", tm["policy"], tm["name"], tm["title"], flags)
			}
		}
		return nil
	case "attach":
		fs := flag.NewFlagSet("project mcp attach", flag.ContinueOnError)
		off := fs.Bool("off", false, "switch it off for this project")
		pos, err := parse(fs, args)
		if err != nil {
			return err
		}
		if err := need(pos, 1, "project mcp attach <project> <server>"); err != nil {
			return err
		}
		return call("PUT", "/projects/"+project+"/mcp/"+pos[0], map[string]any{"enabled": !*off}, nil)
	case "on", "off":
		if err := need(args, 1, "project mcp "+sub+" <project> <server>"); err != nil {
			return err
		}
		return call("PUT", "/projects/"+project+"/mcp/"+args[0], map[string]any{"enabled": sub == "on"}, nil)
	case "detach":
		if err := need(args, 1, "project mcp detach <project> <server>"); err != nil {
			return err
		}
		return call("DELETE", "/projects/"+project+"/mcp/"+args[0], nil, nil)
	case "policy":
		if err := need(args, 2, "project mcp policy <project> <server> <tool>=allow|ask|off..."); err != nil {
			return err
		}
		tools := map[string]string{}
		for _, kv := range args[1:] {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				return fmt.Errorf("%q: write tool=allow, tool=ask or tool=off", kv)
			}
			tools[k] = v
		}
		return call("PUT", "/projects/"+project+"/mcp/"+args[0], map[string]any{"tools": tools}, nil)
	case "calls":
		fs := flag.NewFlagSet("project mcp calls", flag.ContinueOnError)
		limit := fs.Int("limit", 50, "how many")
		if _, err := parse(fs, args); err != nil {
			return err
		}
		var xs []map[string]any
		if err := call("GET", fmt.Sprintf("/projects/%s/mcp/calls?limit=%d", project, *limit), nil, &xs); err != nil {
			return err
		}
		for _, c := range xs {
			ts, _ := c["ts"].(float64)
			fmt.Fprintf(cmdOut, "%s  %v  %v %v  %v  %v  %v ms\n", time.UnixMilli(int64(ts)).Format("02 Jan 15:04"), c["thread_id"], c["server_id"], c["tool"], c["policy"], c["outcome"], c["ms"])
		}
		return nil
	}
	return usage
}
