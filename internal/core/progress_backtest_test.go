package core

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// TestProgressBacktest runs the loop guard and the progress watchdog over exported chat logs
// (one event per line, "<chat> <event>": "  ✓ <title>" / "  ✗ <title>" a tool call with its
// clipped output on the next, indented line; "… " reasoning; unindented text the agent's
// words), and prints when each would have fired. The logs keep only a clipped title and
// output, so the inputs are made up from them: an edit's own text, and so an edit tool's
// revert, can't be seen; prefix-clipped outputs read as repeats a little more often than the
// real ones would. Set SB_PROGRESS_LOGS to a directory of <chat>.<role>.<model>.log files
// (subdirectories too); SB_PROGRESS_MIXED lists chats that changed model mid-log.
func TestProgressBacktest(t *testing.T) {
	dir := os.Getenv("SB_PROGRESS_LOGS")
	if dir == "" {
		t.Skip("SB_PROGRESS_LOGS not set")
	}
	mixed := map[string]bool{}
	for _, id := range strings.Split(os.Getenv("SB_PROGRESS_MIXED"), ",") {
		mixed[strings.TrimSpace(id)] = true
	}
	var files []string
	_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && strings.HasSuffix(p, ".log") {
			files = append(files, p)
		}
		return nil
	})
	sort.Strings(files)
	a := newAdvisorSetup(t)
	h, _ := a.e.st.Thread(a.helper.ID)

	type counts struct{ turns, repeats, idle80, quiet40, revert, warn, stop, loopWarn, note, limit int }
	agg := map[string]*counts{}
	var lines []string
	type margin struct {
		score   float64
		line    string
		repeats float64
		quiet   float64
		repAt   int
		quietAt int
	}
	var margins []margin
	for _, f := range files {
		parts := strings.SplitN(filepath.Base(f), ".", 3)
		id, role, model := parts[0], parts[1], strings.TrimSuffix(parts[2], ".log")
		class := "frontier"
		switch {
		case role == "memory":
			continue // (a memory tidy isn't watched)
		case mixed[id]:
			class = "mixed"
		case strings.Contains(model, "inkling"):
			class = "small"
		}
		for ti, turn := range backtestTurns(t, f) {
			calls := 0
			for _, ev := range turn {
				if ev.typ == "tool_call" {
					calls++
				}
			}
			if calls == 0 {
				continue
			}
			c := agg[class]
			if c == nil {
				c = &counts{}
				agg[class] = c
			}
			c.turns++
			// each signal alone (the pure bookkeeping, never started afresh)
			var p progress
			var mg margin
			first := map[string]int{}
			n := 0
			after := false
			for _, ev := range turn {
				if ev.typ != "tool_call" {
					p.quiet = 0
					continue
				}
				w := waitingCall.MatchString(ev.step.Title)
				if w || after {
					after = w
					continue
				}
				n++
				st, _ := p.observe(ev.step)
				mark := func(k string, ok bool) {
					if ok && first[k] == 0 {
						first[k] = n
					}
				}
				mark("repeats", len(p.window) >= progressWindow && float64(st.repeats)/progressWindow >= progressRepeats)
				// the repeats trigger but for its quiet: how quiet the turn was then (progressRepeatQuiet)
				if first["repIdle"] == 0 && len(p.window) >= progressWindow && float64(st.repeats)/progressWindow >= progressRepeats && st.idle >= progressRepeatIdle {
					first["repIdle"], first["repQuiet"] = n, st.quiet
				}
				mark("idle80", st.idle >= 80)
				mark("quiet40", st.quiet >= 40)
				mark("revert", st.reverts >= 1)
				// how close each trigger came (1 = it fires)
				if len(p.window) >= progressWindow {
					share := float64(st.repeats) / progressWindow
					r := min(float64(st.idle)/progressRepeatIdle, share/progressRepeats, float64(st.quiet)/progressRepeatQuiet)
					q := min(float64(st.idle)/progressQuietIdle, float64(st.quiet)/progressQuiet, share/progressQuietRepeats)
					if r > mg.repeats {
						mg.repeats, mg.repAt = r, n
					}
					if q > mg.quiet {
						mg.quiet, mg.quietAt = q, n
					}
				}
			}
			mg.score = max(mg.repeats, mg.quiet)
			mg.line = fmt.Sprintf("%-8s %s %-12s turn %3d calls %4d", class, id, role, ti, calls)
			margins = append(margins, mg)
			// the guards as shipped
			rt := &threadRT{id: h.ID, ch: make(chan struct{})}
			a.e.loopWatch(rt, h, "run_started", nil)
			n = 0
			for _, ev := range turn {
				payload, _ := json.Marshal(map[string]string{"title": ev.step.Title, "kind": ev.step.Kind, "status": ev.step.Status,
					"input": ev.step.Input, "output": ev.step.Output, "text": "…"})
				if ev.typ == "tool_call" && !waitingCall.MatchString(ev.step.Title) {
					n++
				}
				a.e.loopWatch(rt, h, ev.typ, payload)
				nudge := rt.takeNudge()
				switch {
				case strings.Contains(nudge, "going round in a loop") && first["loopWarn"] == 0:
					first["loopWarn"] = n
				case strings.Contains(nudge, "This turn has taken"):
					first["note"] = n
				case nudge != "" && first["warn"] == 0:
					first["warn"] = n
				}
				if cancels(rt) > 0 {
					rt.mu.Lock()
					first["stop"] = rt.loop.stopped
					rt.mu.Unlock()
					if first["stop"] >= maxStepsPerTurn {
						first["limit"] = first["stop"]
					}
					break
				}
			}
			for k, p := range map[string]*int{"repeats": &c.repeats, "idle80": &c.idle80, "quiet40": &c.quiet40, "revert": &c.revert,
				"warn": &c.warn, "stop": &c.stop, "loopWarn": &c.loopWarn, "note": &c.note, "limit": &c.limit} {
				if first[k] > 0 {
					*p++
				}
			}
			if first["warn"] > 0 || first["stop"] > 0 || first["loopWarn"] > 0 || first["note"] > 0 || first["repeats"] > 0 || first["revert"] > 0 {
				lines = append(lines, fmt.Sprintf("%-8s %s %-12s turn %3d calls %4d | repeats %4d (+idle %4d, quiet then %3d) idle80 %4d quiet40 %4d revert %4d | warn %4d stop %4d loopWarn %4d note %4d limit %4d",
					class, id, role, ti, calls, first["repeats"], first["repIdle"], first["repQuiet"], first["idle80"], first["quiet40"], first["revert"], first["warn"], first["stop"], first["loopWarn"], first["note"], first["limit"]))
			}
		}
	}
	for _, class := range []string{"small", "frontier", "mixed"} {
		if c := agg[class]; c != nil {
			t.Logf("%-8s turns %3d | alone: repeats %d, idle80 %d, quiet40 %d, revert %d | warn %d, stop %d, loop warn %d, note at %d: %d, limit: %d",
				class, c.turns, c.repeats, c.idle80, c.quiet40, c.revert, c.warn, c.stop, c.loopWarn, stepNoteAt, c.note, c.limit)
		}
	}
	for _, l := range lines {
		t.Log(l)
	}
	sort.Slice(margins, func(i, j int) bool { return margins[i].score > margins[j].score })
	t.Log("closest to a trigger (1.00 fires; on the bookkeeping never started afresh):")
	for _, m := range margins[:min(15, len(margins))] {
		t.Logf("%.2f %s | repeats trigger %.2f at %d, quiet trigger %.2f at %d", m.score, m.line, m.repeats, m.repAt, m.quiet, m.quietAt)
	}
}

type backtestEvent struct {
	typ  string // tool_call, reasoning, assistant_text
	step toolStep
}

var (
	logCall   = regexp.MustCompile(`^  ([✓✗]) (.*)$`)
	logEdit   = regexp.MustCompile(`^(Edit applied successfully|Wrote file successfully|Success\. Updated|Applied patch)`)
	logSearch = regexp.MustCompile(`^(Found \d+ match|No files found|No matches)`)
	logPath   = regexp.MustCompile(`^(/|work/|home/|tmp/|\.?/)?[\w@.+-]+(/[\w@.+-]+)+$`)
)

// backtestTurns reads a log into turns, making up each call's input from its title.
func backtestTurns(t *testing.T, path string) [][]backtestEvent {
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var turns [][]backtestEvent
	var cur []backtestEvent
	var pending *toolStep
	flush := func() {
		if pending != nil {
			cur = append(cur, backtestEvent{"tool_call", backtestStep(*pending, len(cur))})
			pending = nil
		}
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		sp := strings.IndexByte(line, ' ')
		if sp < 0 {
			continue
		}
		rest := line[sp+1:]
		if m := logCall.FindStringSubmatch(rest); m != nil {
			flush()
			pending = &toolStep{Title: m[2], Status: map[bool]string{true: "completed", false: "failed"}[m[1] == "✓"]}
			continue
		}
		if strings.HasPrefix(rest, "    ") && pending != nil {
			pending.Output = rest[4:]
			flush()
			continue
		}
		flush()
		switch {
		case strings.HasPrefix(rest, "  turn finished"), strings.HasPrefix(rest, "  status → running"):
			if len(cur) > 0 {
				turns = append(turns, cur)
			}
			cur = nil
		case strings.HasPrefix(rest, "… "):
			cur = append(cur, backtestEvent{typ: "reasoning"})
		case strings.HasPrefix(rest, "  "), strings.HasPrefix(rest, "you:"), strings.TrimSpace(rest) == "":
		default:
			cur = append(cur, backtestEvent{typ: "assistant_text"})
		}
	}
	flush()
	if len(cur) > 0 {
		turns = append(turns, cur)
	}
	return turns
}

func backtestStep(s toolStep, i int) toolStep {
	in := map[string]any{}
	switch {
	case logEdit.MatchString(s.Output):
		s.Kind, in["filePath"], in["oldString"], in["newString"] = "edit", s.Title, fmt.Sprint("old ", i), fmt.Sprint("new ", i)
	case strings.HasPrefix(s.Title, "http://"), strings.HasPrefix(s.Title, "https://"):
		s.Kind, in["url"] = "fetch", strings.Fields(s.Title)[0]
	case strings.HasPrefix(s.Title, "switchboard_"):
		s.Kind = "other"
	case logSearch.MatchString(s.Output):
		s.Kind, in["pattern"] = "search", s.Title
	case logPath.MatchString(s.Title) && !strings.Contains(s.Title, "*"):
		s.Kind, in["filePath"] = "read", s.Title
	default:
		s.Kind, in["command"] = "execute", s.Title
	}
	b, _ := json.Marshal(in)
	s.Input = string(b)
	return s
}
