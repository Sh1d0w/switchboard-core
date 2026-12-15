package sidecar

import (
	"strings"
	"testing"
	"time"
)

func TestParseSystemdVersion(t *testing.T) {
	for out, want := range map[string]int{
		"systemd 257 (257.13-1~deb13u1)\n+PAM +AUDIT": 257,
		"systemd 255 (255.4-1ubuntu8.6)":              255,
		"systemd 258~rc2 (258~rc2-1)":                 258,
		"systemd 257.4 (257.4)":                       257,
		"systemd v257":                                0,
		"":                                            0,
		"something else 3":                            0,
	} {
		if got := ParseSystemdVersion(out); got != want {
			t.Errorf("%q: %d, want %d", out, got, want)
		}
	}
}

// A system unit's program runs through env (its path is the unit's, not the host's); a user
// unit's only when its kind asks (a root of its own).
func TestStartArgs(t *testing.T) {
	args := func(name string, s UnitSpec) []string { return []string{"--unit=" + name} }
	spec := UnitSpec{Argv: []string{"/sb/swbctl", "browser", "launch", "/sb/spec.json"}}
	for _, c := range []struct {
		u    Systemd
		want string
	}{
		{Systemd{Args: args}, "--unit=x -- /usr/bin/env /sb/swbctl browser launch /sb/spec.json"},
		{Systemd{User: true, Args: args}, "--unit=x -- /sb/swbctl browser launch /sb/spec.json"},
		{Systemd{User: true, Env: true, Args: args}, "--unit=x -- /usr/bin/env /sb/swbctl browser launch /sb/spec.json"},
	} {
		if got := strings.Join(c.u.StartArgs("x", spec), " "); got != c.want {
			t.Errorf("%+v: %s", c.u.User, got)
		}
	}
	if a, b := UnitPrefix("sb-web-", "/data/browser"), UnitPrefix("sb-web-", "/data/browser/"); a != b || !strings.HasPrefix(a, "sb-web-") || len(a) != len("sb-web-")+7 {
		t.Fatalf("prefixes %q %q", a, b)
	}
}

func TestBucket(t *testing.T) {
	t0 := time.Unix(1000, 0)
	b := NewBucket(t0)
	if !b.Take(t0, CapBits/8/2) || !b.Take(t0, CapBits/8/4) {
		t.Fatal("a full bucket refused frames under a second's worth")
	}
	if b.Take(t0, CapBits/8/2) {
		t.Fatal("took more than it holds")
	}
	if !b.Take(t0.Add(time.Second), CapBits/8/2) {
		t.Fatal("a second later the bucket didn't fill again")
	}
	if !NewBucket(t0).Take(t0, CapBits) { // (a frame over a second's worth still goes from a full bucket)
		t.Fatal("a full bucket refused a large frame")
	}
}
