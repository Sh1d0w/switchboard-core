package core

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// toolsSection is common.md's "Switchboard tools" section in a text: from its heading to the
// next one.
func toolsSection(t *testing.T, s string) string {
	t.Helper()
	i := strings.Index(s, "\n## Switchboard tools")
	if i < 0 {
		t.Fatal("no Switchboard tools section")
	}
	j := strings.Index(s[i+1:], "\n## ")
	if j < 0 {
		t.Fatal("the Switchboard tools section has no end")
	}
	return s[i : i+1+j]
}

// namedTools are the Switchboard tools a text names in code quotes (`memory_edit`, or
// `switchboard_memory_edit`).
func namedTools(s string) map[string]bool {
	out := map[string]bool{}
	for _, m := range backticked.FindAllStringSubmatch(s, -1) {
		if n := strings.TrimPrefix(m[1], "switchboard_"); isToolName(n) {
			out[n] = true
		}
	}
	return out
}

// Every chat's "Switchboard tools" section speaks of the tools it has (toolsFor) and only of
// those: no bullet names a tool the chat lacks, and no tool it has loses the bullet about it.
// Over every kind of chat, with web search on and off, connected tools on and off, and a
// project without network. The connected tools' index ({{MCP}}) comes with their tools.
func TestToolBulletsMatchTools(t *testing.T) {
	template := toolsSection(t, prompt("common"))
	// a bullet's head names Switchboard tools only (a typo there would keep it for everyone)
	heads := map[string][]string{}
	for _, block := range strings.Split(template, "\n- ")[1:] {
		m := toolBulletHead.FindStringSubmatch("- " + block)
		if m == nil {
			continue
		}
		title := strings.SplitN(block, "**", 3)[1]
		for _, b := range backticked.FindAllStringSubmatch(m[1], -1) {
			if !isToolName(b[1]) {
				t.Errorf("the %q bullet's head names %q, which isn't a Switchboard tool", title, b[1])
			}
		}
		if tools := bulletTools("- " + block); len(tools) > 0 {
			heads[title] = tools
		}
	}
	for _, want := range []string{"Memory", "Artifacts", "Web search", "Connected tools", "Automations", "Attach", "Show changes on screen",
		"Wait", "Check back later", "Push and pull requests", "Ready for review", "Ask the user"} {
		if len(heads[want]) == 0 {
			t.Errorf("no tool-keyed bullet %q: %v", want, heads)
		}
	}
	// a chat with every tool reads common.md as it is
	all := map[string]bool{}
	for _, d := range allTools {
		all[d.Name] = true
	}
	if got := toolBullets(prompt("common"), all); got != prompt("common") {
		t.Error("with every tool, the bullets changed")
	}

	type chat struct {
		name string
		th   *store.Thread
	}
	dropped, kept := map[string]bool{}, map[string]bool{} // bullets some chat went without, and had
	for _, c := range []struct {
		network   string
		webOff    bool
		connected bool
	}{{"open", false, false}, {"open", true, false}, {"open", false, true}, {"open", true, true}, {"none", false, true}} {
		t.Run(fmt.Sprintf("network %s, web off %v, connected %v", c.network, c.webOff, c.connected), func(t *testing.T) {
			m := newMcpEnv(t)
			e, p := m.e, m.p
			pv, _ := e.st.CreateProvider("local", "openai-compatible", "http://127.0.0.1:1/v1", "")
			_ = e.st.SyncModels(pv.ID, []string{"big"}, map[string]store.Caps{"big": {Context: 262144}})
			model := pv.ID + "/big"
			if c.connected {
				m.addKeyServer(t, newFakeMCP(t), "")
			}
			if c.webOff {
				_ = e.st.SetSetting(webModeKey, webOff)
			}
			p.Network, p.DefaultModel = c.network, model
			p.Repos = []store.Repo{{Name: "app", URL: "https://example.invalid/app.git", Branch: "main"}}
			if err := e.st.UpdateProject(p); err != nil {
				t.Fatal(err)
			}
			mk := func(th *store.Thread) *store.Thread {
				th.ProjectID, th.ModelID = p.ID, model
				if err := e.st.CreateThread(th); err != nil {
					t.Fatal(err)
				}
				return th
			}
			lead := mk(&store.Thread{Kind: "orchestrator"})
			sub := mk(&store.Thread{Kind: "sub", ParentID: lead.ID, Role: "backend", Branch: "sb/x"})
			own := mk(&store.Thread{Kind: "chat"})
			deep := mk(&store.Thread{Kind: "sub", ParentID: own.ID, Role: "tester"}) // (a user chat's agent: at the depth limit)
			consult := mk(&store.Thread{Kind: "sub", ParentID: sub.ID, Role: "consult", Consult: consultWorking})
			run := mk(&store.Thread{Kind: "chat", Automation: "au_1"})
			tidy := mk(&store.Thread{Kind: "sub", ParentID: lead.ID, Role: "memory"})
			b, _ := json.Marshal(tidyRun{Trigger: "size"})
			_ = e.st.SetSetting(tidyRunKey+tidy.ID, string(b))
			for _, ch := range []chat{{"coordinator", lead}, {"agent", sub}, {"user chat", own}, {"agent of a user chat", deep},
				{"consult", consult}, {"automation run", run}, {"memory tidy", tidy}} {
				have := map[string]bool{} // (its skills' tools included: the instructions don't change as it loads one)
				for _, d := range e.toolsWithSkills(ch.th) {
					have[d.Name] = true
				}
				files, err := e.agentFiles(p, ch.th)
				if err != nil {
					t.Fatal(err)
				}
				md := files["AGENTS.md"]
				got := toolsSection(t, md)
				for n := range namedTools(got) {
					if !have[n] {
						t.Errorf("%s: its tools section names %s, a tool it doesn't have", ch.name, n)
					}
				}
				for title, tools := range heads {
					for _, n := range tools {
						if have[n] && !strings.Contains(got, "- **"+title+"** (") {
							t.Errorf("%s: has %s, but not the %q bullet", ch.name, n, title)
						}
					}
					if !strings.Contains(got, "- **"+title+"** (") {
						dropped[title] = true
					} else {
						kept[title] = true
					}
				}
				index := strings.Contains(md, "## Connected tools\n")
				if index != have[mcpToolsDef.Name] {
					t.Errorf("%s: connected tools' index %v, their tools %v", ch.name, index, have[mcpToolsDef.Name])
				}
				if c.connected && c.network == "open" && ch.name == "agent" && (!have[mcpToolsDef.Name] ||
					strings.Count(md, "## Connected tools\n") != 1 || strings.Count(md, `see "Connected tools" below`) != 1) {
					t.Errorf("agent with a connected server: tools %v, index and bullet not once each", have[mcpToolsDef.Name])
				}
			}
		})
	}
	// (the check runs both ways: each keyed bullet is left out somewhere, save those about tools
	// every chat has)
	for title := range heads {
		if !dropped[title] && title != "Memory" && title != "Ask the user" {
			t.Errorf("the %q bullet is never left out", title)
		}
		if !kept[title] {
			t.Errorf("the %q bullet is never kept", title)
		}
	}
}

// The tools a skill teaches describe themselves in a few lines and name the skill, which
// holds what moved out of their descriptions. Every chat that has one of them can load it.
func TestSkillBackedToolDescriptions(t *testing.T) {
	skillOf := map[string]string{"record": "record-flows", "motion": "motion-video", "design_kit": "design-canvas", "video": "video-edit", "device_start": "android-device"}
	moved := map[string][]string{ // what the descriptions said before, now in the skill
		"record-flows": {"/sb/runner/browser.ts", `click("#menu")`, "text=Settings", "press(\"Escape\")", "drag(from, to)", "wait(1000)",
			"close()", "zoom: 2.77", "1080x1920", "xdotool search --sync --onlyvisible --name", "timeout 30", "mousemove", "xdotool type", "xdotool key",
			"click --repeat 5", "(4: up)", "Start what the app needs in the background first", "last frame", "blank screen", "nothing moving",
			"the command failing", "record again", "attach"},
		"motion-video": {"`new`", "`template`", "`stills`", "`render`", "call `render` again", "sync check", `quality: "draft"`, "music time",
			"switchboard_attach"},
		"video-edit": {"`new`", "`transcript`", "`auto`", "`edit`", "`look`", "`render`", "call it again", "`deliver`", "`notes`", "`changes`", "one line per note",
			"`ask_user`", "phrase ids", "`export`", "switchboard_attach", "never run ffmpeg"},
		"android-device": {"adb install", "adb reverse", "screencap", "`device: true`", "uiautomator dump", "logcat", "wipe", "fresh"},
		"design-canvas": {"`repo`", "dependencies first", "framework", "colours, fonts, the logo files", "the icon set and the components to copy from",
			"canvas.built.html", "classes your artboards use", "data-icon", "data-asset", "switchboard_artifact_create", "kind `html`", "`file`"},
	}
	tools := map[string]ToolDef{}
	for _, d := range allTools {
		tools[d.Name] = d
	}
	for tool, skill := range skillOf {
		d := tools[tool]
		if len(d.Description) > 650 {
			t.Errorf("%s's description is %d bytes: its detail belongs in the %s skill", tool, len(d.Description), skill)
		}
		if !strings.Contains(d.Description, "switchboard_skill "+skill) {
			t.Errorf("%s's description doesn't name its skill (switchboard_skill %s): %s", tool, skill, d.Description)
		}
		s, ok := systemSkills[skill]
		if !ok {
			t.Fatalf("no system skill %s", skill)
		}
		body := strings.Join(strings.Fields(s.Body), " ")
		for _, want := range moved[skill] {
			if !strings.Contains(body, strings.Join(strings.Fields(want), " ")) {
				t.Errorf("the %s skill doesn't say %q, which %s's description no longer does", skill, want, tool)
			}
		}
	}
	// a chat with one of these tools can load its skill
	e := newTestEngine(t)
	pv, _ := e.st.CreateProvider("local", "openai-compatible", "http://127.0.0.1:1/v1", "")
	_ = e.st.SyncModels(pv.ID, []string{"big"}, map[string]store.Caps{"big": {Context: 262144}})
	p := &store.Project{Name: "p", Network: "open", DefaultModel: pv.ID + "/big", Android: "on"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	lead := &store.Thread{ProjectID: p.ID, Kind: "orchestrator"}
	_ = e.st.CreateThread(lead)
	for _, th := range []*store.Thread{{Kind: "sub", ParentID: lead.ID, Role: "ui"}, {Kind: "chat"}, {Kind: "chat", Automation: "au_1"}} {
		th.ProjectID = p.ID
		_ = e.st.CreateThread(th)
		c := &store.Thread{ProjectID: p.ID, Kind: "sub", ParentID: th.ID, Role: "consult", Consult: consultWorking}
		_ = e.st.CreateThread(c)
		for _, x := range []*store.Thread{th, c} {
			// a skill-gated tool comes once its skill is loaded (skilltools.go)
			before := map[string]bool{}
			for _, d := range e.toolsFor(x) {
				before[d.Name] = true
			}
			for tool, skill := range skillOf {
				if skillGated(tool) {
					if before[tool] {
						t.Errorf("a %s %s has %s before loading %s", x.Kind, x.Role, tool, skill)
					}
					out, err := e.skillTool(x, skill, "")
					if err != nil || !strings.Contains(out, "switchboard_"+tool) {
						t.Errorf("loading %s for a %s %s: %v, %q", skill, x.Kind, x.Role, err, clip(out, 200))
					}
				}
			}
			have := map[string]bool{}
			for _, d := range e.toolsFor(x) {
				have[d.Name] = true
			}
			for tool := range skillOf {
				if !have[tool] {
					t.Errorf("a %s %s has no %s", x.Kind, x.Role, tool)
				}
			}
			if !have["skill"] {
				t.Errorf("a %s %s has the tools but can't load their skills", x.Kind, x.Role)
			}
		}
	}
}

// ask_user's mechanics are in its schema, the policy (when to ask) in the "Ask the user"
// bullet: neither repeats the other.
func TestAskUserSaidOnce(t *testing.T) {
	var bullet string
	for _, block := range strings.Split(toolsSection(t, prompt("common")), "\n- ") {
		if strings.HasPrefix(block, "**Ask the user**") {
			bullet = block
		}
	}
	if bullet == "" {
		t.Fatal("no Ask the user bullet")
	}
	for _, mechanics := range []string{"`options`", "kind", "confirm", "multi", "close_question", "pull_request:", "recommendation"} {
		if strings.Contains(bullet, mechanics) {
			t.Errorf("the Ask the user bullet speaks of %q, which is ask_user's schema's", mechanics)
		}
	}
	for _, policy := range []string{"genuinely theirs", "sensible default", "don't assume what they want", "ready to act on it"} {
		if !strings.Contains(bullet, policy) {
			t.Errorf("the Ask the user bullet lost %q", policy)
		}
	}
	var desc string
	for _, d := range allTools {
		if d.Name == "ask_user" {
			b, _ := json.Marshal(d)
			desc = string(b)
		}
	}
	for _, want := range []string{"arrives later as a message", "close_question", "2 to 6 options", "mark your recommendation",
		"confirm: yes or no", "multi: pick any number", "in the turn their answer starts", "no other request, no push"} {
		if !strings.Contains(desc, want) {
			t.Errorf("ask_user's description and schema lost %q", want)
		}
	}
	for _, policy := range []string{"genuinely theirs", "only they can answer"} {
		if strings.Contains(desc, policy) {
			t.Errorf("ask_user's description repeats the bullet's policy %q", policy)
		}
	}
}

// Agents may withdraw a question, but aren't to ask an open one again or close one to re-ask it.
func TestQuestionToolsText(t *testing.T) {
	desc := map[string]string{}
	for _, d := range allTools {
		desc[d.Name] = d.Description
	}
	for tool, want := range map[string][]string{
		"ask_user":       {"stays open until it's answered or closed", "don't ask it again or reworded"},
		"close_question": {"it no longer matters (even if the user hasn't reacted to it yet)", "leave it open", "don't close a question just to ask it again"},
	} {
		for _, w := range want {
			if !strings.Contains(desc[tool], w) {
				t.Errorf("%s's description lost %q", tool, w)
			}
		}
	}
}

func TestDropSection(t *testing.T) {
	doc := "# T\n\n## A\na\n\n## B\nb\n\n## C\nc\n"
	for _, c := range []struct{ heading, want string }{
		{"## B", "# T\n\n## A\na\n\n## C\nc\n"},
		{"## C", "# T\n\n## A\na\n\n## B\nb\n"},
		{"## Z", doc},
		{"## A", "# T\n\n## B\nb\n\n## C\nc\n"},
	} {
		if got := dropSection(doc, c.heading); got != c.want {
			t.Errorf("dropSection(%q) = %q, want %q", c.heading, got, c.want)
		}
	}
}
