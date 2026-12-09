package ui

import (
	"encoding/json"
	"io"
	"os/exec"
	"strings"
	"testing"
)

// module is this repo's Go module (go.mod).
const module = "github.com/Sh1d0w/switchboard-core"

// Only internal/ui/tui imports Charm (bubbletea, lipgloss, huh, bubbles and their charm.land /
// github.com/charmbracelet modules), in its code or its tests; internal/ui itself imports only
// the standard library, so Charm stays removable and its size measurable
// (docs/site/contributing/dependencies.md). ci.yml runs it as its own step.
func TestOnlyTUIImportsCharm(t *testing.T) {
	cmd := exec.Command("go", "list", "-json=ImportPath,Imports,TestImports,XTestImports", module+"/...")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	dec := json.NewDecoder(strings.NewReader(string(out)))
	seen := 0
	for {
		var p struct {
			ImportPath                         string
			Imports, TestImports, XTestImports []string
		}
		if err := dec.Decode(&p); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		seen++
		tui := p.ImportPath == module+"/internal/ui/tui"
		for _, list := range [][]string{p.Imports, p.TestImports, p.XTestImports} {
			for _, imp := range list {
				charm := strings.HasPrefix(imp, "charm.land/") || strings.HasPrefix(imp, "github.com/charmbracelet/")
				if charm && !tui {
					t.Errorf("%s imports %s: only internal/ui/tui may", p.ImportPath, imp)
				}
			}
		}
		if p.ImportPath == module+"/internal/ui" {
			for _, imp := range p.Imports {
				if strings.Contains(strings.Split(imp, "/")[0], ".") {
					t.Errorf("internal/ui imports %s: the standard library only", imp)
				}
			}
		}
	}
	if seen < 8 {
		t.Fatalf("listed %d packages", seen)
	}
}
