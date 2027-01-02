package trajectory

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestValueKeepsOrderAndRefusesRepeats(t *testing.T) {
	in := `{"z":1.50,"a":{"c":[true,null,"<&>\n"],"b":1e3}}`
	v, err := ParseObject([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	if out, _ := v.MarshalJSON(); string(out) != in {
		t.Errorf("%s, want %s", out, in)
	}
	for _, bad := range []string{``, `"{}"`, `[1]`, `{"a":1,"a":2}`, `{"a":{"b":1,"b":2}}`, `{"a":1`, `{} {}`, "{\"a\":\"x\n…(9 more chars)"} {
		if _, err := ParseObject([]byte(bad)); err == nil {
			t.Errorf("%q was taken", bad)
		}
	}
}

func TestFidelityLevels(t *testing.T) {
	for _, c := range []struct {
		gaps []Gap
		want string
	}{{nil, Full}, {[]Gap{SystemPromptMissing, ToolOutputIncomplete}, Partial}, {[]Gap{SystemPromptMissing, ArgumentsUnavailable}, Degraded}} {
		if got := fidelityOf(c.gaps).Level; got != c.want {
			t.Errorf("%v: %s, want %s", c.gaps, got, c.want)
		}
	}
}

func TestValidateRefusesMalformedRows(t *testing.T) {
	if err := toolRow(`{"a":1}`, "ok").Validate(); err != nil {
		t.Fatal(err)
	}
	for name, spoil := range map[string]func(*Trajectory){
		"another version":        func(x *Trajectory) { x.Version = 2 },
		"no task id":             func(x *Trajectory) { x.TaskID = "" },
		"an unknown split":       func(x *Trajectory) { x.Split = "test" },
		"string arguments":       func(x *Trajectory) { x.Messages[1].ToolCalls[0].Arguments = json.RawMessage(`"{}"`) },
		"null without its gap":   func(x *Trajectory) { x.Messages[1].ToolCalls[0].Arguments = nil },
		"no name without a gap":  func(x *Trajectory) { x.Messages[1].ToolCalls[0].Name = "" },
		"a result's wrong id":    func(x *Trajectory) { x.Messages[2].ToolCallID = "call_2" },
		"a result first":         func(x *Trajectory) { x.Messages[1], x.Messages[2] = x.Messages[2], x.Messages[1] },
		"messages in no turn":    func(x *Trajectory) { x.Turns[0].End = 3 },
		"no final answer":        func(x *Trajectory) { x.Messages, x.Turns[0].End = x.Messages[:3], 3 },
		"an unknown gap":         func(x *Trajectory) { x.Turns[0].Gaps = []Gap{"lost"}; x.SetFidelity() },
		"a gap it doesn't admit": func(x *Trajectory) { x.Turns[0].Gaps = []Gap{TargetRedacted} },
		"a better level":         func(x *Trajectory) { x.Fidelity = Fidelity{Level: Full, Gaps: []Gap{HistoryMissing}} },
		"another outcome":        func(x *Trajectory) { x.Outcome.Completed = false },
	} {
		row := toolRow(`{"a":1}`, "ok")
		spoil(row)
		if row.Validate() == nil {
			t.Errorf("%s: taken", name)
		}
	}
}

// sentence is n distinct words made from tag.
func sentence(tag string, n int) string {
	var w []string
	for i := range n {
		w = append(w, fmt.Sprintf("%s%d", tag, i))
	}
	return strings.Join(w, " ")
}

func textRow(id, prompt, answer string) *Trajectory {
	t := &Trajectory{Schema: Schema, Version: Version, TaskID: "task_" + id, AttemptID: "attempt_" + id, Model: "m", Provenance: Provenance{Project: "p"},
		Messages: []Message{{Role: "user", Content: prompt}, {Role: "assistant", Content: answer}},
		Turns:    []Turn{{First: 0, End: 2, StopReason: "end_turn"}}, Outcome: Outcome{Completed: true, StopReason: "end_turn"}}
	t.SetFidelity(SystemPromptMissing)
	return t
}

type input struct {
	row   *Trajectory
	links []string
}

func finish(t *testing.T, in []input, seed int64, frac float64) ([]*Trajectory, Result, string, []string) {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "spool"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	d := NewDataset(f)
	var reasons []string
	for _, x := range in {
		dropped, err := d.Add(x.row, x.links)
		if err != nil {
			t.Fatal(err)
		}
		if dropped != "" {
			reasons = append(reasons, dropped)
		}
	}
	var out bytes.Buffer
	var rows []*Trajectory
	res, err := d.Finish(&out, seed, frac, func(x *Trajectory) { rows = append(rows, x) })
	if err != nil {
		t.Fatal(err)
	}
	return rows, res, out.String(), reasons
}

func TestDuplicatesAreDropped(t *testing.T) {
	long := sentence("w", 400)
	near := strings.Replace(long, "w200 ", "changed ", 1)
	stopped := textRow("stopped", long, sentence("a", 50))
	stopped.Turns[0].StopReason, stopped.Outcome.StopReason, stopped.Outcome.Completed = "cancelled", "cancelled", false
	rows, res, _, reasons := finish(t, []input{
		{stopped, nil},
		{textRow("1", long, sentence("a", 50)), nil},
		{textRow("2", "  "+strings.ToUpper(long), sentence("a", 50)), nil},
		{textRow("3", near, sentence("a", 50)), nil},
		{textRow("4", long, sentence("b", 400)), nil}, // (another attempt)
	}, 1, 0)
	var ids []string
	for _, r := range rows {
		ids = append(ids, r.TaskID)
	}
	if fmt.Sprint(ids) != "[task_stopped task_1 task_4]" || fmt.Sprint(reasons) != "[exact_duplicate]" || res.NearDuplicates != 1 {
		t.Errorf("kept %v, dropped %v and %d near", ids, reasons, res.NearDuplicates)
	}
	if res.Families != 1 {
		t.Errorf("%d families of one task", res.Families)
	}
}

func TestFamilies(t *testing.T) {
	long := sentence("w", 60)
	for name, c := range map[string]struct {
		in   []input
		want int
	}{
		"nothing shared":          {[]input{{textRow("1", sentence("a", 30), "x"), nil}, {textRow("2", sentence("b", 30), "y"), nil}}, 2},
		"one chat's tree":         {[]input{{textRow("1", sentence("a", 30), "x"), []string{"chat:r"}}, {textRow("2", sentence("b", 30), "y"), []string{"chat:r"}}}, 1},
		"a prompt reworded":       {[]input{{textRow("1", long, "x"), nil}, {textRow("2", strings.Replace(long, "w30 ", "other ", 1), "y"), nil}}, 1},
		"one issue":               {[]input{{textRow("1", "Look at issue 12 please", "x"), nil}, {textRow("2", "https://github.com/o/r/issues/12 is back", "y"), nil}}, 1},
		"an issue and its PR":     {[]input{{textRow("1", "Fix #12", "x"), nil}, {textRow("2", "Something else", "y"), []string{IssueLink("p", "12")}}}, 1},
		"a number that isn't one": {[]input{{textRow("1", "Fix 12 tests", "x"), nil}, {textRow("2", "Fix 12 typos", "y"), nil}}, 2},
		"a short prompt":          {[]input{{textRow("1", "Go on please", "x"), nil}, {textRow("2", "Go on please", "y"), nil}}, 2},
		"through a third":         {[]input{{textRow("1", "one", "x"), []string{"a"}}, {textRow("2", "two", "y"), []string{"b"}}, {textRow("3", "three", "z"), []string{"a", "b"}}}, 1},
	} {
		if _, res, _, _ := finish(t, c.in, 1, 0.5); res.Families != c.want {
			t.Errorf("%s: %d families, want %d", name, res.Families, c.want)
		}
	}
}

// A dropped repeat still joins its own chat to the chat it repeats.
func TestADroppedRepeatJoinsItsChats(t *testing.T) {
	same := sentence("s", 40)
	_, res, _, reasons := finish(t, []input{
		{textRow("1", same, "x"), []string{"chat:a"}},
		{textRow("2", same, "x"), []string{"chat:b"}},
		{textRow("3", "more in b", "y"), []string{"chat:b"}},
	}, 1, 0.5)
	if len(reasons) != 1 || res.Families != 1 {
		t.Errorf("dropped %v, %d families", reasons, res.Families)
	}
}

func TestSplitKeepsFamiliesWhole(t *testing.T) {
	var in []input
	for i := range 40 {
		in = append(in, input{textRow(fmt.Sprintf("%02d", i), sentence(fmt.Sprintf("p%d_", i), 30), sentence(fmt.Sprintf("a%d_", i), 30)),
			[]string{fmt.Sprintf("chat:%d", i/3)}})
	}
	different := false
	var before string
	for seed := range int64(20) {
		rows, res, out, _ := finish(t, in, seed, 0.1)
		where := map[string]string{}
		for _, r := range rows {
			if s, ok := where[r.FamilyID]; ok && s != r.Split {
				t.Fatalf("seed %d: family %s is in %s and %s", seed, r.FamilyID, s, r.Split)
			}
			where[r.FamilyID] = r.Split
		}
		if res.Split.Error != "" || res.Split.Train.Rows == 0 || res.Split.Validation.Rows == 0 || res.Split.Validation.Rows > 8 {
			t.Errorf("seed %d: %+v", seed, res.Split)
		}
		if _, again, same, _ := finish(t, in, seed, 0.1); same != out || again != res {
			t.Errorf("seed %d: not the same twice", seed)
		}
		different = different || before != "" && out != before
		before = out
	}
	if !different {
		t.Error("the seed changes nothing")
	}
}

func TestSplitSaysWhenItCant(t *testing.T) {
	one := []input{{textRow("1", "one", "x"), []string{"chat:a"}}, {textRow("2", "two", "y"), []string{"chat:a"}}}
	rows, res, _, _ := finish(t, one, 1, 0.1)
	if !strings.Contains(res.Split.Error, "one task family") || res.Split.Unassigned != 2 || rows[0].Split != Unassigned {
		t.Errorf("one family: %+v", res.Split)
	}
	if _, res, _, _ := finish(t, nil, 1, 0.1); !strings.Contains(res.Split.Error, "no trajectories") {
		t.Errorf("none: %+v", res.Split)
	}
	if _, res, _, _ := finish(t, one, 1, 0); res.Split.Error != "" || res.Split.Train.Rows != 2 {
		t.Errorf("no validation asked for: %+v", res.Split)
	}
}

// Prefix filtering finds exactly the pairs that comparing all of them does.
func TestSimilarPairsMissNone(t *testing.T) {
	var sets [][]uint64
	for i := range 60 {
		words := strings.Fields(sentence("common", 40) + " " + sentence(fmt.Sprintf("g%d_", i/4), 160))
		for k := range i % 4 * (1 + i/12) { // (0 to 15 words changed)
			words[50+(i+k*9)%140] = fmt.Sprint("y", i, "_", k)
		}
		sets = append(sets, shingles(strings.Join(words, " ")))
	}
	for _, threshold := range []float64{0.5, 0.7, 0.9} {
		var got, want []string
		similarPairs(sets, threshold, func(i, j int) { got = append(got, fmt.Sprint(i, "-", j)) })
		for j := range sets {
			for i := range j {
				if jaccard(sets[i], sets[j]) >= threshold {
					want = append(want, fmt.Sprint(i, "-", j))
				}
			}
		}
		slices.Sort(got)
		slices.Sort(want)
		if len(want) == 0 || !slices.Equal(got, want) {
			t.Errorf("at %v: %d pairs, want %d", threshold, len(got), len(want))
		}
	}
}
