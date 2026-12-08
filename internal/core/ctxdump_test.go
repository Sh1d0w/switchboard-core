package core

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// TestDumpLeanContext is a measurement harness, not an assertion. With SB_CTX_DUMP=<dir>
// (and SB_CTX_MEMORY=<dir> to seed a real project's memory) it writes the coordinator's
// opencode.json, its rendered AGENTS.md and the MCP tool list it is served, so the
// context a request carries can be tokenised item by item, and the config replayed
// through a real OpenCode run. It is what produced the token breakdown that justifies
// the working-context and compactReserve numbers above.
func TestDumpLeanContext(t *testing.T) {
	out := os.Getenv("SB_CTX_DUMP")
	if out == "" {
		t.Skip("set SB_CTX_DUMP=<dir>")
	}
	e := newTestEngine(t)
	pv, _ := e.st.CreateProvider("local", "openai-compatible", "http://127.0.0.1:1/v1", "")
	_ = e.st.SyncModels(pv.ID, []string{"big"}, map[string]store.Caps{"big": {Context: 1_000_000}})
	p := &store.Project{Name: "Switchboard", DefaultModel: pv.ID + "/big", Network: "open",
		Repos: []store.Repo{{Name: "switchboard", URL: "https://example.invalid/sb.git", Branch: "master"},
			{Name: "switchboard-android", URL: "https://example.invalid/a.git", Branch: "main"}}}
	_ = e.st.CreateProject(p)
	lead := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", ModelID: pv.ID + "/big"}
	_ = e.st.CreateThread(lead)

	// the project's real memory and skills, as the live orchestrator has them
	if src := os.Getenv("SB_CTX_MEMORY"); src != "" {
		ents, _ := os.ReadDir(src)
		for _, ent := range ents {
			if ent.IsDir() {
				continue
			}
			b, err := os.ReadFile(filepath.Join(src, ent.Name()))
			if err != nil {
				continue
			}
			if err := e.MemoryWrite(p.ID, lead.ID, ent.Name(), string(b), "seed"); err != nil {
				t.Fatal(err)
			}
		}
	}
	files, err := e.agentFiles(p, lead)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		if content == "" {
			continue
		}
		if err := os.WriteFile(filepath.Join(out, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tools := e.toolsFor(lead)
	b, _ := json.MarshalIndent(tools, "", "  ")
	if err := os.WriteFile(filepath.Join(out, "tools.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("wrote %d tools, AGENTS.md %d bytes to %s", len(tools), len(files["AGENTS.md"]), out)
}
