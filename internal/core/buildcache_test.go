package core

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// buildx du --verbose as Debian's docker-buildx 0.13.1 (docker.io 26.1.5) and Docker CE's
// buildx 0.39.1 print it, measured 2026-12-12 (testdata/buildx).
func duSample(t *testing.T, v string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/buildx/du-" + v + ".txt")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestParseBuildxDU(t *testing.T) {
	recs := parseBuildxDU(duSample(t, "0.13"))
	if len(recs) != 8 {
		t.Fatalf("0.13: %d records", len(recs))
	}
	var copyRec cacheRecord
	for _, r := range recs {
		if r.ID == "s6e6eorpfhpeh9lm59y0fe4bg" {
			copyRec = r
		}
	}
	if copyRec.Description != "[3/5] COPY bootstrap.sh /sb/bootstrap.sh" || !slices.Equal(copyRec.Parents, []string{"es7zavvpoywc433msnapd42j4"}) ||
		copyRec.LastUsed != "Less than a second ago" || copyRec.Created.IsZero() {
		t.Fatalf("0.13: %+v", copyRec)
	}

	recs = parseBuildxDU(duSample(t, "0.39"))
	if len(recs) != 57 {
		t.Fatalf("0.39: %d records", len(recs))
	}
	for _, r := range recs {
		if r.ID == "3mt1my3ghihk7qk8ksdqy887q" {
			if !slices.Equal(r.Parents, []string{"8iac7sk48rk06ea751l6r1uy9"}) || r.LastUsed != "3 hours ago" ||
				!strings.HasPrefix(r.Description, "mount / from exec /bin/sh -c whisper-cli --help") {
				t.Fatalf("0.39: %+v", r)
			}
			return
		}
	}
	t.Fatal("0.39: record not read")
}

// A description over several lines, several parents, a record without a blank line before
// it, the totals: read as records, the totals not one.
func TestParseBuildxDUEdges(t *testing.T) {
	out := "ID:\ta\nParents:\n - p1\n - p2\nDescription:\tRUN printf 'x\n\ny'\nmore: text\nLast used:\t2 days ago\nIn use:\ttrue\nID:\tb\nDescription:\tother\n\nShared:\t1B\nTotal:\t1B\n"
	recs := parseBuildxDU(out)
	if len(recs) != 2 || !slices.Equal(recs[0].Parents, []string{"p1", "p2"}) || recs[0].Description != "RUN printf 'x\n\ny'\nmore: text" ||
		recs[0].LastUsed != "2 days ago" || !recs[0].InUse || recs[1].ID != "b" || recs[1].Description != "other" {
		t.Fatalf("%+v", recs)
	}
}

func TestAgoDuration(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"Less than a second ago": 0, "About a minute ago": time.Minute, "5 minutes ago": 5 * time.Minute,
		"About an hour ago": time.Hour, "23 hours ago": 23 * time.Hour, "2 days ago": 48 * time.Hour,
		"3 weeks ago": 21 * 24 * time.Hour, "2 months ago": 60 * 24 * time.Hour, "1 second ago": time.Second,
	} {
		if got, ok := agoDuration(in); !ok || got != want {
			t.Errorf("%q: %v %v", in, got, ok)
		}
	}
	for _, in := range []string{"", "soon", "x hours ago", "3 fortnights ago"} {
		if _, ok := agoDuration(in); ok {
			t.Errorf("%q read", in)
		}
	}
}

// fakeCacheDocker answers version, the prunes and the listing; calls lists what ran.
type fakeCacheDocker struct {
	version, du string
	refuse      bool // the description filter refused, as buildx 0.13 does
	calls       []string
}

func (f *fakeCacheDocker) run(_ context.Context, args ...string) (string, error) {
	c := strings.Join(args, " ")
	f.calls = append(f.calls, c)
	switch {
	case args[0] == "version":
		return f.version, nil
	case args[0] == "buildx":
		return f.du, nil
	case strings.Contains(c, "description~=") && f.refuse:
		return "", errors.New(`docker builder: exit status 1: ERROR: rpc error: code = Unknown desc = failed to parse prune filters [description~==(/sb/x)]: filters: parse error: [description >|~|< ==(/sb/x)]: unsupported operator "~==": invalid argument`)
	case strings.Contains(c, "id="):
		return "ID\tRECLAIMABLE\tSIZE\nx\ttrue\t2kB\nTotal:\t2kB", nil
	}
	return "Total:\t0B", nil
}

func (f *fakeCacheDocker) prunedIDs() []string {
	var ids []string
	for _, c := range f.calls {
		if _, id, ok := strings.Cut(c, "--filter id="); ok {
			ids = append(ids, id)
		}
	}
	return ids
}

func withCacheDocker(t *testing.T, f *fakeCacheDocker) {
	prev := cacheDocker
	cacheDocker = f.run
	noDescFilter.Lock()
	noDescFilter.v = map[string]bool{}
	noDescFilter.Unlock()
	t.Cleanup(func() { cacheDocker = prev })
}

// Docker 26.1.5's buildx refuses the description filter: Switchboard's records are listed and
// pruned one id at a time, children first, the user's own step left; the refusal is
// remembered for that Docker, which is listed at once from then on.
func TestPruneFallback(t *testing.T) {
	f := &fakeCacheDocker{version: "26.1.5+dfsg1", du: duSample(t, "0.13"), refuse: true}
	withCacheDocker(t, f)
	n, err := pruneMatching(context.Background(), switchboardBuildSteps, 0)
	if err != nil {
		t.Fatal(err)
	}
	// the bootstrap RUN, then its COPY (its parent), then the base's mkdir (the COPY's parent)
	want := []string{"wlko9vgo0tl837vw4ib6goq0i", "s6e6eorpfhpeh9lm59y0fe4bg", "es7zavvpoywc433msnapd42j4"}
	if got := f.prunedIDs(); !slices.Equal(got, want) || n != 6000 {
		t.Fatalf("pruned %v (%d bytes)\n%s", got, n, strings.Join(f.calls, "\n"))
	}
	for _, c := range f.calls {
		if strings.Contains(c, "prune") && !strings.Contains(c, "-a -f") {
			t.Fatalf("a prune without -a: %s", c)
		}
	}

	f.calls = nil
	if _, err := pruneMatching(context.Background(), bootstrapSteps, 0); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.calls {
		if strings.Contains(c, "description~=") {
			t.Fatalf("tried the filter again on the same Docker: %v", f.calls)
		}
	}
	if got := f.prunedIDs(); !slices.Equal(got, want[:2]) {
		t.Fatalf("bootstrap only: %v", got)
	}

	// the age rule: nothing in the sample is a day old; an hour picks the 0.39 sample's
	// Switchboard records (3 hours old), never others
	f = &fakeCacheDocker{version: "26.1.5+dfsg1", du: duSample(t, "0.39"), refuse: true}
	withCacheDocker(t, f)
	if _, err := pruneMatching(context.Background(), switchboardBuildSteps, buildCacheAge); err != nil || len(f.prunedIDs()) != 0 {
		t.Fatalf("a day: %v %v", f.prunedIDs(), err)
	}
	f.calls = nil
	if _, err := pruneMatching(context.Background(), switchboardBuildSteps, time.Hour); err != nil {
		t.Fatal(err)
	}
	ids := f.prunedIDs()
	if len(ids) < 3 {
		t.Fatalf("an hour: %v", ids)
	}
	byID := map[string]cacheRecord{}
	for _, r := range parseBuildxDU(f.du) {
		byID[r.ID] = r
	}
	for _, id := range ids {
		if d := byID[id].Description; !strings.Contains(d, "/home/sb") && !strings.Contains(d, "chromium ffmpeg") && !strings.Contains(d, "/out/opencode") &&
			!strings.Contains(d, "ripgrep procps") {
			t.Errorf("pruned someone else's: %q", d)
		}
	}
}

// Docker CE: the filter works, nothing is listed.
func TestPruneWithFilter(t *testing.T) {
	f := &fakeCacheDocker{version: "29.10.2", du: "unused"}
	withCacheDocker(t, f)
	if _, err := pruneMatching(context.Background(), switchboardBuildSteps, buildCacheAge); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 2 || !strings.Contains(f.calls[1], "--filter until=24h0m0s --filter description~=") {
		t.Fatalf("%v", f.calls)
	}
}

func TestChildrenFirst(t *testing.T) {
	recs := []cacheRecord{{ID: "a"}, {ID: "b", Parents: []string{"a"}}, {ID: "c", Parents: []string{"b"}}, {ID: "d", Parents: []string{"x"}}}
	var got []string
	for _, r := range childrenFirst(recs) {
		got = append(got, r.ID)
	}
	if !slices.Equal(got, []string{"c", "d", "b", "a"}) {
		t.Fatalf("%v", got)
	}
}

// A build step's text (a project's Dockerfile writes it) can carry lines that read as a record
// of their own, with another record's id: an id listed twice, or one that isn't BuildKit's, is
// never pruned.
func TestPruneForgedRecord(t *testing.T) {
	du := "ID:\t\tuserrecord0000000000000000\nCreated at:\t2026-12-01 10:00:00.0 +0000 UTC\n" +
		"Size:\t\t1MB\nDescription:\tmount / from exec /bin/sh -c the user's own build\nUsage count:\t1\nLast used:\t3 days ago\nType:\t\tregular\n\n" +
		"ID:\t\tagentrecord000000000000000\nCreated at:\t2026-12-01 10:00:00.0 +0000 UTC\n" +
		"Size:\t\t1MB\nDescription:\tmount / from exec /bin/sh -c cat <<X\n" +
		"Usage count:\t1\nLast used:\t3 days ago\nType:\t\tregular\n\n" +
		"ID:\t\tuserrecord0000000000000000\nDescription:\tSBVM_IMAGE=1\nLast used:\t3 days ago\n\n" +
		"ID:\t\tbad,id=x\nDescription:\tSBVM_IMAGE=1\nLast used:\t3 days ago\n\n" +
		"ID:\t\tsbrecord000000000000000000\nDescription:\tSBVM_IMAGE=1\nX\nUsage count:\t1\nLast used:\t3 days ago\nType:\t\tregular\n"
	f := &fakeCacheDocker{version: "26.1.5+dfsg1", du: du, refuse: true}
	withCacheDocker(t, f)
	if _, err := pruneMatching(context.Background(), switchboardBuildSteps, time.Hour); err != nil {
		t.Fatal(err)
	}
	if got := f.prunedIDs(); !slices.Equal(got, []string{"sbrecord000000000000000000"}) {
		t.Fatalf("pruned %v", got)
	}
}
