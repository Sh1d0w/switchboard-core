package cli

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"strings"
)

func memoryCmd(args []string) error {
	if len(args) > 0 && (args[0] == "tidy" || args[0] == "revert") {
		return memoryCommand(args[0], args[1:])
	}
	if err := noFlagsIn("memory", &args); err != nil {
		return err
	}
	if err := need(args, 1, "memory <project-id> [path]"); err != nil {
		return err
	}
	if len(args) == 1 {
		var files []string
		if err := call("GET", "/projects/"+args[0]+"/memory", nil, &files); err != nil {
			return err
		}
		fmt.Fprintln(cmdOut, strings.Join(files, "\n"))
		return nil
	}
	var m map[string]string
	if err := call("GET", "/projects/"+args[0]+"/memory/"+args[1], nil, &m); err != nil {
		return err
	}
	fmt.Fprint(cmdOut, m["content"])
	return nil
}

// memoryCommand is `swbctl memory tidy <project> [--wait]` and
// `swbctl memory revert <project> <commit>...`.
func memoryCommand(sub string, args []string) error {
	fs := flag.NewFlagSet("memory "+sub, flag.ContinueOnError)
	waitFlag := fs.Bool("wait", false, "follow the tidy until it reports (tidy)")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	wait := *waitFlag
	if wait && sub == "revert" {
		return usagef("usage: swbctl memory revert <project-id> <commit>...   (--wait is for tidy)")
	}
	if sub == "revert" {
		if err := need(pos, 2, "memory revert <project-id> <commit>..."); err != nil {
			return err
		}
		var r map[string]string
		if err := call("POST", "/projects/"+pos[0]+"/memory/revert", map[string]any{"commits": pos[1:]}, &r); err != nil {
			return err
		}
		fmt.Fprintln(cmdOut, "reverted in", r["commit"])
		return nil
	}
	if err := need(pos, 1, "memory tidy <project-id> [--wait]"); err != nil {
		return err
	}
	since := lastEventID(pos[0])
	var t map[string]any
	if err := call("POST", "/projects/"+pos[0]+"/memory-tidy", nil, &t); err != nil {
		return err
	}
	child := fmt.Sprint(t["id"])
	fmt.Fprintln(cmdOut, child)
	if !wait {
		return nil
	}
	// the helper's work, until its memory_tidied line reaches the main chat
	resp, err := stream(pos[0], since)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		line := sc.Text()
		var e event
		if !strings.HasPrefix(line, "data: ") || json.Unmarshal([]byte(line[6:]), &e) != nil {
			continue
		}
		var p map[string]any
		_ = json.Unmarshal(e.Payload, &p)
		if e.ThreadID == child {
			render(e, true)
			if st := fmt.Sprint(p["status"]); e.Type == "status" && (st == "error" || st == "stopped") {
				return fmt.Errorf("the memory tidy %s: %s (see swbctl log %s)", child, st, child)
			}
		}
		if e.Type == "memory_tidied" && fmt.Sprint(p["child"]) == child {
			render(e, false)
			if p["diff"] != nil {
				fmt.Fprintln(cmdOut, p["diff"])
			}
			return nil
		}
	}
	return sc.Err()
}
