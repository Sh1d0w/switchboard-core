package core

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Switchboard's build cache is pruned with `docker builder prune --filter description~=…`
// (its own steps only: other work on a shared Docker keeps its cache). Older buildx (Debian's
// docker-buildx 0.13 with docker.io 26.1.5, measured 2026-12-12) sends that filter as
// "description~==…", which BuildKit refuses ("failed to parse prune filters … unsupported
// operator"). There the same records are found by listing the cache (`docker buildx du
// --verbose`), matching their descriptions here with the same pattern and age, and pruning
// them one id at a time (that buildx refuses several id filters: "filters expect only one
// value"), children before their parents (BuildKit keeps a record another one builds on).
// Never a prune by age alone: that would take the user's own build cache too.
//
// Docker's id filter is a pattern, matched anywhere in a record's id (measured on 26.1.5:
// `--filter id=e` pruned every record with an e in its id), so each prune names one whole id,
// anchored (id=^…$), and only an id as BuildKit makes them (25 letters and digits) is ever
// given: the listing's text is partly a build step's own, and a short "id" read from it would
// otherwise take the user's cache with it.

// cacheDocker runs docker for the build cache's prunes (tests replace it).
var cacheDocker = docker

// noDescFilter: the Docker versions (the daemon's, `docker version`) whose prune refused the
// description filter, so the listing is used at once.
var noDescFilter = struct {
	sync.Mutex
	v map[string]bool
}{v: map[string]bool{}}

// maxIDPrunes bounds one fallback prune's docker calls (one a record); the rest waits for the
// next prune.
const maxIDPrunes = 2000

// descFilterRefused: the prune failed because its buildx can't send the description filter.
func descFilterRefused(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "description~") && (strings.Contains(s, "failed to parse prune filters") ||
		strings.Contains(s, "unsupported operator") || strings.Contains(s, "invalid filter"))
}

// pruneMatching removes the build cache records whose description matches pattern, unused for
// at least age (0: however recent), and returns what Docker says that freed.
func pruneMatching(ctx context.Context, pattern string, age time.Duration) (int64, error) {
	ver, _ := cacheDocker(ctx, "version", "--format", "{{.Server.Version}}")
	noDescFilter.Lock()
	listed := ver != "" && noDescFilter.v[ver]
	noDescFilter.Unlock()
	if !listed {
		args := []string{"builder", "prune", "-a", "-f"}
		if age > 0 {
			args = append(args, "--filter", "until="+age.String())
		}
		out, err := cacheDocker(ctx, append(args, "--filter", "description~="+pattern)...)
		if !descFilterRefused(err) {
			return totalFreed(out), err
		}
		if ver != "" {
			noDescFilter.Lock()
			if !noDescFilter.v[ver] {
				log.Printf("build cache: Docker %s can't filter it by description (%v): its records are listed and pruned one by one", ver, err)
			}
			noDescFilter.v[ver] = true
			noDescFilter.Unlock()
		}
	}
	return pruneListed(ctx, pattern, age, time.Now())
}

// pruneListed is pruneMatching by listing the records and pruning them by id.
func pruneListed(ctx context.Context, pattern string, age time.Duration, now time.Time) (int64, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return 0, err
	}
	out, err := cacheDocker(ctx, "buildx", "du", "--verbose")
	if err != nil {
		return 0, fmt.Errorf("listing the build cache: %w", err)
	}
	recs := parseBuildxDU(out)
	// (a description is a build step's text, a project's Dockerfile can put lines in it that
	// read as a record of their own: an id listed twice is never pruned, as the real record
	// is listed too, and an id is 25 letters and digits, as BuildKit makes them: anything
	// else isn't a record's id, and Docker would match a shorter one inside other ids)
	seen := map[string]int{}
	for _, r := range recs {
		seen[r.ID]++
	}
	var pick []cacheRecord
	for _, r := range recs {
		if !cacheID.MatchString(r.ID) || seen[r.ID] > 1 || r.InUse || !re.MatchString(r.Description) {
			continue
		}
		if age > 0 {
			ago, ok := r.unusedFor(now)
			if !ok || ago < age {
				continue
			}
		}
		pick = append(pick, r)
	}
	var freed int64
	var first error
	for i, r := range childrenFirst(pick) {
		if i >= maxIDPrunes || ctx.Err() != nil {
			break
		}
		o, err := cacheDocker(ctx, "builder", "prune", "-a", "-f", "--filter", "id=^"+r.ID+"$") // (the whole id: Docker matches a pattern)
		if err != nil {
			if first == nil {
				first = err
			}
			continue
		}
		freed += totalFreed(o)
	}
	return freed, first
}

// cacheID is a build cache record's id as BuildKit makes them (identity.NewID: 25 base-36
// characters), and nothing a pattern or an argument could be made of.
var cacheID = regexp.MustCompile(`^[a-z0-9]{25}$`)

// totalFreed is the "Total:" of a prune's output (0 when none).
func totalFreed(out string) int64 {
	if i := strings.LastIndex(out, "Total:"); i >= 0 {
		return int64(parseDockerSize(strings.TrimSpace(out[i+len("Total:"):])))
	}
	return 0
}

// cacheRecord is one record of `docker buildx du --verbose`.
type cacheRecord struct {
	ID, Description string
	Parents         []string
	Created         time.Time // zero: not read
	LastUsed        string    // as buildx says it ("3 hours ago"; "" when never used)
	InUse           bool
}

// unusedFor is how long ago r was last used (made, if never), as a lower bound; false when
// that can't be read.
func (r cacheRecord) unusedFor(now time.Time) (time.Duration, bool) {
	if r.LastUsed != "" {
		return agoDuration(r.LastUsed)
	}
	if r.Created.IsZero() {
		return 0, false
	}
	return now.Sub(r.Created), true
}

// parseBuildxDU reads `docker buildx du --verbose`: records of "Key: value" lines (tabs or
// spaces after the colon: 0.13 has tabs, 0.39 spaces), apart by blank lines; a record's
// parents as "Parent: id" (0.13) or "Parents:" and " - id" lines (newer); a description that
// runs over lines (a RUN with newlines) goes on until the next known key. A record starts at
// its "ID:" line: lines before one (the totals at the end, or what a build step's text left
// after a blank line of its own) belong to no record, and never to the next one.
func parseBuildxDU(out string) []cacheRecord {
	var recs []cacheRecord
	var cur *cacheRecord
	key := ""
	flush := func() {
		if cur != nil && cur.ID != "" {
			cur.Description = strings.TrimRight(cur.Description, "\n")
			recs = append(recs, *cur)
		}
		cur, key = nil, ""
	}
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			if key == "Description" && cur != nil { // (a blank line inside a description: the record goes on)
				cur.Description += "\n"
				continue
			}
			flush()
			continue
		}
		if cur == nil {
			if !strings.HasPrefix(line, "ID:") {
				continue
			}
			cur = &cacheRecord{}
		}
		if rest, ok := strings.CutPrefix(strings.TrimLeft(line, " \t"), "- "); ok && key == "Parents" && strings.HasPrefix(line, " ") {
			cur.Parents = append(cur.Parents, strings.TrimSpace(rest))
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok || !knownDUKey[k] {
			if key == "Description" { // (the description's next line)
				cur.Description += "\n" + line
			}
			continue
		}
		v = strings.TrimSpace(v)
		cur.Description = strings.TrimRight(cur.Description, "\n") // (blank lines a description ended with)
		key = k
		switch k {
		case "ID":
			if cur.ID != "" { // (no blank line between records)
				flush()
				cur, key = &cacheRecord{}, k
			}
			cur.ID = v
		case "Parent":
			if v != "" {
				cur.Parents = append(cur.Parents, v)
			}
		case "Parents":
			for _, p := range strings.Fields(v) {
				cur.Parents = append(cur.Parents, p)
			}
		case "Created at":
			if t, err := time.Parse("2006-01-02 15:04:05.999999999 -0700 MST", v); err == nil {
				cur.Created = t
			}
		case "Description":
			cur.Description = v
		case "Last used":
			cur.LastUsed = v
		case "In use":
			cur.InUse = v == "true"
		}
	}
	flush()
	return recs
}

var knownDUKey = map[string]bool{"ID": true, "Parent": true, "Parents": true, "Created at": true, "Mutable": true,
	"Reclaimable": true, "Shared": true, "Size": true, "Description": true, "Usage count": true, "Last used": true,
	"Type": true, "In use": true, "Private": true, "Total": true}

// agoDuration reads a "… ago" of Docker's (go-units' HumanDuration) as the least time it can
// mean: "Less than a second ago" 0, "About a minute ago" 1 minute, "3 hours ago" 3 hours,
// "2 weeks ago" 14 days, "5 months ago" 150 days.
func agoDuration(s string) (time.Duration, bool) {
	s = strings.ToLower(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), "ago")))
	switch s {
	case "less than a second", "now", "just now":
		return 0, true
	case "about a minute":
		return time.Minute, true
	case "about an hour":
		return time.Hour, true
	}
	f := strings.Fields(s)
	if len(f) != 2 {
		return 0, false
	}
	n, err := strconv.Atoi(f[0])
	if err != nil || n < 0 {
		return 0, false
	}
	unit := map[string]time.Duration{"second": time.Second, "minute": time.Minute, "hour": time.Hour,
		"day": 24 * time.Hour, "week": 7 * 24 * time.Hour, "month": 30 * 24 * time.Hour, "year": 365 * 24 * time.Hour}[strings.TrimSuffix(f[1], "s")]
	if unit == 0 {
		return 0, false
	}
	return time.Duration(n) * unit, true
}

// childrenFirst orders records so that none comes before a record of the list built on it
// (BuildKit keeps a parent while a child is there).
func childrenFirst(recs []cacheRecord) []cacheRecord {
	left := map[string]bool{}
	for _, r := range recs {
		left[r.ID] = true
	}
	out := make([]cacheRecord, 0, len(recs))
	for len(out) < len(recs) {
		// the records no record still left builds on
		parentOfLeft := map[string]bool{}
		for _, r := range recs {
			if left[r.ID] {
				for _, p := range r.Parents {
					parentOfLeft[p] = true
				}
			}
		}
		n := len(out)
		for _, r := range recs {
			if left[r.ID] && !parentOfLeft[r.ID] {
				out = append(out, r)
			}
		}
		for _, r := range out[n:] {
			delete(left, r.ID)
		}
		if len(out) == n { // (a loop, which BuildKit can't have: the rest as they are)
			for _, r := range recs {
				if left[r.ID] {
					out = append(out, r)
					delete(left, r.ID)
				}
			}
		}
	}
	return out
}
