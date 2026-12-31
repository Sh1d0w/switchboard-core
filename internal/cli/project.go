package cli

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func projectFlags(fs *flag.FlagSet) (bootstrap, hook, model, network, allow *string, env, repos *multi) {
	bootstrap = fs.String("bootstrap-file", "", "")
	hook = fs.String("start-hook-file", "", "")
	model = fs.String("model", "", "")
	network = fs.String("network", "", "")
	allow = fs.String("allow", "", "")
	env, repos = &multi{}, &multi{}
	fs.Var(env, "env", "")
	fs.Var(repos, "repo", "")
	fs.Var(&multi{}, "machine-label", "")
	fs.String("fallback-model", "", "")
	fs.String("agent-model", "", "")
	fs.String("agent-effort", "", "")
	fs.String("advisor", "", "")
	fs.Var(&multi{}, "stage", "")
	return
}

func projectBody(fs *flag.FlagSet, bootstrap, hook, model, network, allow *string, env, repos *multi) (map[string]any, error) {
	body := map[string]any{}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	readFile := func(p string) (string, error) {
		b, err := os.ReadFile(p)
		return string(b), err
	}
	if set["bootstrap-file"] {
		s, err := readFile(*bootstrap)
		if err != nil {
			return nil, err
		}
		body["bootstrap"] = s
	}
	if set["start-hook-file"] {
		s, err := readFile(*hook)
		if err != nil {
			return nil, err
		}
		body["start_hook"] = s
	}
	if set["model"] {
		body["default_model"] = *model
	}
	if set["network"] {
		body["network"] = *network
	}
	if set["fallback-model"] {
		body["fallback_model"] = fs.Lookup("fallback-model").Value.String()
	}
	if set["agent-model"] {
		body["default_agent_model"] = fs.Lookup("agent-model").Value.String()
	}
	if set["agent-effort"] {
		if err := needLevel(4, "effort for the agent model"); err != nil {
			return nil, err
		}
		body["default_agent_effort"] = fs.Lookup("agent-effort").Value.String()
	}
	if set["advisor"] { // (the advisor slot's model alone: a model id, or off)
		v := fs.Lookup("advisor").Value.String()
		if v == "default" { // (a server below level 3 has a default one, asked for with "")
			if have, err := serverLevel(); err != nil {
				return nil, err
			} else if have > 0 && have < 3 {
				v = ""
			}
		}
		body["advisor"] = v
	}
	if set["stage"] {
		if err := needLevel(3, "stage agents"); err != nil {
			return nil, err
		}
		stages := map[string]any{}
		for _, s := range *fs.Lookup("stage").Value.(*multi) {
			name, v, ok := strings.Cut(s, "=")
			if !ok || v == "" || !slices.Contains(store.StageNames, name) {
				return nil, fmt.Errorf("--stage wants SLOT=MODEL[:EFFORT] or SLOT=none (slots: %s), got %q", strings.Join(store.StageNames, ", "), s)
			}
			model, effort, err := stageValue(v)
			if err != nil {
				return nil, err
			}
			stages[name] = map[string]string{"model": model, "effort": effort}
		}
		body["stages"] = stages
	}
	if set["machine-label"] {
		body["machine_labels"] = []string(*fs.Lookup("machine-label").Value.(*multi))
	}
	if set["allow"] {
		var list []string
		for _, a := range strings.Split(*allow, ",") {
			if a = strings.TrimSpace(a); a != "" {
				list = append(list, a)
			}
		}
		body["allow"] = list
	}
	if len(*env) > 0 {
		m := map[string]string{}
		for _, kv := range *env {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				return nil, fmt.Errorf("--env wants K=V, got %q", kv)
			}
			m[k] = v
		}
		body["env"] = m
	}
	if len(*repos) > 0 {
		var list []map[string]string
		for _, r := range *repos {
			list = append(list, repoArg(r))
		}
		body["repos"] = list
	}
	return body, nil
}

// stageValue reads --stage's MODEL[:EFFORT]. A model's own id may end in ":high" as well
// (OpenRouter's variants), so the server's list decides what the whole of it names.
func stageValue(v string) (model, effort string, err error) {
	if v == "none" || v == "off" {
		return "", "", nil
	}
	i := strings.LastIndex(v, ":")
	if i < 0 {
		return v, "", nil
	}
	var ms []struct {
		ID string `json:"id"`
	}
	if err := call("GET", "/models", nil, &ms); err != nil {
		return "", "", err
	}
	for _, m := range ms {
		if m.ID == v {
			return v, "", nil
		}
	}
	return v[:i], v[i+1:], nil
}

// repoArg reads --repo [name=]url[#branch]: "#branch" sets the branch the project works on
// (an empty one, "url#", the default branch); without "#" it's left as it was (keepRepos).
func repoArg(r string) map[string]string {
	name, url, ok := strings.Cut(r, "=")
	if !ok || strings.Contains(name, "/") || strings.Contains(name, ":") { // (a bare URL, which may hold "=")
		name, url = "", r
	}
	out := map[string]string{"url": url}
	if u, b, ok := strings.Cut(url, "#"); ok {
		out["url"], out["branch"] = u, b
	}
	if name == "" {
		name = strings.TrimSuffix(filepath.Base(out["url"]), ".git")
	}
	out["name"] = name
	return out
}

// keepRepos carries what --repo doesn't give over from the project's repositories with the
// same name and URL: its connection (GitHub/GitLab: without it the server clones with no
// credentials), and its branch unless "#branch" set one.
func keepRepos(list []map[string]string, current []any) {
	for _, r := range list {
		for _, c := range current {
			m, _ := c.(map[string]any)
			if m == nil || m["name"] != r["name"] || m["url"] != r["url"] {
				continue
			}
			if conn, _ := m["conn"].(string); conn != "" {
				r["conn"] = conn
			}
			if _, given := r["branch"]; !given {
				if b, _ := m["branch"].(string); b != "" {
					r["branch"] = b
				}
			}
		}
	}
}

func projectCmd(args []string) error {
	if err := flaglessSub("project", &args, "rm", "list", "show", "resync", "cache-clear"); err != nil {
		return err
	}
	if len(args) == 0 {
		return usagef("usage: swbctl project create|list|show|set|secret|registry-login|build|resync|cache-clear|rm|mcp")
	}
	sub, args := args[0], args[1:]
	switch sub {
	case "mcp":
		return projectMcpCmd(args)
	case "rm":
		if err := need(args, 1, "project rm <id>   (deletes it with everything in it)"); err != nil {
			return err
		}
		return call("DELETE", "/projects/"+args[0], nil, nil)
	case "create", "set":
		fs := flag.NewFlagSet("project", flag.ContinueOnError)
		b, h, m, n, a, env, repos := projectFlags(fs)
		pos, err := parse(fs, args)
		if err != nil {
			return err
		}
		if err := need(pos, 1, "project "+sub+" <name|id> [flags]"); err != nil {
			return err
		}
		body, err := projectBody(fs, b, h, m, n, a, env, repos)
		if err != nil {
			return err
		}
		var p map[string]any
		if sub == "create" {
			body["name"] = strings.Join(pos, " ")
			if err := call("POST", "/projects", body, &p); err != nil {
				return err
			}
			fmt.Fprintln(cmdOut, p["id"])
			return nil
		}
		if list, ok := body["repos"].([]map[string]string); ok {
			var cur map[string]any
			if err := call("GET", "/projects/"+pos[0], nil, &cur); err != nil {
				return err
			}
			cur2, _ := cur["repos"].([]any)
			keepRepos(list, cur2)
		}
		if err := call("PATCH", "/projects/"+pos[0], body, &p); err != nil {
			return err
		}
		fmt.Fprintln(cmdOut, "updated", p["id"])
		return nil
	case "list":
		var ps []map[string]any
		if err := call("GET", "/projects", nil, &ps); err != nil {
			return err
		}
		nameW := colWidth(24, ps, func(p map[string]any) any { return p["name"] })
		for _, p := range ps {
			fmt.Fprintf(cmdOut, "%v  %-*v  model=%v  network=%v  image=%v\n", p["id"], nameW, p["name"], p["default_model"], p["network"], p["build_status"])
		}
		return nil
	case "show":
		if err := need(args, 1, "project show <id>"); err != nil {
			return err
		}
		var r map[string]any
		if err := call("GET", "/projects/"+args[0], nil, &r); err != nil {
			return err
		}
		printJSON(r)
		return nil
	case "secret":
		fs := flag.NewFlagSet("secret", flag.ContinueOnError)
		scope := fs.String("scope", "chat", "")
		valueStdin := fs.Bool("value-stdin", false, "read the value from all of stdin (several lines are fine)")
		pos, err := parse(fs, args)
		if err != nil {
			return err
		}
		if err := need(pos, 2, "project secret <id> <NAME> [--value-stdin] [--scope chat|start|build]"); err != nil {
			return err
		}
		if len(pos) > 3 {
			return usagef("usage: swbctl project secret <id> <NAME> [--value-stdin] [--scope chat|start|build]")
		}
		given := ""
		if len(pos) == 3 { // (the value as an argument: still taken, for scripts)
			given = pos[2]
		}
		value, asked, err := secretArg("--value", given, *valueStdin, "Value of "+pos[1]+": ")
		if err != nil {
			return err
		}
		if !asked || value == "" {
			return usagef("no value for %s: run it on a terminal to be asked, or pass it on stdin with --value-stdin", pos[1])
		}
		return call("PUT", "/projects/"+pos[0]+"/secrets/"+pos[1], map[string]string{"value": value, "scope": *scope}, nil)
	case "registry-login":
		return projectRegistryLogin(args)
	case "resync":
		return projectResync(args)
	case "cache-clear":
		if err := need(args, 1, "project cache-clear <id>"); err != nil {
			return err
		}
		if err := call("DELETE", "/projects/"+args[0]+"/cache", nil, nil); err != nil {
			return err
		}
		fmt.Fprintln(cmdOut, "package caches emptied")
		return nil
	case "build":
		fs := flag.NewFlagSet("build", flag.ContinueOnError)
		force := fs.Bool("force", false, "")
		pos, err := parse(fs, args)
		if err != nil {
			return err
		}
		if err := need(pos, 1, "project build <id> [--force]"); err != nil {
			return err
		}
		q := ""
		if *force {
			q = "?force=1"
		}
		since := lastEventID(pos[0])
		var r map[string]string
		if err := call("POST", "/projects/"+pos[0]+"/build"+q, nil, &r); err != nil {
			return err
		}
		if r["status"] == "ready" {
			fmt.Fprintln(cmdOut, "image ready (up to date, nothing to build)")
			return nil
		}
		return followBuild(pos[0], since)
	}
	return usagef("unknown project command %q", sub)
}

// projectResync checks and repairs the server's shared copy of one repository, or of all.
func projectResync(args []string) error {
	if len(args) != 1 && len(args) != 2 {
		return usagef("usage: swbctl project resync <id> [<repository>]")
	}
	names := args[1:]
	if len(names) == 0 {
		var r struct {
			Mirrors map[string]any `json:"repo_mirrors"`
		}
		if err := call("GET", "/projects/"+args[0], nil, &r); err != nil {
			return err
		}
		if r.Mirrors == nil {
			return errors.New("this server is too old for resync: update it first")
		}
		names = slices.Sorted(maps.Keys(r.Mirrors))
		if len(names) == 0 {
			fmt.Fprintln(cmdOut, "no shared copies yet: they're made when the project's first agent starts")
			return nil
		}
	}
	long := *httpClient
	long.Timeout = 25 * time.Minute // (the server gives up after 20)
	httpClient = &long
	failed := 0
	for _, name := range names {
		var s struct {
			State, Message string
			Problems       []string
		}
		if err := call("POST", "/projects/"+args[0]+"/repos/"+url.PathEscape(name)+"/resync", nil, &s); err != nil {
			if len(names) == 1 {
				return err
			}
			failed++
			fmt.Fprintf(cmdOut, "%s: failed: %v\n", name, err)
			continue
		}
		if s.Message != "" {
			s.State += " (" + s.Message + ")"
		}
		fmt.Fprintf(cmdOut, "%s: %s\n", name, s.State)
		for _, p := range s.Problems {
			fmt.Fprintf(cmdOut, "  problem: %s\n", p)
		}
		if len(s.Problems) > 0 {
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d repositories weren't resynced everywhere", failed, len(names))
	}
	return nil
}

const registryLoginUsage = "project registry-login <id> [<host> --username U [--password-stdin] | rm <host>]"

// projectRegistryLogin lists, sets or removes a project's registry logins (the image cache's:
// what it pulls with them is cached for the project's chats).
func projectRegistryLogin(args []string) error {
	fs := flag.NewFlagSet("registry-login", flag.ContinueOnError)
	username := fs.String("username", "", "the registry account (_json_key for a Google service account's key file)")
	passwordStdin := fs.Bool("password-stdin", false, "read the password or token from all of stdin (a key file's several lines are fine)")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if err := need(pos, 1, registryLoginUsage); err != nil {
		return err
	}
	logins := "/projects/" + url.PathEscape(pos[0]) + "/registry-logins"
	switch {
	case len(pos) == 1:
		var ls []map[string]any
		if err := call("GET", logins, nil, &ls); err != nil {
			return err
		}
		if len(ls) == 0 {
			fmt.Fprintln(cmdOut, "no registry logins")
		}
		for _, l := range ls {
			fmt.Fprintf(cmdOut, "%v  %v\n", l["host"], l["username"])
		}
		return nil
	case pos[1] == "rm" && len(pos) == 3:
		if err := call("DELETE", logins+"/"+url.PathEscape(pos[2]), nil, nil); err != nil {
			return err
		}
		fmt.Fprintln(cmdOut, "registry login removed")
		return nil
	case len(pos) != 2 || pos[1] == "rm":
		return usagef("usage: swbctl %s", registryLoginUsage)
	case *username == "":
		return usagef("--username is needed (_json_key with a Google service account's key file)")
	}
	password, asked, err := secretArg("--password", "", *passwordStdin, "Password or token for "+pos[1]+": ")
	if err != nil {
		return err
	}
	if !asked || password == "" {
		return usagef("no password for %s: run it on a terminal to be asked, or pass it on stdin with --password-stdin", pos[1])
	}
	var out map[string]any
	if err := call("PUT", logins+"/"+url.PathEscape(pos[1]), map[string]string{"username": *username, "password": password}, &out); err != nil {
		return err
	}
	fmt.Fprintln(cmdOut, "registry login set for", out["host"])
	return nil
}

// imageState is what a project says of its image.
type imageState struct {
	Image  string `json:"image"`
	Status string `json:"build_status"`
	Reason string `json:"build_reason"`
}

func projectImage(projectID string) (imageState, error) {
	var r struct {
		Project imageState `json:"project"`
	}
	err := call("GET", "/projects/"+projectID, nil, &r)
	return r.Project, err
}

// followBuild prints a build as it goes, and returns an error unless its image is ready.
func followBuild(projectID string, since int64) error {
	resp, err := stream(projectID, since)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	deadline := time.Now().Add(2 * time.Second)
	skipped := false // a failure that wasn't the saved script's
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data: ") {
			if (skipped || time.Now().After(deadline)) && strings.HasPrefix(line, ": ping") {
				p, err := projectImage(projectID)
				switch {
				case err != nil:
				case p.Status == "ready":
					fmt.Fprintln(cmdOut, "image ready:", p.Image)
					return nil
				case skipped && p.Status == "failed": // (only then: before, it may be an older build's)
					return fmt.Errorf("image build failed: see swbctl project show %s", projectID)
				case skipped && p.Reason == "no_machine":
					return errors.New("image not built: no machine is online")
				}
			}
			continue
		}
		var e event
		if json.Unmarshal([]byte(line[6:]), &e) != nil {
			continue
		}
		render(e, true)
		if e.Type == "build" {
			var p map[string]any
			_ = json.Unmarshal(e.Payload, &p)
			switch p["status"] {
			case "ready":
				return nil
			case "failed":
				// another script's failure (one replaced meanwhile, a chat's proposal) leaves the project's status alone
				if cur, err := projectImage(projectID); err == nil && cur.Status != "failed" {
					skipped = true
					fmt.Fprintln(cmdOut, "that was another script's build: still following the project's")
					continue
				}
				if why, _ := p["error"].(string); why != "" {
					return fmt.Errorf("image build failed: %s", why)
				}
				return errors.New("image build failed")
			}
		}
	}
	if err = sc.Err(); err == nil {
		err = io.EOF
	}
	return fmt.Errorf("lost the server's event stream before the image build ended (%w): see swbctl project show %s", err, projectID)
}
