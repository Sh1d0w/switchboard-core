package core

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// CheckProjectPatch and PatchProject refuse the same things the same way, and a refused patch
// saves nothing; a good one is saved and goes out to the apps.
func TestPatchProjectChecksFirst(t *testing.T) {
	e := newTestEngine(t)
	ctx := context.Background()
	p, err := e.CreateProject(ctx, ProjectPatch{Name: ptr("Harbor Lights")})
	if err != nil {
		t.Fatal(err)
	}
	if p.Network != "open" {
		t.Errorf("a new project's network: %q", p.Network)
	}
	for _, c := range []struct {
		name string
		req  ProjectPatch
		want string
	}{
		{"network", ProjectPatch{Network: ptr("everywhere")}, "network must be open, restricted or none"},
		{"permission", ProjectPatch{Permission: ptr("maybe")}, "permission must be auto or ask"},
		{"env name", ProjectPatch{Env: &map[string]string{"1BAD": "x"}}, `invalid variable name "1BAD"`},
		{"model", ProjectPatch{DefaultModel: ptr("pv_none/x")}, `unknown model "pv_none/x"`},
		{"advisor", ProjectPatch{Advisor: ptr("pv_none/x")}, "unknown advisor model"},
		{"unknown stage", ProjectPatch{Stages: map[string]*StagePatch{"cook": {Model: ptr("x")}}}, `unknown stage "cook"`},
		{"stage's model", ProjectPatch{Stages: map[string]*StagePatch{"tester": {Model: ptr("pv_none/x")}}}, `unknown tester model "pv_none/x"`},
		{"stage without a model", ProjectPatch{Stages: map[string]*StagePatch{"tester": {Effort: "high"}}}, "tester: model is required"},
		{"effort for none", ProjectPatch{Stages: map[string]*StagePatch{"tester": {Model: ptr(""), Effort: "high"}}}, "tester: an effort needs a model"},
		{"docker", ProjectPatch{Docker: ptr("sometimes")}, `docker: on or off, not "sometimes"`},
		{"name", ProjectPatch{Name: ptr("  ")}, "name is required"},
		{"bad field after a good one", ProjectPatch{Name: ptr("Renamed"), Network: ptr("x")}, "network must be"},
	} {
		if err := e.CheckProjectPatch(ctx, p.ID, c.req); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: check said %v, want %q", c.name, err, c.want)
		}
		if _, err := e.PatchProject(ctx, p.ID, c.req); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: patch said %v, want %q", c.name, err, c.want)
		}
	}
	if got, _ := e.st.Project(p.ID); got.Name != "Harbor Lights" || got.Network != "open" {
		t.Errorf("a refused patch saved: %+v", got)
	}
	if _, err := e.PatchProject(ctx, "pj_none", ProjectPatch{Name: ptr("x")}); err != store.ErrNotFound {
		t.Errorf("an unknown project: %v", err)
	}

	sub := e.hub.Subscribe(p.ID)
	defer e.hub.Unsubscribe(sub)
	if err := e.CheckProjectPatch(ctx, p.ID, ProjectPatch{Network: ptr("none")}); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.st.Project(p.ID); got.Network != "open" {
		t.Error("a check saved the change")
	}
	got, err := e.PatchProject(ctx, p.ID, ProjectPatch{Network: ptr("none"), Env: &map[string]string{"PIER": "1"}})
	if err != nil || got.Network != "none" || got.Env["PIER"] != "1" {
		t.Fatalf("patched: %+v, %v", got, err)
	}
	if ev := waitEvent(t, sub, "project"); !strings.Contains(string(ev.Payload), `"network":"none"`) {
		t.Errorf("project event %s", ev.Payload)
	}
}

func TestEnvNameOK(t *testing.T) {
	for name, want := range map[string]bool{"PIER": true, "_x": true, "a1": true, "A_B_2": true,
		"": false, "1A": false, "A-B": false, "A B": false, "É": false, "A=B": false} {
		if EnvNameOK(name) != want {
			t.Errorf("EnvNameOK(%q) = %v", name, !want)
		}
	}
}

// PatchProvider checks every field before it saves any; a rename goes out to the apps.
func TestPatchProvider(t *testing.T) {
	e := newTestEngine(t)
	ctx := context.Background()
	pv, err := e.st.CreateProvider("local", "openai-compatible", "http://127.0.0.1:1/v1", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.CreateProvider("other", "openai-compatible", "http://127.0.0.1:2/v1", ""); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		req  ProviderPatch
		want string
	}{
		{"nothing", ProviderPatch{}, "nothing to change"},
		{"empty key", ProviderPatch{APIKey: ptr("  ")}, "an API key is required"},
		{"empty name", ProviderPatch{Name: ptr(" ")}, "a name is required"},
		{"backtick", ProviderPatch{Name: ptr("a`b")}, "without backticks"},
		{"tier", ProviderPatch{Name: ptr("renamed"), ServiceTier: ptr("flex")}, "only OpenRouter connections have a service tier"},
	} {
		if err := e.CheckProviderPatch(ctx, pv.ID, c.req); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: check said %v, want %q", c.name, err, c.want)
		}
		if _, _, err := e.PatchProvider(ctx, pv.ID, c.req); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: patch said %v, want %q", c.name, err, c.want)
		}
	}
	if got, _ := e.st.Provider(pv.ID); got.Name != "local" {
		t.Errorf("a refused patch renamed it %q", got.Name)
	}
	var taken *store.ErrNameTaken
	if _, _, err := e.PatchProvider(ctx, pv.ID, ProviderPatch{Name: ptr("Other")}); !errors.As(err, &taken) {
		t.Errorf("a taken name: %v", err)
	}
	sub := e.hub.Subscribe("")
	defer e.hub.Unsubscribe(sub)
	got, models, err := e.PatchProvider(ctx, pv.ID, ProviderPatch{Name: ptr(" pier box ")})
	if err != nil || got.Name != "pier box" || len(models) != 0 {
		t.Fatalf("renamed: %+v %v %v", got, models, err)
	}
	if ev := waitEvent(t, sub, "provider"); !strings.Contains(string(ev.Payload), "pier box") {
		t.Errorf("provider event %s", ev.Payload)
	}
}
