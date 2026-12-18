package cli

import (
	"flag"
	"fmt"
	"time"
)

// mailCmd lists a chat's stored messages and reports (received and sent), or prints one in
// full: a long report stays whole on the server after its sender ends or is archived.
func mailCmd(args []string) error {
	fs := flag.NewFlagSet("mail", flag.ContinueOnError)
	limit := fs.Int("limit", 50, "")
	offset := fs.Int("offset", 0, "")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	usage := "mail <chat-id> [<mail-id>] [--limit N] [--offset N]"
	if err := need(pos, 1, usage); err != nil {
		return err
	}
	if len(pos) > 2 {
		return usagef("usage: swbctl %s", usage)
	}
	if len(pos) == 1 {
		if *limit < 1 || *limit > 200 {
			return usagef("--limit must be 1 to 200")
		}
		if *offset < 0 {
			return usagef("--offset must be a non-negative number")
		}
		var list []map[string]any
		path := fmt.Sprintf("/threads/%s/mail?limit=%d&offset=%d", pos[0], *limit, *offset)
		if err := call("GET", path, nil, &list); err != nil {
			return err
		}
		for _, m := range list {
			when := ""
			if c, ok := m["created"].(float64); ok && c > 0 {
				when = time.UnixMilli(int64(c)).Format("2006-01-02 15:04")
			}
			fmt.Fprintf(cmdOut, "#%v\t%v\tfrom %v\t%v bytes\t%v\n", m["id"], m["kind"], m["from_thread"], m["bytes"], when)
		}
		if len(list) == 0 {
			fmt.Fprintln(cmdOut, "no stored mail in this chat")
		} else if len(list) == *limit {
			fmt.Fprintf(cmdOut, "more: swbctl mail %s --limit %d --offset %d\n", pos[0], *limit, *offset+*limit)
		}
		return nil
	}
	if *limit != 50 || *offset != 0 {
		return usagef("--limit and --offset list mail; swbctl mail <chat-id> <mail-id> prints one message whole")
	}
	var m struct {
		ID         int64  `json:"id"`
		FromThread string `json:"from_thread"`
		Kind       string `json:"kind"`
		Created    int64  `json:"created"`
		Bytes      int    `json:"bytes"`
		RunLine    string `json:"run_line"`
		Body       string `json:"body"`
	}
	if err := call("GET", "/threads/"+pos[0]+"/mail/"+pos[1], nil, &m); err != nil {
		return err
	}
	fmt.Fprintf(cmdOut, "mail #%d from %s (%s, %d bytes, %s):\n", m.ID, m.FromThread, m.Kind, m.Bytes, time.UnixMilli(m.Created).Format("2006-01-02 15:04"))
	if m.RunLine != "" {
		fmt.Fprintf(cmdOut, "Switchboard's run line: %s\n", m.RunLine)
	}
	fmt.Fprintln(cmdOut, m.Body)
	return nil
}
