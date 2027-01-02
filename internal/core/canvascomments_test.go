package core

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
)

// The table both apps test their canvas comments' message with (docs/site/reference/fixtures/
// canvas-comments.json), read as the server and the agents read it: one link to the canvas, each
// comment under its own heading (never one its text makes), each mention whole.
func TestCanvasCommentsTable(t *testing.T) {
	raw, err := os.ReadFile("../../docs/site/reference/fixtures/canvas-comments.json")
	if err != nil {
		t.Fatal(err)
	}
	var tab struct {
		Cases []struct {
			Name, Artifact, Message string
			Comments                []struct {
				Part, Text string
				Version    int
				Mentions   []Mention
			}
			Mentions []Mention
		}
	}
	if err := json.Unmarshal(raw, &tab); err != nil {
		t.Fatal(err)
	}
	if len(tab.Cases) < 8 {
		t.Fatalf("%d cases", len(tab.Cases))
	}
	heading := regexp.MustCompile(`(?m)^- v([0-9]+), (?:artboard )?([A-Z][0-9]{0,3})(?: "[^"\n]*")?:$`)
	for _, c := range tab.Cases {
		if links := artifactLinkRe.FindAllStringSubmatch(c.Message, -1); len(links) != 1 || links[0][1] != c.Artifact {
			t.Errorf("%s: links %v", c.Name, links)
		}
		heads := heading.FindAllStringSubmatch(c.Message, -1)
		if n := len(c.Comments); n == 1 {
			if len(heads) != 0 || strings.Contains(c.Message, "to apply together") {
				t.Errorf("%s: a single comment isn't in its own form:\n%s", c.Name, c.Message)
			}
		} else if len(heads) != n || !strings.Contains(c.Message, fmt.Sprintf("), %d comments to apply together:\n\n- v", n)) {
			t.Errorf("%s: %d headings for %d comments:\n%s", c.Name, len(heads), n, c.Message)
		} else {
			for i, h := range heads {
				if h[2] != c.Comments[i].Part || h[1] != fmt.Sprint(max(1, c.Comments[i].Version)) {
					t.Errorf("%s: heading %d is %q", c.Name, i, h[0])
				}
			}
		}
		want := map[string]bool{}
		for _, x := range c.Comments {
			for _, m := range x.Mentions {
				want[m.Text] = true
			}
		}
		if len(c.Mentions) != len(want) {
			t.Errorf("%s: %d mentions, want %d", c.Name, len(c.Mentions), len(want))
		}
		for _, m := range c.Mentions {
			if !want[m.Text] || !hasToken(c.Message, m.Text) {
				t.Errorf("%s: %q isn't whole in the message", c.Name, m.Text)
			}
		}
	}
}

// The skill and every agent's instructions know both forms of the message, and that several
// comments are one new version.
func TestCanvasCommentsAreAppliedTogether(t *testing.T) {
	common, err := promptFS.ReadFile("prompts/common.md")
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"common.md": string(common), "design-canvas": systemSkills["design-canvas"].Body} {
		flat := strings.Join(strings.Fields(text), " ")
		for _, want := range []string{"`Feedback on [Title](artifact:<id>), 3 comments to apply together:`", "in one `artifact_update`"} {
			if !strings.Contains(flat, want) {
				t.Errorf("%s doesn't say %q", name, want)
			}
		}
		if strings.Contains(flat, "sent as you go") || strings.Contains(flat, "one comment per message") {
			t.Errorf("%s still says each comment is its own message", name)
		}
	}
}

// artifact_update names the parts of a canvas its new version lost, and saves it all the same.
func TestCanvasUpdateNamesLostParts(t *testing.T) {
	e, mine, _ := artifactFixture(t)
	board := func(b string, ids ...string) string {
		s := `<section class="artboard" data-artboard="` + b + `" data-title="` + b + ` · Screen">`
		for _, id := range ids {
			s += `<p class="c" data-region="` + id + `" data-label="Part">Hi</p>`
		}
		return s + "</section>"
	}
	page := func(boards ...string) string {
		return `<!doctype html><html><head><meta name="switchboard-canvas" content="1"><title>Flow</title><style id="design">.c{color:red}</style></head><body>` + strings.Join(boards, "\n") + `</body></html>`
	}
	many := make([]string, 14)
	for i := range many {
		many[i] = fmt.Sprintf("A%d", i+1)
	}
	out, err := tool(t, e, mine, "artifact_create", map[string]any{"title": "Flow", "kind": "html", "content": page(board("A", "A1", "A2", "A3"), board("B", "B1", "B2"), board("C", "C1", "C2"))})
	if err != nil {
		t.Fatal(err)
	}
	id := strings.TrimSuffix(strings.TrimPrefix(out, "Created artifact "), " (version 1).")
	const why = ": the user's comments and pins name parts by id."
	version := 1
	for _, c := range []struct{ name, content, note string }{
		{"the same parts, moved about", page(board("C", "C2", "C1"), board("A", "A3", "A1", "A2"), board("B", "B1", "B2")), ""},
		{"two gone", page(board("A", "A1", "A2"), board("B", "B1", "B2"), board("C", "C1")), " C2 and A3 were in v2 and aren't in v3. If they only moved, give them their ids back" + why},
		{"one gone, a new one", page(board("A", "A1", "A4"), board("B", "B1", "B2"), board("C", "C1")), " A2 was in v3 and isn't in v4. If it only moved, give it its id back" + why},
		{"an artboard gone is one part", page(board("A", "A1", "A4"), board("C", "C1")), " artboard B was in v4 and isn't in v5. If it only moved, give it its id back" + why},
		{"many", page(board("A", many...), board("C", "C1")), ""},
		{"many gone", page(board("A", "A14"), board("C", "C1")), " A1, A2, A3, A4, A5, A6, A7, A8, A9, A10, A11, A12 and 1 more were in v6 and aren't in v7. If they only moved, give them their ids back" + why},
		{"a plain page has no parts", "<p>plain</p>", ""},
		{"nor has what comes after one", page(board("A", "A1")), ""},
	} {
		out, err := tool(t, e, mine, "artifact_update", map[string]any{"id": id, "base_version": version, "content": c.content})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		version++
		if want := fmt.Sprintf("Updated %s to version %d.", id, version) + c.note; out != want {
			t.Errorf("%s:\n%s\nwant:\n%s", c.name, out, want)
		}
	}
}
