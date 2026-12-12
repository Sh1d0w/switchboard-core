package machine

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// imageDocker is a stand-in docker that keeps images by name: inspect finds what was pulled,
// tagged or built; a build prints its output (with a build secret's value) and fails when
// $STATE/fail exists.
const imageDocker = `ref() { echo "$STATE/$(echo "$1" | tr '/:@' '___')"; }
last=$(eval echo \${$#})
case "$1" in
image)
	[ "$2" = inspect ] || exit 0
	[ -f "$(ref "$last")" ] && { echo "sha256:$(echo "$last" | cksum | cut -d' ' -f1)"; exit 0; }
	echo "Error: No such image: $last" >&2; exit 1;;
pull) touch "$(ref "$2")"; echo "Status: Downloaded newer image for $2";;
tag) touch "$(ref "$3")";;
build)
	t=""; prev=""
	for a in "$@"; do [ "$prev" = "-t" ] && t="$a"; prev="$a"; done
	for a in "$@"; do case "$a" in id=*) cat "$(echo "$a" | sed 's/.*,src=//')" > "$STATE/secret-seen";; esac; done
	echo "#5 0.1 installing jq"
	echo "#5 0.2 the token is $(cat "$STATE/secret-seen" 2>/dev/null)"
	[ -f "$STATE/fail" ] && { echo "#5 ERROR: exit code 1"; exit 1; }
	touch "$(ref "$t")";;
esac`

// buildAgent is a test agent with a stand-in control plane that takes build logs (they're
// returned), and docker that keeps images (imageDocker).
func buildAgent(t *testing.T) (*Agent, string, func() []map[string]any) {
	t.Helper()
	a, log := testAgent(t)
	fakeDocker(t, log, imageDocker)
	dir := filepath.Dir(log)
	a.images.WorkDir, a.images.SecretDir = filepath.Join(dir, "work"), filepath.Join(dir, "secrets")
	var mu sync.Mutex
	var posts []map[string]any
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		m["path"] = r.URL.Path
		mu.Lock()
		posts = append(posts, m)
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(cp.Close)
	a.Server, a.Token, a.client = cp.URL, "sbm_x", cp.Client()
	_ = os.MkdirAll(a.DataDir, 0o700)
	// (a build and a pull prune in the background: they're waited for before the test's files go)
	t.Cleanup(func() {
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			b, _ := os.ReadFile(log)
			calls := string(b)
			if strings.Count(calls, "images --no-trunc") >= strings.Count(calls, "pull ") &&
				strings.Count(calls, "builder prune") >= strings.Count(calls, "build --progress") {
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	})
	return a, log, func() []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		return append([]map[string]any(nil), posts...)
	}
}

// A build command pulls the base image the control plane names, builds the project's image on
// it with the build secrets (written for the build only), streams its output as that build's
// log, and answers what it built; asked again, it has it already. A chat's start does the same
// for its image, its output the start's (no build id).
func TestBuildCommand(t *testing.T) {
	a, log, posts := buildAgent(t)
	base := &core.ImagePull{Repo: "sb/base", Digest: "sha256:" + strings.Repeat("b", 64), ID: "sha256:base", Tag: a.images.BaseTag()}
	req := &core.BuildRequest{BuildID: "0123456789abcdef", ProjectID: "pj_0123456789", Base: base,
		Image: core.ImageRequest{ProjectID: "pj_0123456789", Bootstrap: "apt-get install -y jq\n", BuildSecrets: map[string]string{"NPM_TOKEN": "tok-value"}, Mark: "0123456789abcdef"}}
	res, err := a.build(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Built || !strings.HasPrefix(res.Tag, "switchboard/p-pj_0123456789:") {
		t.Fatalf("result: %+v", res)
	}
	b, _ := os.ReadFile(log)
	calls := string(b)
	pull, build := strings.Index(calls, "pull 127.0.0.1:1/sb/base@"+base.Digest), strings.Index(calls, "build --progress=plain")
	if pull < 0 || build < 0 || pull > build {
		t.Fatalf("the base image isn't pulled before the build:\n%s", calls)
	}
	if !strings.Contains(calls, "tag 127.0.0.1:1/sb/base@"+base.Digest+" "+base.Tag) || !strings.Contains(calls, "--secret id=NPM_TOKEN,src=") {
		t.Fatalf("the base's name or the secret:\n%s", calls)
	}
	if seen, _ := os.ReadFile(filepath.Join(filepath.Dir(log), "state", "secret-seen")); string(seen) != "tok-value" {
		t.Errorf("the build read the secret as %q", seen)
	}
	if ents, _ := os.ReadDir(a.images.SecretDir); len(ents) != 0 {
		t.Errorf("the build secrets stay after the build: %v", ents)
	}
	var lines []any
	for _, p := range posts() {
		if p["path"] == "/machine/v1/p/pj_0123456789/log" && p["build_id"] == req.BuildID {
			lines = append(lines, p["lines"].([]any)...)
		}
	}
	if len(lines) < 2 || !strings.Contains(lines[0].(string), "installing jq") {
		t.Fatalf("the build's log: %v (posts %v)", lines, posts())
	}

	// again: there already, nothing built, nothing pulled
	before := len(posts())
	if res, err := a.build(t.Context(), req); err != nil || res.Built || res.Tag == "" {
		t.Fatalf("again: %+v, %v", res, err)
	}
	if b, _ := os.ReadFile(log); strings.Count(string(b), "pull ") != 1 || strings.Count(string(b), "build --progress") != 1 {
		t.Fatalf("again, it pulled or built:\n%s", b)
	}
	if len(posts()) != before {
		t.Error("a build that wasn't needed sent a log")
	}

	// a chat's start: the base is there, its image (a new mark) built on it, the log the start's
	spec := &core.ChatSpec{ThreadID: "t0123456789", ProjectID: "pj_0123456789", Base: base, Image: req.Image}
	spec.Image.Mark = "fedcba9876543210"
	img, err := a.chatImage(t.Context(), spec, a.buildLog(spec.ProjectID))
	if err != nil || !img.Built || img.Tag == res.Tag {
		t.Fatalf("the start's image: %+v, %v", img, err)
	}
	if b, _ := os.ReadFile(log); strings.Count(string(b), "pull ") != 1 || strings.Count(string(b), "build --progress") != 2 {
		t.Fatalf("the start pulled again, or didn't build:\n%s", b)
	}
	ps := posts()
	if last := ps[len(ps)-1]; last["path"] != "/machine/v1/p/pj_0123456789/log" || last["build_id"] != nil {
		t.Errorf("the start's log: %v", last)
	}

	// a failing build answers its error
	_ = os.WriteFile(filepath.Join(filepath.Dir(log), "state", "fail"), nil, 0o644)
	req.Image.Mark = "1111111111111111"
	if _, err := a.build(t.Context(), req); err == nil || !strings.Contains(err.Error(), "bootstrap build failed") {
		t.Fatalf("a failing build: %v", err)
	}
}

// A build command names only its own project's image, a base image under this build's name,
// and secrets by plain names.
func TestBuildCommandChecks(t *testing.T) {
	a, _ := testAgent(t)
	good := func() *core.BuildRequest {
		return &core.BuildRequest{BuildID: "0123456789abcdef", ProjectID: "pj_0123456789",
			Image: core.ImageRequest{ProjectID: "pj_0123456789", BuildSecrets: map[string]string{"NPM_TOKEN": "x"}}}
	}
	for name, change := range map[string]func(*core.BuildRequest){
		"project traversal": func(r *core.BuildRequest) { r.ProjectID, r.Image.ProjectID = "../x", "../x" },
		"another project":   func(r *core.BuildRequest) { r.Image.ProjectID = "pj_other00000" },
		"build id":          func(r *core.BuildRequest) { r.BuildID = "../../x" },
		"secret name":       func(r *core.BuildRequest) { r.Image.BuildSecrets = map[string]string{"../x": "y"} },
		"mark":              func(r *core.BuildRequest) { r.Image.Mark = "a b" },
		"a project's image": func(r *core.BuildRequest) {
			r.Base = &core.ImagePull{Repo: "sb/p-pj_0123456789", Digest: "sha256:" + strings.Repeat("a", 64), ID: "sha256:x"}
		},
	} {
		r := good()
		change(r)
		if _, err := a.build(t.Context(), r); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Builds ahead wait in one queue: one image build at a time on a machine.
func TestBuildQueue(t *testing.T) {
	a := &Agent{queues: map[string][]core.MachineCommand{"build": {{ID: "b0", Type: "build"}}}, seen: map[string]time.Time{}}
	for _, id := range []string{"b1", "b2"} { // the queue is busy: its worker takes them
		a.enqueue(t.Context(), core.MachineCommand{ID: id, Type: "build", Payload: []byte(`{"project_id":"pj_0123456789"}`)})
	}
	if q := a.queues["build"]; len(q) != 3 {
		t.Fatalf("queue: %+v", q)
	}
}
