package main

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func timingsOf(t *testing.T, s string) timings {
	t.Helper()
	got, err := parseTimings(s)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestPlanRunsEveryTestOnce(t *testing.T) {
	times := timingsOf(t, "big TestA 50\nbig TestB 30\nbig TestC 20\nsmall TestS 3\nsmall TestQ 0.5\n")
	list := func(pkg string) ([]string, error) {
		if pkg != "big" {
			t.Errorf("listed %s, which isn't split", pkg)
		}
		return []string{"TestNew", "TestA", "TestB", "TestC"}, nil
	}
	jobs, err := plan([]string{"small", "none", "big"}, times, options{procs: 2}, list)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, j := range jobs {
		got = append(got, strings.Join(j.args(options{})[4:], " "))
	}
	if want := []string{"-run ^(TestA|TestNew)$ ./big", "-run ^(TestB|TestC)$ ./big", "./small", "./none"}; !slices.Equal(got, want) {
		t.Errorf("full:\n%q\nwant\n%q", got, want)
	}

	// the fast run leaves out what takes a second, and keeps what the file doesn't know
	jobs, _ = plan([]string{"small", "none", "big"}, times, options{procs: 2, fast: true}, list)
	got = nil
	for _, j := range jobs {
		got = append(got, strings.Join(j.args(options{fast: true})[4:], " "))
	}
	if want := []string{"-short -skip ^(TestS)$ ./small", "./none", "-short -run ^(TestNew)$ ./big"}; !slices.Equal(got, []string{want[0], "-short " + want[1], want[2]}) {
		t.Errorf("fast: %q", got)
	}

	if _, err := plan([]string{"big"}, times, options{procs: 2}, func(string) ([]string, error) { return nil, errors.New("doesn't build") }); err == nil {
		t.Error("a package that can't be listed was left out silently")
	}
}

func TestReadKeepsWhatFailed(t *testing.T) {
	r := result{job: job{pkg: "p", tests: []string{"TestOK", "TestBad", "TestSkipped", "TestGone"}}, tests: map[string]outcome{}}
	read(strings.NewReader(`{"Action":"output","Test":"TestOK","Output":"quiet\n"}
{"Action":"pass","Test":"TestOK","Elapsed":1.5}
{"Action":"output","Test":"TestBad/case","Output":"why it failed\n"}
{"Action":"fail","Test":"TestBad/case"}
{"Action":"fail","Test":"TestBad"}
{"Action":"skip","Test":"TestSkipped"}
{"Action":"build-output","ImportPath":"p","Output":"syntax error\n"}
{"Action":"output","Test":"TestCut","Output":"panic: cut short\n"}
not json
{"Action":"fail"}
`), &r)
	if r.count("pass") != 1 || r.count("skip") != 1 || r.count("fail") != 1 || r.tests["TestOK"].elapsed != 1500*time.Millisecond {
		t.Errorf("tests: %+v", r.tests)
	}
	for _, want := range []string{"why it failed", "syntax error", "panic: cut short", "not json"} {
		if !strings.Contains(r.output, want) {
			t.Errorf("output lacks %q:\n%s", want, r.output)
		}
	}
	if strings.Contains(r.output, "quiet") {
		t.Error("a passing test's output shows")
	}
	if err := missing(r); err == nil || !strings.Contains(err.Error(), "TestGone") {
		t.Errorf("a listed test without a result: %v", err)
	}
}

func TestRecordedKeepsWhatDidntRun(t *testing.T) {
	old := timingsOf(t, "a TestDocker 9\na TestDeleted 4\na TestQuick 2\nb TestB 1\n")
	got := recorded(old, []result{{job: job{pkg: "a"}, tests: map[string]outcome{
		"TestDocker": {"skip", 0}, "TestQuick": {"pass", 20 * time.Millisecond}, "TestSlow": {"pass", 3 * time.Second}}}})
	if s := got.String(); !strings.HasSuffix(s, "a TestDocker 9.0\na TestSlow 3.0\nb TestB 1.0\n") {
		t.Error(s)
	}
	if _, err := parseTimings("a TestX soon"); err == nil {
		t.Error("a line that isn't a timing passed")
	}
}
