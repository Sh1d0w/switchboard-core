package core

import (
	"fmt"
	"testing"
)

// The watchdog's progress is the work tree moving, documentation included (the run line's
// filters are the ledger's), but not a check's own output: the same failing test run fifty
// times, rewriting its coverage report each time, is fifty idle calls with repeated results.
func TestProgressDocsAndCheckOutput(t *testing.T) {
	var p progress
	p.started(toolStep{Tree: "t0", Head: "h0"})
	for i := 1; i <= 50; i++ {
		st, _ := p.observe(toolStep{Kind: "edit", Status: "completed", Title: "docs/guide.md",
			Input: fmt.Sprintf(`{"filePath":"/work/app/docs/guide.md","oldString":"a%d","newString":"b%d"}`, i, i),
			Tree:  fmt.Sprintf("d%d", i), Head: "h0", TreeChanged: []string{"app/docs/guide.md"}})
		if st.idle != 0 {
			t.Fatalf("docs edit %d: idle %d", i, st.idle)
		}
	}

	p = progress{}
	p.started(toolStep{Tree: "t0", Head: "h0"})
	p.observe(toolStep{Kind: "edit", Status: "completed", Title: "src/cache.ts", Input: `{"filePath":"/work/app/src/cache.ts","oldString":"a","newString":"b"}`,
		Tree: "t1", Head: "h0", TreeChanged: []string{"app/src/cache.ts"}})
	var st stall
	stalled := false
	for i := 1; i <= 50; i++ {
		exit := 1
		st, stalled = p.observe(toolStep{Kind: "execute", Status: "completed", Title: "npm test -- --coverage", Input: `{"command":"npm test -- --coverage"}`,
			Exit: &exit, Output: "FAIL src/cache.test.ts\n  expected 2, got 3", Tree: fmt.Sprintf("c%d", i), Head: "h0",
			TreeChanged: []string{"app/coverage/index.html", "app/coverage/lcov.info"}})
		if stalled {
			break
		}
	}
	if !stalled || st.why != "repeats" || st.idle < progressRepeatIdle {
		t.Errorf("the same failing check, its coverage rewritten each time: stalled %v %+v", stalled, st)
	}
}
