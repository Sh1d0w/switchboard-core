package sidecar

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestBoxGroup(t *testing.T) {
	const id, other = "0123456789abcdef", "fedcba9876543210"
	for group, want := range map[string]string{
		"/docker/" + id:                                     "/docker/" + id,
		"/docker/" + id + "/supervisor":                     "/docker/" + id,
		"/system.slice/docker-" + id + ".scope/supervisor":  "/system.slice/docker-" + id + ".scope",
		"/podruntime/docker/docker/" + id + "/" + id + "/x": "/podruntime/docker/docker/" + id,
		"/docker/" + other:                                  "",
		"/":                                                 "",
		"":                                                  "",
	} {
		if got := boxGroup(group, id); got != want {
			t.Errorf("%q: %q", group, got)
		}
	}
	if got := boxGroup("/docker/", ""); got != "" {
		t.Errorf("no container: %q", got)
	}
}

// A box names the groups below its own: one named as another box's isn't that one.
func TestInGroup(t *testing.T) {
	const own = "/docker/a"
	for group, want := range map[string]bool{
		own: true, own + "/supervisor": true, "/docker/ab": false, "/docker/b" + own: false, "/docker/b/a": false, "": false,
	} {
		if got := InGroup(group, own); got != want {
			t.Errorf("%q: %v", group, got)
		}
	}
	if InGroup("", "") || InGroup("/docker/a", "") {
		t.Error("a box that isn't there holds a process")
	}
}

// The boxes' profile is Docker's with boxCalls allowed whatever the capabilities, and nothing else.
func TestSeccomp(t *testing.T) {
	type profile struct {
		DefaultAction string
		Syscalls      []struct {
			Names    []string
			Action   string
			Includes struct{ Caps []string }
		}
	}
	read := func(b []byte) (p profile) {
		if err := json.Unmarshal(b, &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	allowed := func(p profile) (names []string) {
		for _, r := range p.Syscalls {
			if r.Action == "SCMP_ACT_ALLOW" && len(r.Includes.Caps) == 0 {
				names = append(names, r.Names...)
			}
		}
		return names
	}
	was, is := read(defaultSeccomp), read(Seccomp(boxCalls...))
	if is.DefaultAction != "SCMP_ACT_ERRNO" {
		t.Fatalf("the default: %s", is.DefaultAction)
	}
	before, now := allowed(was), allowed(is)
	for _, n := range boxCalls {
		if !slices.Contains(now, n) {
			t.Errorf("%s isn't allowed", n)
		}
	}
	for _, n := range now {
		if !slices.Contains(before, n) && !slices.Contains(boxCalls, n) {
			t.Errorf("%s is allowed", n)
		}
	}
	for _, n := range []string{"bpf", "keyctl", "init_module", "kexec_load", "open_by_handle_at", "perf_event_open", "userfaultfd"} {
		if slices.Contains(now, n) {
			t.Errorf("%s is allowed", n)
		}
	}
}
