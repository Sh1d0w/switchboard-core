package api

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func TestWorkflowsAPI(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e, err := core.New(core.Config{DataDir: dir, RunDir: filepath.Join(dir, "run"), UID: os.Getuid(), GID: os.Getgid()}, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	h := New(e, "http://127.0.0.1:7777", nil)
	pv, err := st.CreateProvider("pv", "openai-compatible", "http://127.0.0.1:1/v1", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SyncModels(pv.ID, []string{"m"}, nil); err != nil {
		t.Fatal(err)
	}
	p := &store.Project{Name: "api", DefaultModel: pv.ID + "/m"}
	if err := st.CreateProject(p); err != nil {
		t.Fatal(err)
	}

	code, out := do(t, h, "GET", "/api/v1/whoami", "", "")
	if code != 200 || out["workflows"] != true {
		t.Fatalf("whoami: %d %v", code, out)
	}
	code, out = do(t, h, "POST", "/api/v1/workflows", "", fmt.Sprintf(`{"project_id":%q,"preset":"feature-dev"}`, p.ID))
	if code != 200 || out["name"] != "Feature dev" || out["slug"] != "feature-dev" || out["rev"].(float64) != 1 {
		t.Fatalf("preset: %d %v", code, out)
	}
	if ps, _ := out["problems"].([]any); len(ps) != 0 {
		t.Fatalf("the preset has problems: %v", ps)
	}
	id := out["id"].(string)
	graph, _ := json.Marshal(out["graph"])

	if code, out = do(t, h, "POST", "/api/v1/workflows", "", fmt.Sprintf(`{"project_id":%q,"name":"Сборка","graph":%s}`, p.ID, graph)); code != 400 {
		t.Fatalf("a name without a-z or 0-9: %d %v", code, out)
	}
	if code, out = do(t, h, "PUT", "/api/v1/workflows/"+id, "", fmt.Sprintf(`{"name":"…","graph":%s,"rev":1}`, graph)); code != 400 {
		t.Fatalf("renamed to a name without a-z or 0-9: %d %v", code, out)
	}
	code, out = do(t, h, "GET", "/api/v1/workflows?project="+p.ID, "", "")
	if ws, _ := out["workflows"].([]any); code != 200 || len(ws) != 1 {
		t.Fatalf("list: %d %v", code, out)
	}

	// a save from an old rev is refused; one from the current rev makes rev 2
	code, out = do(t, h, "PUT", "/api/v1/workflows/"+id, "", fmt.Sprintf(`{"name":"Feature dev","graph":%s,"rev":1}`, graph))
	if code != 200 || out["rev"].(float64) != 2 {
		t.Fatalf("save: %d %v", code, out)
	}
	code, out = do(t, h, "PUT", "/api/v1/workflows/"+id, "", fmt.Sprintf(`{"name":"Feature dev","graph":%s,"rev":1}`, graph))
	if code != 409 {
		t.Fatalf("stale save: %d %v", code, out)
	}

	// a draft with problems saves, says what's wrong, and doesn't run
	code, out = do(t, h, "POST", "/api/v1/workflows", "", fmt.Sprintf(`{"project_id":%q,"name":"Half done","graph":{"blocks":[{"id":"start","kind":"start","title":"Start"}],"edges":[]}}`, p.ID))
	if ps, _ := out["problems"].([]any); code != 200 || len(ps) == 0 {
		t.Fatalf("draft: %d %v", code, out)
	}
	draft := out["id"].(string)
	code, out = do(t, h, "POST", "/api/v1/workflows/"+draft+"/runs", "", `{"task":"x"}`)
	if code != 400 || !strings.Contains(fmt.Sprint(out["error"]), "can't run yet") {
		t.Fatalf("draft run: %d %v", code, out)
	}
	code, out = do(t, h, "POST", "/api/v1/workflows/validate", "", `{"graph":{"blocks":[],"edges":[]}}`)
	if ps, _ := out["problems"].([]any); code != 200 || len(ps) == 0 {
		t.Fatalf("validate: %d %v", code, out)
	}
	code, out = do(t, h, "POST", "/api/v1/workflows/validate", "", `{"graph":"nope"}`)
	if code != 400 {
		t.Fatalf("validate junk: %d %v", code, out)
	}

	code, out = do(t, h, "GET", "/api/v1/control-room", "", "")
	if code != 200 || out["live"] == nil || out["questions"] == nil || out["recent"] == nil {
		t.Fatalf("control room: %d %v", code, out)
	}
	code, _ = do(t, h, "GET", "/api/v1/workflow-runs/nope", "", "")
	if code != 404 {
		t.Fatalf("missing run: %d", code)
	}
	code, _ = do(t, h, "POST", "/api/v1/workflow-questions/nope/answer", "", `{"answer":"approve"}`)
	if code != 404 {
		t.Fatalf("missing question: %d", code)
	}

	// a gate's inbox card: answered by an option's label; another label 400, a second answer 409
	gw := fmt.Sprintf(`{"project_id":%q,"name":"Sign off","graph":{"blocks":[{"id":"start","kind":"start","title":"Start"},{"id":"g","kind":"gate","title":"Sign off","prompt":"Ship it?","outcomes":[{"id":"ship","label":"Ship it"},{"id":"hold","label":"Hold"}]},{"id":"end","kind":"end","title":"End","actions":["report"]}],"edges":[{"from":"start","outcome":"start","to":"g"},{"from":"g","outcome":"ship","to":"end"},{"from":"g","outcome":"hold","to":"end"}]}}`, p.ID)
	code, out = do(t, h, "POST", "/api/v1/workflows", "", gw)
	if code != 200 {
		t.Fatalf("gate workflow: %d %v", code, out)
	}
	gid := out["id"].(string)
	runCard := func() (string, string) {
		code, out := do(t, h, "POST", "/api/v1/workflows/"+gid+"/runs", "", `{"task":"v2"}`)
		if code != 200 {
			t.Fatalf("gate run: %d %v", code, out)
		}
		host := out["host_thread"].(string)
		for range 100 {
			qs, _ := st.OpenQuestions(host)
			if len(qs) == 1 {
				return qs[0].ID, out["id"].(string)
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("no inbox card for the gate")
		return "", ""
	}
	card, _ := runCard()
	if code, out = do(t, h, "POST", "/api/v1/inbox/"+card+"/answer", "", `{"text":"Maybe"}`); code != 400 {
		t.Fatalf("a label that isn't an option: %d %v", code, out)
	}
	if code, out = do(t, h, "POST", "/api/v1/inbox/"+card+"/answer", "", `{"text":"Ship it"}`); code != 200 {
		t.Fatalf("the card's answer: %d %v", code, out)
	}
	if code, out = do(t, h, "POST", "/api/v1/inbox/"+card+"/answer", "", `{"text":"Hold"}`); code != 409 {
		t.Fatalf("a second answer: %d %v", code, out)
	}
	card, run := runCard()
	if code, out = do(t, h, "POST", "/api/v1/workflow-runs/"+run+"/cancel", "", ""); code != 200 {
		t.Fatalf("cancel: %d %v", code, out)
	}
	if it, _ := st.InboxItem(card); it.Answered == 0 {
		t.Fatalf("a cancelled run's card stays open: %+v", it)
	}

	if code, out = do(t, h, "DELETE", "/api/v1/workflows/"+draft, "", ""); code != 200 {
		t.Fatalf("delete: %d %v", code, out)
	}
}
