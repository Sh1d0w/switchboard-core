package cli

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// swbctl project build exits with the build's outcome: 0 only once the image is ready.
func TestProjectBuildExitCode(t *testing.T) {
	const (
		building = `data: {"type":"build","payload":{"status":"building"}}`
		ready    = `data: {"type":"build","payload":{"status":"ready","hash":"abc123"}}`
		failed   = `data: {"type":"build","payload":{"status":"failed","error":"exit status 7"}}`
		ping     = `: ping`
		another  = "that was another script's build"
	)
	for _, c := range []struct {
		name     string
		upToDate bool
		projects []string // GET /projects/p1, answer by answer ("": an error)
		stream   []string
		code     int
		stdout   string
		stderr   string
	}{
		{"ready", false, nil, []string{building, ready}, ExitOK, "image build: ready abc123", ""},
		{"up to date", true, nil, nil, ExitOK, "image ready (up to date, nothing to build)\n", ""},
		{"failed", false, []string{`{"build_status":"failed"}`}, []string{building, failed},
			ExitFailed, "image build: failed  exit status 7", "error: image build failed: exit status 7\n"},
		{"failed without a reason", false, []string{`{"build_status":"failed"}`}, []string{`data: {"type":"build","payload":{"status":"failed"}}`},
			ExitFailed, "image build: failed", "error: image build failed\n"},
		{"failed, the project can't be read", false, []string{""}, []string{building, failed},
			ExitFailed, "image build: failed", "error: image build failed: exit status 7\n"},
		{"stream ends mid-build", false, nil, []string{building},
			ExitFailed, "image build: building", "error: lost the server's event stream before the image build ended (EOF): see swbctl project show p1\n"},
		{"replaced script failed, then ready", false, []string{`{"build_status":"none"}`}, []string{failed, building, ready},
			ExitOK, "image build: ready abc123", ""},
		{"replaced script failed, then failed", false, []string{`{"build_status":"building"}`, `{"build_status":"failed"}`}, []string{failed, building, failed},
			ExitFailed, another, "error: image build failed: exit status 7\n"},
		{"replaced script failed, then the stream ends", false, []string{`{"build_status":"building"}`}, []string{failed},
			ExitFailed, another, "error: lost the server's event stream before the image build ended (EOF): see swbctl project show p1\n"},
		{"replaced script failed, ready while quiet", false, []string{`{"build_status":"building"}`, `{"build_status":"ready","image":"img:1"}`}, []string{failed, ping},
			ExitOK, "image ready: img:1\n", ""},
		{"replaced script failed, failed while quiet", false, []string{`{"build_status":"building"}`, `{"build_status":"failed"}`}, []string{failed, ping},
			ExitFailed, another, "error: image build failed: see swbctl project show p1\n"},
		{"replaced script failed, then no machine", false, []string{`{"build_status":"none"}`, `{"build_status":"none","build_reason":"no_machine"}`}, []string{failed, ping},
			ExitFailed, another, "error: image not built: no machine is online\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			projects := c.projects // (requests come one at a time)
			fakeServer(t, "1-2", `{}`, func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /api/v1/projects/p1/last_event":
					fmt.Fprint(w, `{"id":4}`)
				case "POST /api/v1/projects/p1/build":
					if c.upToDate {
						fmt.Fprint(w, `{"status":"ready"}`)
						return
					}
					fmt.Fprint(w, `{"status":"building"}`)
				case "GET /api/v1/projects/p1":
					if len(projects) == 0 || projects[0] == "" {
						http.Error(w, `{"error":"boom"}`, http.StatusInternalServerError)
						return
					}
					fmt.Fprintf(w, `{"project":%s}`, projects[0])
					projects = projects[1:]
				case "GET /api/v1/stream":
					for _, l := range c.stream {
						fmt.Fprintf(w, "%s\n\n", l)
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
