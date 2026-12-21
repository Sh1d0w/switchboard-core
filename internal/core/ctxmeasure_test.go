package core

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// TestMeasureContext is a measurement harness, not an assertion. With SB_CTX_MEASURE=<dir>
// it writes, per chat kind, the rendered AGENTS.md, the base prompt and the Switchboard tool
// list it is served, with a len/4 token estimate of each (the estimator OpenCode uses).
func TestMeasureContext(t *testing.T) {
	out := os.Getenv("SB_CTX_MEASURE")
	if out == "" {
		t.Skip("set SB_CTX_MEASURE=<dir>")
	}
	e, _, lead, agent := consultSetup(t)
	p, _ := e.st.Project(lead.ProjectID)
	if src := os.Getenv("SB_CTX_MEMORY"); src != "" {
		ents, err := os.ReadDir(src)
		if err != nil {
			t.Fatal(err)
		}
		for _, ent := range ents {
			b, err := os.ReadFile(filepath.Join(src, ent.Name()))
			if ent.IsDir() || err != nil {
				continue
			}
			if err := e.MemoryWrite(p.ID, lead.ID, ent.Name(), string(b), "seed"); err != nil {
				t.Fatalf("seed %s: %v", ent.Name(), err)
			}
		}
	}
	chat := &store.Thread{ProjectID: p.ID, Kind: "chat", ModelID: p.DefaultModel, Branch: "sb/chat"}
	if err := e.st.CreateThread(chat); err != nil {
		t.Fatal(err)
	}
	ans, err := requestConsultAt(t, e, agent, nil, "Review my work", "")
	if err != nil {
		t.Fatal(err)
	}
	consult := startedConsult(t, e, ans)
	var rows []string
	for _, c := range []struct {
		name string
		th   *store.Thread
	}{{"orchestrator", lead}, {"agent", agent}, {"chat", chat}, {"consult", consult}} {
		th, _ := e.st.Thread(c.th.ID)
		files, err := e.agentFiles(p, th)
		if err != nil {
			t.Fatal(err)
		}
		tools := e.toolsFor(th)
		tb, _ := json.Marshal(tools)
		desc := 0
		per := []string{}
		for _, d := range tools {
			b, _ := json.Marshal(d)
			desc += len(d.Description)
			per = append(per, fmt.Sprintf("%6d %s", len(b)/4, d.Name))
		}
		sort.Sort(sort.Reverse(sort.StringSlice(per)))
		dir := filepath.Join(out, c.name)
		_ = os.MkdirAll(dir, 0o755)
		_ = os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte(files["AGENTS.md"]), 0o644)
		_ = os.WriteFile(filepath.Join(dir, "base.md"), []byte(basePrompt(th)), 0o644)
		_ = os.WriteFile(filepath.Join(dir, "tools.json"), tb, 0o644)
		_ = os.WriteFile(filepath.Join(dir, "tools.txt"), []byte(strings.Join(per, "\n")+"\n"), 0o644)
		rows = append(rows, fmt.Sprintf("%-13s AGENTS.md %6d tok  base %5d tok  %2d tools %6d tok (descriptions %6d)",
			c.name, len(files["AGENTS.md"])/4, len(basePrompt(th))/4, len(tools), len(tb)/4, desc/4))
	}
	_ = os.WriteFile(filepath.Join(out, "summary.txt"), []byte(strings.Join(rows, "\n")+"\n"), 0o644)
	t.Log("\n" + strings.Join(rows, "\n"))
}
