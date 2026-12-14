package cli

import (
	"errors"
	"flag"
	"reflect"
	"strings"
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
		if pos, err := parse(fs, args); err != nil || !*now || !reflect.DeepEqual(pos, []string{"mc_1"}) {
			t.Errorf("%v: now=%v pos=%v err=%v", args, *now, pos, err)
		}
	}
}

// -h is errHelp and an unknown flag a usage error, wherever it stands; `--` keeps the one word
// after it positional.
func TestParseErrors(t *testing.T) {
	for _, args := range [][]string{{"-h"}, {"mc_1", "--help"}, {"-help", "mc_1"}} {
		fs := flag.NewFlagSet("machine rm", flag.ContinueOnError)
		fs.Bool("now", false, "")
		if _, err := parse(fs, args); !errors.Is(err, errHelp) {
			t.Errorf("%v: %v, want errHelp", args, err)
		}
	}
	for _, args := range [][]string{{"--bogus"}, {"mc_1", "--bogus"}, {"mc_1", "-x=1"}} {
		fs := flag.NewFlagSet("machine rm", flag.ContinueOnError)
		var ue *usageError
		if _, err := parse(fs, args); !errors.As(err, &ue) || !strings.Contains(err.Error(), "swbctl machine rm: flag provided but not defined") {
			t.Errorf("%v: %v, want a usage error", args, err)
		}
	}
	if pos, err := noFlags("rm", []string{"c1", "--", "--force"}); err != nil || !reflect.DeepEqual(pos, []string{"c1", "--force"}) {
		t.Errorf("-- : %v %v", pos, err)
	}
	if _, err := noFlags("rm", []string{"--bogus"}); err == nil {
		t.Error("noFlags took --bogus as an argument")
	}
}

// TestParseByteSize: sizes as the docs write them (binary units, also as GiB: the e2e's
// `swbctl machine image-cache <id> 1GiB` was refused), and what isn't one.
func TestParseByteSize(t *testing.T) {
	for in, want := range map[string]int64{
		"1048576": 1 << 20, "500MB": 500 << 20, "500m": 500 << 20, "4GB": 4 << 30, "4G": 4 << 30,
		"1GiB": 1 << 30, "1 gib": 1 << 30, "512MiB": 512 << 20, "1.5GiB": 3 << 29, "64TiB": 64 << 40, "2TB": 2 << 40,
		"100B": 100,
	} {
		if got, err := parseByteSize(in); err != nil || got != want {
			t.Errorf("parseByteSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "GiB", "-1GB", "0", "1KiB", "1XB", "2000TiB", "1GiBB"} {
		if got, err := parseByteSize(in); err == nil {
			t.Errorf("parseByteSize(%q) = %d; want an error", in, got)
		}
	}
}
