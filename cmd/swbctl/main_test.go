package main

import (
	"flag"
	"reflect"
	"testing"
)

func TestGrantOf(t *testing.T) {
	for in, want := range map[string]map[string]bool{
		"":         {"push": false, "pr": false},
		"push":     {"push": true, "pr": false},
		"pr":       {"push": false, "pr": true},
		"push, PR": {"push": true, "pr": true},
		"pr,push,": {"push": true, "pr": true},
	} {
		got, err := grantOf(in)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("grantOf(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"no-push", "prs", "pushpr", "approve"} { // (substrings once granted these)
		if g, err := grantOf(in); err == nil {
			t.Errorf("grantOf(%q) = %v, want an error", in, g)
		}
	}
}

func TestSkillName(t *testing.T) {
	if skillName("/review") != "review" || skillName("review") != "review" {
		t.Error("a leading / isn't optional")
	}
}

// Flags may come before or after positional arguments (machine rm <id> --now, or --now <id>).
func TestParseFlagsAnywhere(t *testing.T) {
	for _, args := range [][]string{{"mc_1", "--now"}, {"--now", "mc_1"}} {
		fs := flag.NewFlagSet("machine rm", flag.ContinueOnError)
		now := fs.Bool("now", false, "")
		if pos := parse(fs, args); !*now || !reflect.DeepEqual(pos, []string{"mc_1"}) {
			t.Errorf("%v: now=%v pos=%v", args, *now, pos)
		}
	}
}
