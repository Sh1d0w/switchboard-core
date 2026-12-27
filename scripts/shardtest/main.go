// Command shardtest runs this repository's Go tests in several processes at once: the packages
// that take longest are split by test, balanced by timings.txt. It checks that every test it
// listed ran. docs/TESTING.md, "The automated tests".
//
//	go run ./scripts/shardtest            every test (make test)
//	go run ./scripts/shardtest -fast      those under a second, without Docker (make test-fast)
//	go run ./scripts/shardtest -record    one at a time, and write timings.txt
package main

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	timingsFile = "scripts/shardtest/timings.txt"
	corePkg     = "internal/core"
	// More than 4 processes gained nothing in a 4-CPU container, and failed a test that waits.
	maxProcs = 4
	// A package whose tests take longer than this is split by test.
	splitOver = 60 * time.Second
	// go test's own limit, for one shard.
	timeout = "30m"
)

func main() {
	fast := flag.Bool("fast", false, "only the tests under a second (timings.txt; a test it doesn't have runs), without Docker")
	fresh := flag.Bool("fresh", false, "run every test again, also those whose passing result Go has cached")
	record := flag.Bool("record", false, "run one test at a time and write "+timingsFile)
	// (GOMAXPROCS follows a container's CPU quota, where nproc counts the machine's CPUs)
	procs := flag.Int("p", min(runtime.GOMAXPROCS(0), maxProcs), "test processes at once")
	flag.Parse()
	if err := run(options{fast: *fast, fresh: *fresh || *record, record: *record, procs: max(*procs, 1), patterns: flag.Args()}); err != nil {
		fmt.Fprintln(os.Stderr, "shardtest:", err)
		os.Exit(1)
	}
}

type options struct {
	fast, fresh, record bool
	procs               int
	patterns            []string
}

func run(o options) error {
	start := time.Now()
	if o.record && o.fast {
		return fmt.Errorf("-record needs the full run, not -fast")
	}
	mod, root, err := module()
	if err != nil {
		return err
	}
	if err := os.Chdir(root); err != nil {
		return err
	}
	b, err := os.ReadFile(timingsFile)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	times, err := parseTimings(string(b))
	if err != nil {
		return err
	}
	if len(o.patterns) == 0 {
		o.patterns = []string{"./..."}
	}
	pkgs, err := testPackages(mod, o.patterns)
	if err != nil {
		return err
	}
	if o.record {
		o.procs = 1
	}
	if !o.fast && slices.Contains(pkgs, corePkg) {
		prebuild()
	}
	jobs, err := plan(pkgs, times, o, listTests)
	if err != nil {
		return err
	}
	results := runAll(jobs, o)
	return report(results, times, pkgs, o, time.Since(start))
}

func module() (path, dir string, err error) {
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Path}}\n{{.Dir}}").Output()
	if err != nil {
		return "", "", fmt.Errorf("go list -m: %w", err)
	}
	path, dir, _ = strings.Cut(strings.TrimSpace(string(out)), "\n")
	return path, dir, nil
}

// testPackages are the packages with tests, relative to the module.
func testPackages(mod string, patterns []string) ([]string, error) {
	cmd := exec.Command("go", append([]string{"list", "-f", "{{if or .TestGoFiles .XTestGoFiles}}{{.ImportPath}}{{end}}"}, patterns...)...)
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %w", err)
	}
	var pkgs []string
	for _, p := range strings.Fields(string(out)) {
		pkgs = append(pkgs, relative(mod, p))
	}
	return pkgs, nil
}

func relative(mod, pkg string) string {
	if pkg == mod {
		return "."
	}
	return strings.TrimPrefix(pkg, mod+"/")
}

// prebuild has internal/core build the Docker base image before anything else runs: its own
// prebuild is only for a run without -run, which a shard never is, and a cold build would
// starve the tests beside it.
func prebuild() {
	cmd := exec.Command("go", "test", "-count=1", "-timeout", timeout, "-run", "^$", "./"+corePkg)
	cmd.Env = append(os.Environ(), "SB_TEST_PREBUILD=1")
	cmd.Stdout, cmd.Stderr = io.Discard, os.Stderr
	_ = cmd.Run() // (the tests that need the image say what's wrong)
}

// timings are how long each test took alone, by package.
type timings map[string]map[string]time.Duration

const (
	recordOver = 100 * time.Millisecond // shorter ones aren't kept: the file would change with every run
	unknown    = 50 * time.Millisecond  // what a test that isn't in the file counts for
	slow       = time.Second            // from here on, only in the full run
)

func (t timings) of(pkg, test string) time.Duration {
	if d, ok := t[pkg][test]; ok {
		return d
	}
	return unknown
}

func (t timings) total(pkg string) (sum time.Duration) {
	for _, d := range t[pkg] {
		sum += d
	}
	return sum
}

func parseTimings(s string) (timings, error) {
	t := timings{}
	for i, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(line); line == "" || line[0] == '#' {
			continue
		}
		var pkg, test string
		var sec float64
		if n, _ := fmt.Sscan(line, &pkg, &test, &sec); n != 3 {
			return nil, fmt.Errorf("%s:%d: want \"package test seconds\", got %q", timingsFile, i+1, line)
		}
		if t[pkg] == nil {
			t[pkg] = map[string]time.Duration{}
		}
		t[pkg][test] = time.Duration(sec * float64(time.Second))
	}
	return t, nil
}

func (t timings) String() string {
	var b strings.Builder
	b.WriteString("# How long each test takes alone, in seconds: `go run ./scripts/shardtest -record` writes this.\n" +
		"# A test that isn't here is a quick one. From 1 second on, a test is only in the full run.\n")
	for _, pkg := range sortedKeys(t) {
		for _, test := range sortedKeys(t[pkg]) {
			fmt.Fprintf(&b, "%s %s %.1f\n", pkg, test, t[pkg][test].Seconds())
		}
	}
	return b.String()
}

func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	slices.Sort(ks)
	return ks
}

// job is one go test process: a package, or some of its tests.
type job struct {
	pkg   string
	shard string   // "2/4" ("": the whole package)
	tests []string // those that must run (nil: the package isn't split)
	skip  []string
}

func (j job) args(o options) []string {
	a := []string{"test", "-json", "-timeout", timeout}
	if o.fast {
		a = append(a, "-short")
	}
	if o.fresh {
		a = append(a, "-count=1")
	}
	if j.tests != nil {
		a = append(a, "-run", exactly(j.tests))
	}
	if len(j.skip) > 0 {
		a = append(a, "-skip", exactly(j.skip))
	}
	return append(a, "./"+j.pkg)
}

func exactly(tests []string) string { return "^(" + strings.Join(tests, "|") + ")$" }

// plan is the processes to run, in the order they start: the split packages first, one after
// the other, then the rest, the longest first.
func plan(pkgs []string, times timings, o options, list func(pkg string) ([]string, error)) ([]job, error) {
	cost := func(pkg string) (sum time.Duration) {
		for _, d := range times[pkg] {
			if !o.fast || d < slow {
				sum += d
			}
		}
		return sum
	}
	pkgs = slices.Clone(pkgs)
	slices.SortStableFunc(pkgs, func(a, b string) int { return cmp.Compare(cost(b), cost(a)) })
	var jobs []job
	for _, pkg := range pkgs {
		if o.procs == 1 || times.total(pkg) < splitOver {
			j := job{pkg: pkg}
			if o.fast {
				for _, test := range sortedKeys(times[pkg]) {
					if times[pkg][test] >= slow {
						j.skip = append(j.skip, test)
					}
				}
			}
			jobs = append(jobs, j)
			continue
		}
		tests, err := list(pkg)
		if err != nil {
			return nil, err
		}
		if o.fast {
			tests = slices.DeleteFunc(tests, func(t string) bool { return times.of(pkg, t) >= slow })
		}
		shards := balance(tests, o.procs, func(t string) time.Duration { return times.of(pkg, t) })
		for i, s := range shards {
			jobs = append(jobs, job{pkg: pkg, tests: s, shard: fmt.Sprintf("%d/%d", i+1, len(shards))})
		}
	}
	return jobs, nil
}

// balance deals the tests, longest first, each to the shard with the least so far. The same
// tests and timings give the same shards, so an unchanged shard's result stays cached.
func balance(tests []string, n int, cost func(string) time.Duration) [][]string {
	tests = slices.Clone(tests)
	slices.SortFunc(tests, func(a, b string) int {
		return cmp.Or(cmp.Compare(cost(b), cost(a)), cmp.Compare(a, b))
	})
	shards, load := make([][]string, n), make([]time.Duration, n)
	for _, t := range tests {
		i := slices.Index(load, slices.Min(load))
		shards[i] = append(shards[i], t)
		load[i] += cost(t)
	}
	return slices.DeleteFunc(shards, func(s []string) bool { return len(s) == 0 })
}

var testName = regexp.MustCompile(`^(Test|Example|Fuzz)\S*$`)

// listTests are the package's top-level tests, as go test itself names them. (-short lists the same
// ones; without it internal/core's TestMain would build the Docker base image first)
func listTests(pkg string) ([]string, error) {
	out, err := exec.Command("go", "test", "-short", "-list", ".", "./"+pkg).CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("listing %s's tests: %w\n%s", pkg, err, out)
	}
	var tests []string
	for _, line := range strings.Split(string(out), "\n") {
		if testName.MatchString(line) {
			tests = append(tests, line)
		}
	}
	if len(tests) == 0 {
		return nil, fmt.Errorf("%s lists no tests:\n%s", pkg, out)
	}
	return tests, nil
}

type outcome struct {
	action  string // pass, skip or fail
	elapsed time.Duration
}

type result struct {
	job    job
	tests  map[string]outcome // top-level ones
	output string             // of what failed
	err    error
	took   time.Duration
	cached bool
}

func (r result) count(action string) (n int) {
	for _, t := range r.tests {
		if t.action == action {
			n++
		}
	}
	return n
}

func runAll(jobs []job, o options) []result {
	results := make([]result, len(jobs))
	next := make(chan int)
	var wg sync.WaitGroup
	var print sync.Mutex
	for range o.procs {
		wg.Go(func() {
			for i := range next {
				r := runJob(jobs[i], o)
				results[i] = r
				print.Lock()
				printResult(os.Stdout, r)
				print.Unlock()
			}
		})
	}
	for i := range jobs {
		next <- i
	}
	close(next)
	wg.Wait()
	return results
}

func runJob(j job, o options) result {
	start := time.Now()
	cmd := exec.Command("go", j.args(o)...)
	if o.fast {
		// (a chat that a test wakes would build the base image in the background)
		cmd.Env = append(os.Environ(), "DOCKER_HOST=unix:///nonexistent/docker.sock")
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	r := result{job: j, tests: map[string]outcome{}}
	out, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		r.err = err
		return r
	}
	read(out, &r)
	r.err = cmd.Wait()
	r.took = time.Since(start)
	r.output += stderr.String()
	if r.err == nil {
		r.output = stderr.String()
		r.err = missing(r)
	}
	return r
}

// missing: a listed test without a result is a failure, never a silent gap.
func missing(r result) error {
	var gone []string
	for _, t := range r.job.tests {
		if _, ok := r.tests[t]; !ok {
			gone = append(gone, t)
		}
	}
	if len(gone) > 0 {
		return fmt.Errorf("%d listed tests didn't run: %s", len(gone), strings.Join(gone, ", "))
	}
	return nil
}

// read takes go test -json's events: every top-level test's result, and the output of what
// failed or never ended (a panic, a timeout, a build error).
func read(events io.Reader, r *result) {
	outputs, order, passed := map[string]*strings.Builder{}, []string{}, map[string]bool{}
	in := bufio.NewReader(events)
	for {
		line, err := in.ReadBytes('\n')
		if len(line) > 0 {
			var ev struct {
				Action, Package, ImportPath, Test, Output string
				Elapsed                                   float64
			}
			if json.Unmarshal(line, &ev) != nil {
				ev.Action, ev.Output = "output", string(line)
			}
			switch ev.Action {
			case "output", "build-output":
				if outputs[ev.Test] == nil {
					outputs[ev.Test] = &strings.Builder{}
					order = append(order, ev.Test)
				}
				outputs[ev.Test].WriteString(ev.Output)
				if ev.Test == "" && strings.HasPrefix(ev.Output, "ok ") && strings.Contains(ev.Output, "(cached)") {
					r.cached = true
				}
			case "pass", "skip", "fail":
				passed[ev.Test] = ev.Action != "fail"
				if ev.Test != "" && !strings.Contains(ev.Test, "/") {
					r.tests[ev.Test] = outcome{ev.Action, time.Duration(ev.Elapsed * float64(time.Second))}
				}
			}
		}
		if err != nil {
			break
		}
	}
	var b strings.Builder
	for _, t := range order {
		if !passed[t] {
			b.WriteString(outputs[t].String())
		}
	}
	r.output = b.String()
}

func printResult(w io.Writer, r result) {
	word, took := "ok  ", fmt.Sprintf("%.1fs", r.took.Seconds())
	if r.err != nil {
		word = "FAIL"
	} else if r.cached {
		took = "cached"
	}
	name := r.job.pkg
	if r.job.shard != "" {
		name += " " + r.job.shard
	}
	fmt.Fprintf(w, "%s %-28s %4d passed %3d skipped  %s\n", word, name, r.count("pass"), r.count("skip"), took)
	if r.output != "" {
		fmt.Fprintln(w, strings.TrimRight(r.output, "\n"))
	}
	if r.err != nil {
		fmt.Fprintf(w, "%s: %v\n", name, r.err)
	}
}

func report(results []result, times timings, pkgs []string, o options, took time.Duration) error {
	var pass, skip int
	var failed []string
	for _, r := range results {
		pass, skip = pass+r.count("pass"), skip+r.count("skip")
		n := 0
		for _, t := range sortedKeys(r.tests) {
			if r.tests[t].action == "fail" {
				failed = append(failed, r.job.pkg+" "+t)
				n++
			}
		}
		if r.err != nil && n == 0 { // (it didn't build, crashed, or left tests out)
			failed = append(failed, strings.TrimSpace(r.job.pkg+" "+r.job.shard))
		}
	}
	fmt.Printf("%d passed, %d skipped, %d failed in %s (%d at once)\n", pass, skip, len(failed), took.Round(time.Second), o.procs)
	if len(failed) > 0 {
		return fmt.Errorf("failed:\n  %s", strings.Join(failed, "\n  "))
	}
	if !o.record {
		return nil
	}
	return os.WriteFile(filepath.FromSlash(timingsFile), []byte(recorded(times, results).String()), 0o644)
}

// recorded is the timings with this run's packages replaced by what they took. A test skipped
// here (no Docker, say) keeps the time it had.
func recorded(old timings, results []result) timings {
	t := timings{}
	for pkg, tests := range old {
		t[pkg] = tests
	}
	for _, r := range results {
		now := map[string]time.Duration{}
		for test, o := range r.tests {
			if o.action == "skip" {
				if d, ok := old[r.job.pkg][test]; ok {
					now[test] = d
				}
			} else if o.elapsed >= recordOver {
				now[test] = o.elapsed
			}
		}
		t[r.job.pkg] = now
	}
	return t
}
