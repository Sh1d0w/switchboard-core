package chatvm_test

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/Sh1d0w/switchboard-core/images"
	"github.com/Sh1d0w/switchboard-core/internal/chatvm"
	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// insideHelper, in this test's environment: it runs in the helper's place, on that image.
const insideHelper = "SB_TEST_INSIDE_HELPER"

func try(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out)), nil
}

func must(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := try(name, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func owner(fi os.FileInfo) uint32 { return fi.Sys().(*syscall.Stat_t).Uid }

// Chats' engines in containers, against a real Docker: this test runs itself in a container as the
// Mac's helper runs (TestEnginesInsideHelper does the rest), and looks at what is left.
func TestEnginesInContainers(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the helper's and the engine's images")
	}
	if _, err := try("docker", "version"); err != nil {
		t.Skipf("no Docker here: %v", err)
	}
	const restricted = "kernel.apparmor_restrict_unprivileged_userns"
	if b, err := os.ReadFile("/proc/sys/" + strings.ReplaceAll(restricted, ".", "/")); err == nil && strings.TrimSpace(string(b)) == "1" {
		t.Skipf("%s = 1 keeps an engine from starting in a container (a Mac's virtual machine doesn't have it)", restricted)
	}
	dir, name := t.TempDir(), "sbtest-"+strings.ToLower(rand.Text()[:10])
	if err := os.CopyFS(dir, images.VM); err != nil {
		t.Fatal(err)
	}
	def := filepath.Join(dir, "vm")
	t.Setenv("CGO_ENABLED", "0")
	must(t, "go", "build", "-o", filepath.Join(def, "swbctl"), "github.com/Sh1d0w/switchboard-core/cmd/swbctl")
	must(t, "go", "test", "-c", "-o", filepath.Join(dir, "inside"), ".")
	t.Cleanup(func() {
		if left, _ := try("docker", "ps", "-aq", "--filter", "label="+name); left != "" {
			_, _ = try("docker", append([]string{"rm", "-f", "-v"}, strings.Fields(left)...)...)
		}
		_, _ = try("docker", "volume", "rm", name)
		_, _ = try("docker", "rmi", name)
	})
	must(t, "docker", "build", "-q", "--target", "sbvm-helper", "-t", name, def)
	must(t, "docker", "build", "-q", "--target", "sbvm-engine", "--output", "type=local,dest="+filepath.Join(dir, "engine"), def)
	must(t, "docker", "volume", "create", name)
	at := must(t, "docker", "volume", "inspect", "--format", "{{.Mountpoint}}", name)
	helper := name + "-helper"
	must(t, "docker", "create", "--name", helper, "--label", name, "--init", "--pid", "host", "--cgroupns", "host",
		"-v", "/var/run/docker.sock:/var/run/docker.sock", "-v", name+":"+at, "-e", insideHelper+"="+name+":"+at,
		"--entrypoint", "/inside", name, "-test.run", "^TestEnginesInsideHelper$", "-test.v")
	must(t, "docker", "cp", "-q", filepath.Join(dir, "inside"), helper+":/inside")
	must(t, "docker", "cp", "-q", filepath.Join(dir, "engine"), helper+":/engine")
	out, err := try("docker", "start", "-a", helper)
	t.Log(out)
	if err != nil {
		t.Fatal("the part inside failed")
	}
	if left := must(t, "docker", "ps", "-a", "--filter", "label="+name, "--format", "{{.Names}}"); left != helper {
		t.Errorf("left behind: %s", left)
	}
}

// TestEnginesInsideHelper: see TestEnginesInContainers.
func TestEnginesInsideHelper(t *testing.T) {
	name, at, inside := strings.Cut(os.Getenv(insideHelper), ":")
	if !inside {
		t.Skip("TestEnginesInContainers runs this")
	}
	ctx := t.Context()
	const uid, other = 900, "another chat's"
	asked := make(chan string, 100)
	cfg := chatvm.Config{
		Dir: filepath.Join(at, "vm"), Program: sidecar.BoxProgram, User: "sb-chat", Group: "sb-chat", MemMB: 4096, CPUs: 2,
		Boxes: &sidecar.Boxes{Image: name, Label: name, Docker: func(ctx context.Context, args ...string) (string, error) { return try("docker", args...) }},
		Egress: func(thread string) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked <- thread + " " + r.URL.String()
				_, _ = io.WriteString(w, "from the proxy")
			})
		},
		Build: func(_ context.Context, s chatvm.BuildSpec, _ func(string)) error {
			return os.CopyFS(s.Out, os.DirFS("/engine"))
		},
	}
	start := func() (*chatvm.Manager, context.CancelFunc) {
		m, err := chatvm.New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		mctx, stop := context.WithCancel(context.WithoutCancel(ctx))
		go m.Run(mctx)
		return m, stop
	}
	m, stop := start()
	defer func() { stop() }()
	if c := m.Capability(); c.Tier != chatvm.TierCompose {
		t.Fatalf("this machine's: %+v", c)
	}
	attach := func(thread string) {
		for _, d := range []string{"work", "sock"} {
			p := filepath.Join(at, thread, d)
			if err := os.MkdirAll(p, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chown(p, uid, uid); err != nil {
				t.Fatal(err)
			}
		}
		if err := m.Attach(thread, "p", filepath.Join(at, thread, "sock"), filepath.Join(at, thread, "work"), chatvm.Owner{UID: uid, GID: uid}); err != nil {
			t.Fatal(err)
		}
	}
	dockerOf := func(thread string, args ...string) (string, error) {
		return try("docker", append([]string{"-H", "unix://" + filepath.Join(at, thread, "sock", "docker.sock")}, args...)...)
	}
	in := func(thread string, args ...string) string {
		t.Helper()
		out, err := dockerOf(thread, args...)
		if err != nil {
			log, rerr := os.ReadFile(filepath.Join(cfg.Dir, "chats", thread, "run", "console.log"))
			t.Logf("its engine's log (%v):\n%s", rerr, log)
			t.Fatal(err)
		}
		return out
	}
	attach("t1")
	attach("t2")
	if err := os.WriteFile(filepath.Join(at, "t2", "work", "secret"), []byte(other), 0o644); err != nil {
		t.Fatal(err)
	}
	must(t, "docker", "save", "-o", filepath.Join(at, "image.tar"), name)
	in("t1", "load", "-q", "-i", filepath.Join(at, "image.tar"))
	in("t2", "version")
	run := []string{"run", "--rm", "--entrypoint", "sh", name, "-c"}

	in("t1", append([]string{"run", "--rm", "-v", "/work:/w", "--entrypoint", "sh", name, "-c"}, "echo made > /w/made")...)
	if fi, err := os.Stat(filepath.Join(at, "t1", "work", "made")); err != nil || owner(fi) != uid {
		t.Errorf("what a container wrote in /work: %v", err)
	}
	out := in("t1", append(run, `exec bash -c 'exec 3<>/dev/tcp/198.18.0.1/3128; printf "GET http://example.com/x HTTP/1.0\r\n\r\n" >&3; cat <&3'`)...)
	if !strings.Contains(out, "from the proxy") {
		t.Errorf("its way out: %q", out)
	} else if a := <-asked; a != "t1 http://example.com/x" {
		t.Errorf("the proxy was asked: %q", a)
	}
	if out, err := dockerOf("t1", "run", "--rm", "--privileged", name, "version"); err == nil || !strings.Contains(out, "don't run on a Mac") {
		t.Errorf("--privileged: %v: %s", err, out)
	}

	// a container given all its engine can give sees its own chat and nothing else
	in("t1", "run", "-d", "--name", "all", "-v", "/:/host", "--pid", "host", "--network", "host", "--cap-add", "ALL",
		"--security-opt", "seccomp=unconfined", "--entrypoint", "sleep", name, "infinity")
	if out := in("t1", "exec", "all", "ls", "/host/work"); out != "made" {
		t.Errorf("its engine's /work: %q", out)
	}
	for what, cmd := range map[string]string{
		"a Docker or link socket": `find /host /proc/[0-9]*/root/ -xdev \( -name docker.sock -o -name sb-link.sock \) -not -path '*/sbvm/chat/*' 2>/dev/null`,
		"another chat's files":    `ls -d /host` + at + ` /proc/[0-9]*/root` + at + ` 2>/dev/null`,
		"another chat's process":  `grep -ls '[s]bvm/engine/dockerd' /proc/[0-9]*/cmdline | { read -r own || echo 'nothing, not even its own engine'; cat; }`,
		"the machine's groups":    `ls -d /host/sys/fs/cgroup/*.slice /host/sys/fs/cgroup/docker 2>/dev/null`,
		"a network device":        `ls /sys/class/net | grep -v 'lo$\|docker0$'`,
		"a setting of the kernel": `for f in sys/vm/drop_caches sysrq-trigger sys/kernel/core_pattern; do [ -w /host/proc/$f ] && (echo 1 > /host/proc/$f) 2>/dev/null && echo $f; done`,
	} {
		if out, _ := dockerOf("t1", "exec", "all", "bash", "-c", cmd+"; true"); out != "" {
			t.Errorf("a container sees %s: %s", what, out)
		}
	}

	// the helper's next run takes the engines over, with what runs in them
	stop()
	m, stop = start()
	attach("t1")
	if out := in("t1", "ps", "--format", "{{.Names}}"); out != "all" {
		t.Errorf("after the helper restarted: %q", out)
	}
	if s, _ := m.Get("t1"); s.MemUsed == 0 {
		t.Errorf("no memory figure: %+v", s)
	}
	for _, thread := range []string{"t1", "t2"} {
		m.Detach(ctx, thread, chatvm.ByUser)
		if err := m.Free(thread); err != nil {
			t.Error(err)
		}
	}
}
