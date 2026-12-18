package cli

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// `swbctl mail`: lists with --limit/--offset, prints one message whole, and refuses bad flags.
func TestMailCommand(t *testing.T) {
	var queries []string
	fakeServer(t, "", `{"version":"1.0.0","api":2,"api_min":1}`, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/threads/t1/mail":
			queries = append(queries, r.URL.RawQuery)
			if r.URL.Query().Get("offset") == "0" {
				fmt.Fprint(w, `[{"id":2,"kind":"report","from_thread":"t2","bytes":64000,"created":1700000000000},{"id":1,"kind":"user","from_thread":"user","bytes":10,"created":1700000000000}]`)
			} else {
				fmt.Fprint(w, `[{"id":0,"kind":"report","from_thread":"t2","bytes":5,"created":1700000000000}]`)
			}
		case r.URL.Path == "/api/v1/threads/t1/mail/2":
			fmt.Fprint(w, `{"id":2,"from_thread":"t2","kind":"report","created":1700000000000,"bytes":64000,"run_line":"ran: tests passed","body":"LONG-START\nfull body"}`)
		default:
			http.Error(w, `{"error":"not found"}`, 404)
		}
	})
	var out bytes.Buffer
	old := cmdOut
	cmdOut = &out
	t.Cleanup(func() { cmdOut = old })
	if err := mailCmd([]string{"t1"}); err != nil {
		t.Fatal(err)
	}
	if len(queries) != 1 || queries[0] != "limit=50&offset=0" {
		t.Errorf("list query: %v", queries)
	}
	if s := out.String(); !strings.Contains(s, "#2\treport\tfrom t2\t64000 bytes") || !strings.Contains(s, "#1\tuser") {
		t.Errorf("list output: %q", s)
	}
	out.Reset()
	if err := mailCmd([]string{"t1", "--limit", "1", "--offset", "1"}); err != nil {
		t.Fatal(err)
	}
	if len(queries) != 2 || queries[1] != "limit=1&offset=1" {
		t.Errorf("paged query: %v", queries)
	}
	if s := out.String(); !strings.Contains(s, "more: swbctl mail t1 --limit 1 --offset 2") {
		t.Errorf("no more hint: %q", s)
	}
	out.Reset()
	if err := mailCmd([]string{"t1", "2"}); err != nil {
		t.Fatal(err)
	}
	if s := out.String(); !strings.Contains(s, "mail #2 from t2 (report, 64000 bytes") || !strings.Contains(s, "Switchboard's run line: ran: tests passed") || !strings.Contains(s, "LONG-START\nfull body") {
		t.Errorf("single output: %q", s)
	}
	// usage errors
	for _, args := range [][]string{
		{}, {"t1", "2", "3"}, {"t1", "--limit", "0"}, {"t1", "--limit", "201"}, {"t1", "--offset", "-1"},
		{"t1", "2", "--limit", "5"},
	} {
		var ue *usageError
		if err := mailCmd(args); !errors.As(err, &ue) {
			t.Errorf("%v: want usage error, got %v", args, err)
		}
	}
}
