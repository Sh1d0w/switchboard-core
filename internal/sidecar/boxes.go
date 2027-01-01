package sidecar

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/hostlimit"
)

// Boxes runs the sidecars as containers of the machine agent's own Docker, where the agent is in a
// container itself and there is no systemd (a Mac's helper: internal/machine/macagent). Each has
// no network, a read-only root and only what its spec binds. Its program makes namespaces of its
// own in there, so what Docker keeps from containers for that is allowed: some system calls
// (boxCalls), a whole /proc.
type Boxes struct {
	Docker func(ctx context.Context, args ...string) (string, error)
	Image  string // what they run in: the agent's own image, with this program at Program
	Label  string // on each, for whoever removes the agent
	Prefix string
	Args   func(s UnitSpec) []string // a kind's own `docker run` arguments

	groups *sync.Map // name -> its control group, from the VM's root
}

// BoxProgram is this program in the boxes' image.
const BoxProgram = "/usr/local/bin/swbctl"

// For is b for one kind of sidecar.
func (b Boxes) For(prefix string, args func(s UnitSpec) []string) Boxes {
	b.Prefix, b.Args, b.groups = prefix, args, &sync.Map{}
	return b
}

func (b Boxes) Start(ctx context.Context, name string, s UnitSpec) error {
	profile, err := os.CreateTemp("", "sb-seccomp-")
	if err != nil {
		return err
	}
	defer os.Remove(profile.Name())
	_, err = profile.Write(Seccomp(boxCalls...))
	if cerr := profile.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	mem := strconv.FormatInt(s.MemoryMax, 10)
	args := []string{"run", "-d", "--rm", "--name", name, "--label", b.Label, "--network", "none", "--init", "--read-only",
		"--tmpfs", "/tmp", "--tmpfs", "/run", "--cap-drop", "ALL",
		"--security-opt", "seccomp=" + profile.Name(), "--security-opt", "apparmor=unconfined", "--security-opt", "systempaths=unconfined",
		"--memory", mem, "--memory-swap", mem, "--cpus", strconv.FormatFloat(float64(s.CPUQuotaPct)/100, 'f', 2, 64),
		"--oom-score-adj", strconv.Itoa(hostlimit.ChatScore), "--ulimit", "core=0", "--log-opt", "max-size=1m"}
	args = append(args, b.Args(s)...)
	for _, e := range s.Env {
		args = append(args, "-e", e)
	}
	for _, v := range s.Binds {
		args = append(args, "-v", v[0]+":"+v[1])
	}
	for _, v := range s.ROBinds {
		args = append(args, "-v", v[0]+":"+v[1]+":ro")
	}
	args = append(args, "--entrypoint", s.Argv[0], b.Image)
	_, err = b.Docker(ctx, append(args, s.Argv[1:]...)...)
	return err
}

// Stop ends a box and waits until Docker has removed it, its name free again.
func (b Boxes) Stop(ctx context.Context, name string) error {
	b.groups.Delete(name)
	ctx, cancel := context.WithTimeout(ctx, (boxStopSecs+20)*time.Second)
	defer cancel()
	if _, err := b.Docker(ctx, "stop", "-t", strconv.Itoa(boxStopSecs), name); err != nil && !strings.Contains(err.Error(), "No such container") {
		return err
	}
	for {
		names, err := b.list(ctx, "--filter", "name=^/"+name+"$")
		if err != nil || len(names) == 0 {
			return err
		}
		if _, err := b.Docker(ctx, "rm", "-f", "-v", name); err != nil { // (one that never started, or going already)
			select {
			case <-time.After(100 * time.Millisecond):
			case <-ctx.Done():
				return fmt.Errorf("%s: %w: %v", name, ctx.Err(), err)
			}
		}
	}
}

// boxStopSecs is how long a stopped box has to end by itself.
const boxStopSecs = 10

func (b Boxes) Active(ctx context.Context, name string) (bool, error) {
	names, err := b.list(ctx, "--filter", "name=^/"+name+"$", "--filter", "status=running")
	return len(names) > 0, err
}

func (b Boxes) List(ctx context.Context) ([]string, error) {
	return b.list(ctx, "--filter", "name=^/"+b.Prefix)
}

func (b Boxes) list(ctx context.Context, filters ...string) ([]string, error) {
	out, err := b.Docker(ctx, append([]string{"ps", "-a", "--filter", "label=" + b.Label, "--format", "{{.Names}}"}, filters...)...)
	return strings.Fields(out), err
}

// group is the running box's control group ("": none). Its first process is in it, or in one the
// box made below.
func (b Boxes) group(ctx context.Context, name string) string {
	if g, ok := b.groups.Load(name); ok {
		return g.(string)
	}
	out, err := b.Docker(ctx, "inspect", "--format", "{{.Id}} {{.State.Pid}}", name)
	if err != nil {
		return ""
	}
	id, first, _ := strings.Cut(out, " ")
	pid, err := strconv.Atoi(first)
	if err != nil || pid <= 0 { // (0: it isn't running)
		return ""
	}
	g := boxGroup(ProcessGroup(pid), id)
	if g != "" {
		b.groups.Store(name, g)
	}
	return g
}

// Cgroup is the box's control group's folder. (The agent's container has the VM's control groups
// and process ids, or there would be none to read.)
func (b Boxes) Cgroup(ctx context.Context, name string) string {
	if g := b.group(ctx, name); g != "" {
		return "/sys/fs/cgroup" + g
	}
	return ""
}

// Holds: the process is one of the box's.
func (b Boxes) Holds(ctx context.Context, pid int, name string) bool {
	return InGroup(ProcessGroup(pid), b.group(ctx, name))
}

// InGroup: the group is own, or below it.
func InGroup(group, own string) bool {
	return own != "" && (group == own || strings.HasPrefix(group, own+"/"))
}

// ProcessGroup is a process's control group ("": none such, or no cgroup v2).
func ProcessGroup(pid int) string {
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cgroup"))
	if err != nil {
		return ""
	}
	return GroupIn(string(b))
}

// GroupIn is the control group a /proc/<pid>/cgroup names.
func GroupIn(procCgroup string) string {
	for l := range strings.SplitSeq(procCgroup, "\n") {
		if g, ok := strings.CutPrefix(l, "0::"); ok {
			return g
		}
	}
	return ""
}

// boxGroup is the part of a process's group that is its container id's: "…/<id>" or, where systemd
// makes them, "…/docker-<id>.scope".
func boxGroup(group, id string) string {
	if id == "" {
		return ""
	}
	at := ""
	for part := range strings.SplitSeq(strings.TrimPrefix(group, "/"), "/") {
		at += "/" + part
		if part == id || part == "docker-"+id+".scope" {
			return at
		}
	}
	return ""
}

// boxCalls are the system calls a sidecar makes in its own user namespace that Docker keeps for
// containers with CAP_SYS_ADMIN. (The kernel still asks for the capability, which a box has in
// that namespace only.)
var boxCalls = []string{"clone", "unshare", "setns", "mount", "umount2", "pivot_root", "mount_setattr", "move_mount", "open_tree",
	"fsopen", "fsconfig", "fsmount", "fspick", "sethostname", "setdomainname", "chroot"}

//go:embed seccomp/default.json
var defaultSeccomp []byte

// Seccomp is Docker's default seccomp profile with the calls also allowed, which it keeps for
// containers with CAP_SYS_ADMIN: a box's program needs them in the user namespace it makes.
func Seccomp(also ...string) []byte {
	var p map[string]any
	if err := json.Unmarshal(defaultSeccomp, &p); err != nil {
		panic(err) // (embedded: a test reads it)
	}
	rules := slices.DeleteFunc(p["syscalls"].([]any), func(r any) bool {
		names := r.(map[string]any)["names"].([]any)
		return len(names) == 1 && slices.Contains(also, names[0].(string)) // (its narrower rule)
	})
	p["syscalls"] = append(rules, map[string]any{"names": also, "action": "SCMP_ACT_ALLOW"},
		// (as on a kernel without it: runc then goes on without a session keyring)
		map[string]any{"names": []string{"keyctl"}, "action": "SCMP_ACT_ERRNO", "errnoRet": 38})
	b, err := json.Marshal(p)
	if err != nil {
		panic(fmt.Sprintf("seccomp: %v", err))
	}
	return b
}
