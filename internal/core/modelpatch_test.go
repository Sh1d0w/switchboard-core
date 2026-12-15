package core

import (
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func patchModelSetup(t *testing.T) (*Engine, *store.Model) {
	t.Helper()
	e := newTestEngine(t)
	pv, err := e.st.CreateProvider("local", "openai-compatible", "http://127.0.0.1:1/v1", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SyncModels(pv.ID, []string{"qwen"}, map[string]store.Caps{"qwen": {Label: "Qwen 4 35B"}}); err != nil {
		t.Fatal(err)
	}
	m, err := e.st.Model(pv.ID + "/qwen")
	if err != nil {
		t.Fatal(err)
	}
	return e, m
}

// waitEvent reads the subscription until an event of the type comes (or fails the test).
func waitEvent(t *testing.T, sub *Sub, typ string) *store.Event {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-sub.C:
			if ev.Type == typ {
				return ev
			}
		case <-deadline:
			t.Fatalf("no %s event", typ)
			return nil
		}
	}
}

func TestPatchModelChecksEverythingFirst(t *testing.T) {
	e, m := patchModelSetup(t)
	f := func(v float64) *float64 { return &v }
	n := func(v int) *int { return &v }
	s := func(v string) *string { return &v }
	for _, c := range []struct {
		name string
		p    ModelPatch
		want string
	}{
		{"negative price", ModelPatch{PriceIn: f(-1)}, "prices are USD per million tokens"},
		{"huge price", ModelPatch{PriceOut: f(10001)}, "prices are USD per million tokens"},
		{"small context", ModelPatch{Context: n(1000)}, "a context size is between 4096"},
		{"huge context", ModelPatch{Context: n(20_000_000)}, "a context size is between 4096"},
		{"long label", ModelPatch{Label: s(strings.Repeat("é", 61))}, "at most 60 characters (this one has 61)"},
		{"two lines", ModelPatch{Label: s("Qwen\nlocal")}, "one line of plain text"},
		{"tab", ModelPatch{Label: s("Qwen\tlocal")}, "one line of plain text"},
		{"backtick", ModelPatch{Label: s("Qwen `local`")}, "without backticks"},
		{"zero width", ModelPatch{Label: s("Qwen​local")}, "invisible characters"},
		{"bidi override", ModelPatch{Label: s("Qwen‮local")}, "invisible characters"},
		{"tag character", ModelPatch{Label: s("Qwen\U000E0041")}, "invisible characters"},
		{"bad label, good price", ModelPatch{PriceIn: f(3), Label: s("a\nb")}, "one line"},
	} {
		err := e.CheckModelPatch(m.ID, c.p)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: check said %v, want %q", c.name, err, c.want)
		}
		if _, err := e.PatchModel(m.ID, c.p); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: patch said %v, want %q", c.name, err, c.want)
		}
	}
	after, _ := e.st.Model(m.ID)
	if after.Caps.PriceIn != 0 || after.Caps.LabelUser != "" || after.Caps.ContextUser != 0 {
		t.Errorf("a refused patch saved something: %+v", after.Caps)
	}
	if _, err := e.PatchModel("pv_none/x", ModelPatch{}); err != store.ErrNotFound {
		t.Errorf("an unknown model: %v", err)
	}
}

func TestPatchModelSavesAndTellsTheApps(t *testing.T) {
	e, m := patchModelSetup(t)
	sub := e.hub.Subscribe("")
	defer e.hub.Unsubscribe(sub)
	in, out, ctx, label := 3.0, 15.0, 65536, "  Qwen on the box  "
	got, err := e.PatchModel(m.ID, ModelPatch{PriceIn: &in, PriceOut: &out, Context: &ctx, Label: &label})
	if err != nil {
		t.Fatal(err)
	}
	if got.Caps.PriceIn != 3 || got.Caps.PriceOut != 15 || got.Caps.ContextUser != 65536 {
		t.Errorf("saved %+v", got.Caps)
	}
	if got.Caps.Label != "Qwen on the box" || got.Caps.LabelUser != "Qwen on the box" {
		t.Errorf("label %q, the user's %q", got.Caps.Label, got.Caps.LabelUser)
	}
	ev := waitEvent(t, sub, "models")
	if !strings.Contains(string(ev.Payload), m.ProviderID) {
		t.Errorf("models event %s", ev.Payload)
	}
	// nothing sent: nothing changes, and no app is told
	if _, err := e.PatchModel(m.ID, ModelPatch{}); err != nil {
		t.Fatal(err)
	}
	for quiet := time.After(50 * time.Millisecond); ; {
		select {
		case ev := <-sub.C:
			if ev.Type == "models" {
				t.Errorf("an empty patch told the apps: %s", ev.Payload)
			}
			continue
		case <-quiet:
		}
		break
	}
}

// The user's display name stays through model refreshes (the vendor's changes under it), shows
// wherever a label is read, and "" goes back to the vendor's.
func TestModelLabelSurvivesRefresh(t *testing.T) {
	e, m := patchModelSetup(t)
	label := "Box Qwen"
	if _, err := e.PatchModel(m.ID, ModelPatch{Label: &label}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SyncModels(m.ProviderID, []string{"qwen"}, map[string]store.Caps{"qwen": {Label: "Qwen 4.1 35B"}}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.UpdateModelTest(m.ID, func(c *store.Caps) { c.Note = "tested" }); err != nil {
		t.Fatal(err)
	}
	got, _ := e.st.Model(m.ID)
	if got.Caps.Label != "Box Qwen" || got.Caps.LabelUser != "Box Qwen" {
		t.Fatalf("after a refresh: label %q, the user's %q", got.Caps.Label, got.Caps.LabelUser)
	}
	ms, _ := e.st.Models()
	if len(ms) != 1 || ms[0].Caps.Label != "Box Qwen" {
		t.Errorf("listed as %+v", ms)
	}
	if e.shortModel(m.ID) != "Box Qwen" || !strings.HasPrefix(e.modelName(m.ID), "Box Qwen (qwen)") {
		t.Errorf("named %q, %q", e.shortModel(m.ID), e.modelName(m.ID))
	}
	if r, err := e.ResolveModel("box qwen", ""); err != nil || r.ID != m.ID {
		t.Errorf("resolving the user's name: %v %v", r, err)
	}
	clear := ""
	got, err := e.PatchModel(m.ID, ModelPatch{Label: &clear})
	if err != nil {
		t.Fatal(err)
	}
	if got.Caps.Label != "Qwen 4.1 35B" || got.Caps.LabelUser != "" {
		t.Errorf("cleared: label %q, the user's %q", got.Caps.Label, got.Caps.LabelUser)
	}
}

func TestModelLabel(t *testing.T) {
	for in, want := range map[string]string{"": "", "  ": "", " Qwen local ": "Qwen local", strings.Repeat("ü", 60): strings.Repeat("ü", 60)} {
		if got, err := ModelLabel(in); err != nil || got != want {
			t.Errorf("ModelLabel(%q) = %q, %v", in, got, err)
		}
	}
}
