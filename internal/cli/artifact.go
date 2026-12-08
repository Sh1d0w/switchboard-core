package cli

import (
	"fmt"
	"net/url"
	"strings"
)

func artifactsCmd(args []string) error {
	if err := noFlagsIn("artifacts", &args); err != nil {
		return err
	}
	if err := need(args, 1, "artifacts <project-id> [words]"); err != nil {
		return err
	}
	path := "/projects/" + args[0] + "/artifacts"
	if len(args) > 1 {
		path += "?q=" + url.QueryEscape(strings.Join(args[1:], " "))
	}
	var as []map[string]any
	if err := call("GET", path, nil, &as); err != nil {
		return err
	}
	for _, a := range as {
		snip, _ := a["snippet"].(string)
		fmt.Fprintf(cmdOut, "%v  v%v  [%v]  %v  %s\n", a["id"], a["version"], a["kind"], a["title"], snip)
	}
	return nil
}

func artifactCmd(args []string) error {
	if err := noFlagsIn("artifact", &args); err != nil {
		return err
	}
	if err := need(args, 1, "artifact <id>"); err != nil {
		return err
	}
	if args[0] == "rm" {
		if err := need(args, 2, "artifact rm <id>..."); err != nil {
			return err
		}
		for _, id := range args[1:] {
			if err := call("DELETE", "/artifacts/"+id, nil, nil); err != nil {
				return fmt.Errorf("%s: %w", id, err)
			}
			fmt.Fprintln(cmdOut, "deleted", id)
		}
		return nil
	}
	var a map[string]any
	if err := call("GET", "/artifacts/"+args[0], nil, &a); err != nil {
		return err
	}
	fmt.Fprintf(cmdOut, "# %v (v%v, %v, by %v)\n\n%v\n", a["title"], a["version"], a["kind"], a["author"], a["content"])
	return nil
}
