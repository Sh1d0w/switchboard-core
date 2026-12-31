package core

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"text/template"
)

// A fake docker for tests where two servers share one Docker: this test binary, run as
// "docker" (a link on PATH), keeps containers and images in a JSON file (FAKE_DOCKER_STATE)
// and answers the commands Switchboard runs, formats included. Every call is logged.

func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "docker" {
		os.Exit(fakeDocker(os.Args[1:]))
	}
	flag.Parse()
	prebuildBase()
	code := m.Run()
	dockerHostCleanup()
	os.Exit(code)
}

type fakeMount struct{ Source, Destination string }

type fakeBox struct {
	ID, Name, State, Image string
	Labels                 map[string]string
	Mounts                 []fakeMount
}

type fakeImage struct {
	Ref    string
	Labels map[string]string
	ID     string // its id ("": one made from Ref); a rebuild under the same tag changes it
}

type fakeState struct {
	Boxes  []fakeBox
	Images []fakeImage
	Calls  []string
}

// installFakeDocker puts the fake first on PATH, with an empty state, for this test.
func installFakeDocker(t *testing.T) *fakeDockerCtl {
	t.Helper()
	dir := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(self, filepath.Join(dir, "docker")); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "state.json")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_DOCKER_STATE", state)
	noDockerShift(t)                // (the fake sees this host's files as they are)
	t.Cleanup(bootstrapPrunes.Wait) // (a build's prune in the background, before this Docker goes)
	return &fakeDockerCtl{t: t, path: state}
}

type fakeDockerCtl struct {
	t    *testing.T
	path string
}

func (f *fakeDockerCtl) state() fakeState {
	f.t.Helper()
	var s fakeState
	withFakeState(f.path, func(st *fakeState) { s = *st })
	return s
}

func (f *fakeDockerCtl) update(fn func(*fakeState)) { withFakeState(f.path, fn) }

func (f *fakeDockerCtl) box(name string) *fakeBox {
	for _, b := range f.state().Boxes {
		if b.Name == name {
			return &b
		}
	}
	return nil
}

// withFakeState runs fn on the state, under a lock (servers call docker concurrently).
func withFakeState(path string, fn func(*fakeState)) {
	lf, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		panic(err)
	}
	defer lf.Close()
	_ = syscall.Flock(int(lf.Fd()), syscall.LOCK_EX)
	var s fakeState
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &s)
	}
	fn(&s)
	b, _ := json.Marshal(s)
	_ = os.WriteFile(path, b, 0o600)
}

type psView struct {
	b                   fakeBox
	ID, Names, State    string
	Repository, Tag, Id string
}

func (v psView) Label(k string) string { return v.b.Labels[k] }

type inspectView struct {
	Id, Name string
	Config   struct{ Labels map[string]string }
	State    struct {
		Status  string
		Running bool
	}
	Mounts []fakeMount
}

func render(format string, v any) string {
	tm, err := template.New("f").Funcs(template.FuncMap{"json": func(v any) (string, error) {
		b, err := json.Marshal(v)
		return string(b), err
	}}).Parse(format)
	if err != nil {
		return "bad format: " + err.Error()
	}
	var b strings.Builder
	if err := tm.Execute(&b, v); err != nil {
		return "format: " + err.Error()
	}
	return b.String()
}

// flagsWithValue are the docker run/create/build flags that take a value.
var flagsWithValue = []string{"--name", "--label", "-v", "--volume", "--network", "--user", "-u", "--cap-drop", "--security-opt",
	"--pids-limit", "--memory", "--memory-swap", "--oom-score-adj", "--cgroup-parent", "--cpus", "--ulimit", "--env-file", "--hostname", "-w", "-e", "--tmpfs", "--mount", "-t", "--progress",
	"--secret", "--filter", "--format", "-f"}

func fakeDocker(args []string) int {
	path := os.Getenv("FAKE_DOCKER_STATE")
	if path == "" || len(args) == 0 {
		fmt.Fprintln(os.Stderr, "fake docker: no state")
		return 1
	}
	// FAKE_DOCKER_BUILD_FAIL: a build prints it (as build output) and fails
	if out := os.Getenv("FAKE_DOCKER_BUILD_FAIL"); out != "" && (args[0] == "build" || (args[0] == "buildx" && len(args) > 1 && args[1] == "build")) {
		fmt.Fprintln(os.Stderr, out)
		return 1
	}
	// FAKE_DOCKER_PS_FAIL: `ps` prints it and fails (the removed-repos sweep's "Docker
	// couldn't be asked" path: no mirror is moved while it's set)
	if out := os.Getenv("FAKE_DOCKER_PS_FAIL"); out != "" && args[0] == "ps" {
		fmt.Fprintln(os.Stderr, out)
		return 1
	}
	if args[0] == "container" && len(args) > 1 { // docker container inspect …
		args = args[1:]
	}
	if args[0] == "image" && len(args) > 1 && args[1] == "inspect" {
		args = append([]string{"image-inspect"}, args[2:]...)
	}
	cmd, rest := args[0], args[1:]
	// options and positional arguments
	opts, pos := map[string][]string{}, []string(nil)
	for i := 0; i < len(rest); i++ {
		a := rest[i]
		if k, v, ok := strings.Cut(a, "="); ok && strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "-e=") {
			opts[k] = append(opts[k], v)
			continue
		}
		if slices.Contains(flagsWithValue, a) && i+1 < len(rest) && (len(pos) == 0 || (cmd != "run" && cmd != "create")) &&
			!(cmd == "rm" && a == "-f") { // (rm -f: force)
			opts[a] = append(opts[a], rest[i+1])
			i++
			continue
		}
		if strings.HasPrefix(a, "-") && len(pos) == 0 {
			opts[a] = append(opts[a], "")
			continue
		}
		pos = append(pos, a)
	}
	if cmd == "run" && os.Getenv("FAKE_DOCKER_SCRIPTS") != "" && len(pos) > 3 && pos[1] == "sh" && pos[2] == "-c" {
		withFakeState(path, func(s *fakeState) { s.Calls = append(s.Calls, "script "+strings.Join(pos[5:], " ")) })
		if os.Getenv("FAKE_DOCKER_BEYOND_REPAIR") != "" && pos[3] == mirrorRepairScript {
			fmt.Println("BAD still broken")
			return 0
		}
		return runScriptHere(opts["-v"], pos[3], pos[5:])
	}
	format := first(append(opts["--format"], opts["-f"]...))
	code := 0
	var out strings.Builder
	withFakeState(path, func(s *fakeState) {
		s.Calls = append(s.Calls, strings.Join(args, " "))
		find := func(ref string) int {
			for i, b := range s.Boxes {
				if b.Name == ref || b.ID == ref || (len(ref) >= 6 && strings.HasPrefix(b.ID, ref)) {
					return i
				}
			}
			return -1
		}
		switch cmd {
		case "ps":
			for _, b := range s.Boxes {
				if _, all := opts["-a"]; !all && b.State != "running" {
					continue
				}
				match := true
				for _, f := range opts["--filter"] {
					kind, want, _ := strings.Cut(f, "=")
					k, v, hasV := strings.Cut(want, "=")
					if kind == "label" {
						got, has := b.Labels[k]
						match = match && has && (!hasV || got == v)
					}
				}
				if !match {
					continue
				}
				if _, q := opts["-q"]; q || format == "" {
					out.WriteString(b.ID + "\n")
				} else {
					out.WriteString(render(format, psView{b: b, ID: b.ID, Names: b.Name, State: b.State}) + "\n")
				}
			}
		case "inspect":
			for _, ref := range pos {
				i := find(ref)
				if i < 0 {
					fmt.Fprintf(os.Stderr, "Error: No such object: %s\n", ref)
					code = 1
					continue
				}
				b := s.Boxes[i]
				v := inspectView{Id: b.ID, Name: "/" + b.Name, Mounts: b.Mounts}
				v.Config.Labels = b.Labels
				v.State.Status, v.State.Running = b.State, b.State == "running"
				out.WriteString(render(format, v) + "\n")
			}
		case "exec": // only "stat -c %d:%i -- paths": each path's directory, where its mount leads
			i := -1
			if len(pos) > 0 {
				i = find(pos[0])
			}
			if i < 0 || s.Boxes[i].State != "running" || len(pos) < 5 || pos[1] != "stat" {
				fmt.Fprintln(os.Stderr, "Error response from daemon: container is not running")
				code = 1
				return
			}
			for _, p := range pos[5:] {
				src, best := "", -1
				for _, m := range s.Boxes[i].Mounts {
					if (p == m.Destination || strings.HasPrefix(p, m.Destination+"/")) && len(m.Destination) > best {
						src, best = m.Source+strings.TrimPrefix(p, m.Destination), len(m.Destination)
					}
				}
				var st syscall.Stat_t
				if src == "" || syscall.Stat(src, &st) != nil { // (a link in the source is followed, as Docker does)
					fmt.Fprintf(os.Stderr, "stat: cannot stat '%s'\n", p)
					code = 1
					continue
				}
				fmt.Fprintf(&out, "%d:%d\n", st.Dev, st.Ino)
			}
		case "rm":
			for _, ref := range pos {
				if i := find(ref); i >= 0 {
					s.Boxes = slices.Delete(s.Boxes, i, i+1)
				} else {
					fmt.Fprintf(os.Stderr, "Error response from daemon: No such container: %s\n", ref)
					code = 1
				}
			}
		case "run", "create":
			name := first(opts["--name"])
			if name != "" && find(name) >= 0 {
				fmt.Fprintf(os.Stderr, "docker: Error response from daemon: Conflict. The container name \"/%s\" is already in use.\n", name)
				code = 125
				return
			}
			sum := sha256.Sum256([]byte(fmt.Sprint(len(s.Calls), args)))
			b := fakeBox{ID: hex.EncodeToString(sum[:])[:12], Name: name, State: "running", Labels: map[string]string{}}
			if cmd == "create" {
				b.State = "created"
			}
			for _, l := range opts["--label"] {
				k, v, _ := strings.Cut(l, "=")
				b.Labels[k] = v
			}
			for _, m := range append(opts["-v"], opts["--volume"]...) {
				p := strings.Split(m, ":")
				if len(p) >= 2 {
					b.Mounts = append(b.Mounts, fakeMount{Source: p[0], Destination: p[1]})
				}
			}
			if len(pos) > 0 {
				b.Image = pos[0]
			}
			if len(opts["--rm"]) > 0 && len(opts["-d"]) == 0 {
				return // (run in the foreground: gone by the time it answers)
			}
			s.Boxes = append(s.Boxes, b)
			out.WriteString(b.ID + "\n")
		case "image-inspect":
			for _, ref := range pos {
				if !slices.ContainsFunc(s.Images, func(im fakeImage) bool { return im.Ref == ref }) {
					fmt.Fprintf(os.Stderr, "Error: No such image: %s\n", ref)
					code = 1
					continue
				}
				if i := slices.IndexFunc(s.Images, func(im fakeImage) bool { return im.Ref == ref }); s.Images[i].ID != "" {
					out.WriteString(s.Images[i].ID + "\n")
					continue
				}
				sum := sha256.Sum256([]byte(ref))
				out.WriteString("sha256:" + hex.EncodeToString(sum[:]) + "\n")
			}
		case "images":
			for _, im := range s.Images {
				repo, tag, _ := strings.Cut(im.Ref, ":")
				match := true
				for _, f := range opts["--filter"] {
					kind, want, _ := strings.Cut(f, "=")
					switch kind {
					case "reference":
						match = match && strings.HasSuffix(want, ":*") && repo == strings.TrimSuffix(want, ":*")
					case "label":
						k, v, _ := strings.Cut(want, "=")
						match = match && im.Labels[k] == v
					}
				}
				if match {
					out.WriteString(render(format, psView{Repository: repo, Tag: tag}) + "\n")
				}
			}
		case "rmi":
			for _, ref := range pos {
				if slices.ContainsFunc(s.Boxes, func(b fakeBox) bool { return b.Image == ref }) {
					fmt.Fprintf(os.Stderr, "Error: conflict: unable to remove repository reference %q: a container uses it\n", ref)
					code = 1
					continue
				}
				s.Images = slices.DeleteFunc(s.Images, func(im fakeImage) bool { return im.Ref == ref })
			}
		case "build":
			im := fakeImage{Ref: first(opts["-t"]), Labels: map[string]string{}}
			for _, l := range opts["--label"] {
				k, v, _ := strings.Cut(l, "=")
				im.Labels[k] = v
			}
			s.Images = append(s.Images, im)
		}
	})
	fmt.Print(out.String())
	return code
}

var scriptPath = regexp.MustCompile(`(^|[^A-Za-z0-9_.}/$-])(/tmp|/up|/in|/out|/sb/repos)\b`)

// runScriptHere runs a git container's script on this host (FAKE_DOCKER_SCRIPTS): its mounts
// and its /tmp are the directories they stand for.
func runScriptHere(mounts []string, script string, args []string) int {
	tmp, err := os.MkdirTemp("", "script-")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(tmp)
	at := map[string]string{"/tmp": tmp}
	for _, m := range mounts {
		if p := strings.Split(m, ":"); len(p) >= 2 {
			if strings.HasPrefix(p[1], "/sb/repos/") { // (one repository's mirror)
				p[0], p[1] = filepath.Dir(p[0]), "/sb/repos"
			}
			at[p[1]] = p[0]
		}
	}
	script = scriptPath.ReplaceAllStringFunc(script, func(s string) string {
		i := strings.Index(s, "/")
		return s[:i] + cmp.Or(at[s[i:]], s[i:])
	})
	c := exec.Command("sh", append([]string{"-c", script, "sh"}, args...)...)
	c.Dir, c.Stdout, c.Stderr = tmp, os.Stdout, os.Stderr
	if err := c.Run(); err != nil {
		var x *exec.ExitError
		if errors.As(err, &x) {
			return x.ExitCode()
		}
		return 125
	}
	return 0
}

func first(v []string) string {
	if len(v) == 0 {
		return ""
	}
	return v[0]
}

// A base build's prune is waited for: it outlived its test and wrote in the fake's directory as
// that was removed ("TempDir RemoveAll cleanup: … directory not empty").
func TestBaseBuildPruneIsWaitedFor(t *testing.T) {
	fake := installFakeDocker(t)
	if _, _, err := (&ImageBuilder{ImagesDir: "../../images"}).Base(context.Background(), func(string) {}); err != nil {
		t.Fatal(err)
	}
	bootstrapPrunes.Wait()
	if !slices.ContainsFunc(fake.state().Calls, func(c string) bool { return strings.HasPrefix(c, "images ") }) {
		t.Errorf("the prune hadn't run: %q", fake.state().Calls)
	}
}
