package cli

import (
	"fmt"
	"time"
)

// mailCmd lists a chat's stored messages and reports (received and sent), or prints one in
// full: a long report stays whole on the server after its sender ends or is archived.
func mailCmd(args []string) error {
	if err := noFlagsIn("mail", &args); err != nil {
		return err
	}
	if err := need(args, 1, "mail <chat-id> [<mail-id>]"); err != nil {
		return err
	}
	if len(args) == 1 {
		var list []map[string]any
		if err := call("GET", "/threads/"+args[0]+"/mail", nil, &list); err != nil {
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
		}
		return nil
	}
	if err := need(args, 2, "mail <chat-id> [<mail-id>]"); err != nil {
		return err
	}
	if len(args) > 2 {
		return usagef("usage: swbctl mail <chat-id> [<mail-id>]")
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
	if err := call("GET", "/threads/"+args[0]+"/mail/"+args[1], nil, &m); err != nil {
		return err
	}
	fmt.Fprintf(cmdOut, "mail #%d from %s (%s, %d bytes, %s):\n", m.ID, m.FromThread, m.Kind, m.Bytes, time.UnixMilli(m.Created).Format("2006-01-02 15:04"))
	if m.RunLine != "" {
		fmt.Fprintf(cmdOut, "Switchboard's run line: %s\n", m.RunLine)
	}
	fmt.Fprintln(cmdOut, m.Body)
	return nil
}
