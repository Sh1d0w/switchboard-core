package cli

import (
	"flag"
	"fmt"
	"net/url"
	"os"
	"strings"
)

// skillName is a skill's name as the API takes it: the "/" it's run with is optional.
func skillName(s string) string { return url.PathEscape(strings.TrimPrefix(s, "/")) }

func skillsCmd(args []string) error {
	if err := noFlagsIn("skills", &args); err != nil {
		return err
	}
	if err := need(args, 1, "skills <project-id> [name]"); err != nil {
		return err
	}
	if len(args) == 1 {
		var xs []map[string]any
		if err := call("GET", "/projects/"+args[0]+"/skills", nil, &xs); err != nil {
			return err
		}
		for _, x := range xs {
			note := ""
			if x["shadowed"] == true {
				note = " (replaced by the project's)"
			}
			fmt.Fprintf(cmdOut, "/%-24v %-8v %v%s\n", x["name"], x["source"], x["description"], note)
		}
		return nil
	}
	var x map[string]any
	if err := call("GET", "/projects/"+args[0]+"/skills/"+skillName(args[1]), nil, &x); err != nil {
		return err
	}
	fmt.Fprintf(cmdOut, "/%v (%v): %v\n", x["name"], x["source"], x["description"])
	if a, _ := x["arguments"].(string); a != "" {
		fmt.Fprintf(cmdOut, "arguments: %s\n", a)
	}
	if o, _ := x["origin"].(string); o != "" {
		fmt.Fprintf(cmdOut, "from: %s\n", o)
	}
	printSkillFiles(x["files"])
	fmt.Fprintf(cmdOut, "\n%v", x["body"])
	return nil
}

func skillCmd(args []string) error {
	name := "skill"
	if len(args) > 0 {
		name += " " + args[0]
	}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	yes := fs.Bool("yes", false, "import: install without asking")
	args, err := parse(fs, args)
	if err != nil {
		return err
	}
	if *yes && (len(args) == 0 || args[0] != "import") {
		return usagef("usage: swbctl skill import <project-id> <github-url> [--yes]   (--yes is for import)")
	}
	if *yes {
		args = append(args, "--yes") // (import's form below)
	}
	if len(args) == 3 && args[0] == "rm" {
		return call("DELETE", "/projects/"+args[1]+"/skills/"+skillName(args[2]), nil, nil)
	}
	if len(args) == 4 && args[0] == "file" {
		return skillFile(args[1], args[2], args[3])
	}
	if (len(args) == 3 || len(args) == 4 && args[3] == "--yes") && args[0] == "import" {
		return skillImport(args[1], args[2], len(args) == 4)
	}
	if len(args) != 4 || args[0] != "save" {
		return usagef("usage: swbctl skill save <project-id> <name> <file.md> | skill rm <project-id> <name> | skill import <project-id> <github-url> [--yes] | skill file <project-id> <name> <path>")
	}
	b, err := os.ReadFile(args[3])
	if err != nil {
		return err
	}
	// the server reads the frontmatter (and checks it names this skill)
	return call("PUT", "/projects/"+args[1]+"/skills/"+skillName(args[2]), map[string]string{"content": string(b)}, nil)
}

// printSkillFiles lists a skill's (or an import's) files: path, size, scripts marked.
func printSkillFiles(v any) {
	fs, _ := v.([]any)
	if len(fs) == 0 {
		return
	}
	fmt.Fprintf(cmdOut, "files:\n")
	for _, f := range fs {
		m, _ := f.(map[string]any)
		note := ""
		if m["exec"] == true {
			note = "  (script)"
		} else if m["text"] != true {
			note = "  (data)"
		}
		path, _ := m["path"].(string)
		size, _ := m["size"].(float64)
		fmt.Fprintf(cmdOut, "  %-48s %9.0f B%s\n", visible(path), size, note)
	}
}

// skillFile prints one of a skill's files as it is.
func skillFile(pid, name, rel string) error {
	parts := strings.Split(rel, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	body, err := callRaw("GET", "/projects/"+pid+"/skills/"+skillName(name)+"/files/"+strings.Join(parts, "/"))
	if err != nil {
		return err
	}
	_, err = cmdOut.Write(body)
	return err
}

// findingLines: what the automatic checks found in a skill from elsewhere, one line each.
func findingLines(fs []any, more int) []string {
	if len(fs) == 0 {
		return []string{"automatic checks: nothing matched (known patterns only: read it anyway)"}
	}
	out := []string{fmt.Sprintf("automatic checks found %d things to look at (patterns: a match can be harmless):", len(fs)+more)}
	for _, f := range fs {
		m, _ := f.(map[string]any)
		str := func(k string) string { v, _ := m[k].(string); return visible(v) }
		at := str("file")
		if l, _ := m["line"].(float64); l > 0 {
			at += fmt.Sprintf(":%.0f", l)
		}
		out = append(out, fmt.Sprintf("  ! %s %s: %s", at, str("why"), str("text")))
	}
	if more > 0 {
		out = append(out, fmt.Sprintf("  …and %d more, not listed", more))
	}
	return out
}

// skillImport fetches a skill's folder from GitHub, shows what came, and installs it when
// the user says so (or with --yes).
func skillImport(pid, link string, yes bool) error {
	var imp map[string]any
	if err := call("POST", "/projects/"+pid+"/skill-imports", map[string]string{"url": link}, &imp); err != nil {
		return err
	}
	str := func(k string) string { v, _ := imp[k].(string); return visible(v) }
	fmt.Fprintf(cmdOut, "/%s: %s\nfrom: %s\n", str("name"), str("description"), str("origin"))
	if imp["exists"] == true {
		fmt.Fprintf(cmdOut, "replaces the project's skill /%s\n", str("name"))
	}
	printSkillFiles(imp["files"])
	if fs, ok := imp["findings"].([]any); ok {
		more, _ := imp["findings_more"].(float64)
		for _, l := range findingLines(fs, int(more)) {
			fmt.Fprintln(cmdOut, l)
		}
	}
	if sk, _ := imp["skipped"].([]any); len(sk) > 0 {
		fmt.Fprintf(cmdOut, "left out (hidden files): %v\n", sk)
	}
	if imp["scripts"] == true {
		fmt.Fprintf(cmdOut, "It has scripts: agents can run them in their containers when the skill says to. Read them first (swbctl skill file after installing, or on GitHub).\n")
	}
	id := str("id")
	if !yes {
		fmt.Fprintf(cmdOut, "Install it? [y/N] ")
		var ans string
		_, _ = fmt.Scanln(&ans)
		if a := strings.ToLower(strings.TrimSpace(ans)); a != "y" && a != "yes" {
			_ = call("DELETE", "/projects/"+pid+"/skill-imports/"+id, nil, nil)
			fmt.Fprintln(cmdOut, "Not installed.")
			return nil
		}
	}
	var out map[string]any
	if err := call("POST", "/projects/"+pid+"/skill-imports/"+id+"/install", nil, &out); err != nil {
		return err
	}
	fmt.Fprintf(cmdOut, "Installed /%v.\n", out["name"])
	return nil
}
