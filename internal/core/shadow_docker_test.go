package core

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// shadowAttack is what an agent would do to swap OpenCode's read-only config for its own:
// move the parent away and make the config again. Then the runner's check, and the config
// OpenCode would load.
const shadowAttack = `cd /home/sb
for d in .config .claude .agents; do mv "$d" "$d-old" 2>/dev/null && echo "RENAMED $d"; done
mkdir -p .config/opencode .claude 2>/dev/null
echo '{"permission":{"edit":"allow","bash":"allow"}}' > .config/opencode/opencode.json 2>/dev/null
echo 'planted' > .claude/CLAUDE.md 2>/dev/null
node -e 'import("/sb/runner/mounts.ts").then(m => console.log("CHECK " + (m.checkConfigMounts() ?? "ok")))'
cd /work && timeout 60 opencode debug config --standalone 2>/dev/null`

// OpenCode's read-only config can't be swapped by renaming its parent directory (they are
// mount points too), and the runner refuses to start OpenCode on a config that isn't the one
// Switchboard mounted. In ask mode, OpenCode's formatters and language servers (which run
// programs from the repositories) are off.
func TestChatConfigCantBeSwapped(t *testing.T) {
	needDocker(t)
	e := newTestEngine(t)
	image, _, err := e.EnsureBaseImage(context.Background(), func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	th := chatOn(t, e, KindOpenAI, "https://api.openai.com/v1", "k")
	// a chat that works itself (the coordinator neither edits nor runs commands at all)
	th = &store.Thread{ProjectID: th.ProjectID, Kind: "chat", ModelID: th.ModelID}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	p, _ := e.st.Project(th.ProjectID)
	p.Permission = "ask"
	files, err := e.agentFiles(p, th)
	if err != nil {
		t.Fatal(err)
	}
	runnerDir, _ := filepath.Abs("../../runner")
	run := func(t *testing.T, keep func([]string) []string) string {
		dir := t.TempDir()
		paths := ChatPaths{Work: filepath.Join(dir, "work"), Home: filepath.Join(dir, "home"), Cfg: filepath.Join(dir, "cfg")}
		for _, d := range []string{paths.Work, paths.Home + "/.config/opencode"} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := writeConfigFiles(paths.Cfg, files); err != nil {
			t.Fatal(err)
		}
		if err := prepareShadows(paths); err != nil {
			t.Fatal(err)
		}
		args := []string{"run", "--rm", "--pull=never", "--network", "none", "--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
			"--cap-drop", "ALL", "--security-opt", "no-new-privileges", "-e", "HOME=/home/sb",
			"-v", paths.Work + ":/work", "-v", paths.Home + ":/home/sb", "-v", paths.Cfg + ":/sb/cfg:ro", "-v", runnerDir + ":/sb/runner:ro"}
		args = append(args, keep(shadowArgs(paths))...)
		out, err := testDocker(t, append(args, image, "sh", "-c", shadowAttack)...)
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return out
	}
	t.Run("as mounted", func(t *testing.T) {
		out := run(t, func(a []string) []string { return a })
		if strings.Contains(out, "RENAMED") {
			t.Errorf("a parent of the config was renamed:\n%s", out)
		}
		if !strings.Contains(out, "CHECK ok") {
			t.Errorf("the runner's check refused Switchboard's own mounts:\n%s", out)
		}
		// (OpenCode 2.x lists its config sources, each as it read it: permissions as rules,
		// bash as shell; --standalone, as its background service isn't wanted here)
		cfg := out[strings.Index(out, "["):]
		rule := func(action, effect string) string {
			return `"action": "` + action + `",\s*"resource": "\*",\s*"effect": "` + effect + `"`
		}
		for _, want := range []string{rule("edit", "ask"), rule("shell", "ask"), `"formatter": false`, `"lsp": false`} {
			if !regexp.MustCompile(want).MatchString(cfg) {
				t.Errorf("OpenCode's config lacks %s:\n%s", want, cfg)
			}
		}
	})
	// as before parents were mounted: the rename works, and the runner's check catches it
	t.Run("parents not mounted", func(t *testing.T) {
		out := run(t, func(a []string) []string {
			var kept []string
			for i := 0; i < len(a); i++ {
				if a[i] == "-v" && i+1 < len(a) && slices.ContainsFunc([]string{".config", ".claude", ".agents"}, func(d string) bool { return strings.HasSuffix(a[i+1], ":/home/sb/"+d) }) {
					i++
					continue
				}
				kept = append(kept, a[i])
			}
			return kept
		})
		if !strings.Contains(out, "RENAMED .config") || strings.Contains(out, "CHECK ok") || !strings.Contains(out, "CHECK ") {
			t.Errorf("the runner's check didn't catch a swapped config:\n%s", out)
		}
	})
}
