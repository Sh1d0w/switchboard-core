package cli

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// swbctl project build exits with the build's outcome: 0 only once the image is ready.
func TestProjectBuildExitCode(t *testing.T) {
	const building = `{"type":"build","payload":{"status":"building"}}`
	for _, c := range []struct {
		name   string
		answer string // to POST /build
		status string // the project's build_status when a build failed
		events []string
		code   int
		stdout string
		stderr string
	}{
		{"ready", `{"status":"building"}`, "", []string{building, `{"type":"build","payload":{"status":"ready","hash":"abc123"}}`},
			ExitOK, "image build: ready abc123", ""},
		{"up to date", `{"status":"ready"}`, "", nil,
			ExitOK, "image ready (up to date, nothing to build)\n", ""},
		{"failed", `{"status":"building"}`, "failed", []string{building, `{"type":"build","payload":{"status":"failed","error":"exit status 7"}}`},
			ExitFailed, "image build: failed  exit status 7", "error: image build failed: exit status 7\n"},
		{"failed without a reason", `{"status":"building"}`, "failed", []string{`{"type":"build","payload":{"status":"failed"}}`},
			ExitFailed, "image build: failed", "error: image build failed\n"},
		{"a replaced script's failure, then ready", `{"status":"building"}`, "none", []string{`{"type":"build","payload":{"status":"failed","error":"exit status 7"}}`,
			building, `{"type":"build","payload":{"status":"ready","hash":"abc123"}}`},
			ExitOK, "image build: ready abc123", ""},
		{"stream ends mid-build", `{"status":"building"}`, "", []string{building},
			ExitFailed, "image build: building", "error: lost the server's event stream before the image build ended (EOF): see swbctl project show p1\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fakeServer(t, "1-2", `{}`, func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /api/v1/projects/p1/last_event":
					fmt.Fprint(w, `{"id":4}`)
				case "POST /api/v1/projects/p1/build":
					fmt.Fprint(w, c.answer)
				case "GET /api/v1/projects/p1":
					fmt.Fprintf(w, `{"project":{"build_status":%q}}`, c.status)
				case "GET /api/v1/stream":
					for _, e := range c.events {
						fmt.Fprintf(w, "data: %s\n\n", e)
					}
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
				}
			})
			code, stdout, stderr := runMain(t, "project", "build", "p1")
			if code != c.code {
				t.Errorf("exit %d, want %d", code, c.code)
			}
			if !strings.Contains(stdout, c.stdout) {
				t.Errorf("stdout %q, want %q in it", stdout, c.stdout)
			}
			if stderr != c.stderr {
				t.Errorf("stderr %q, want %q", stderr, c.stderr)
			}
		})
	}
}
