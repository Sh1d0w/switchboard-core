package api

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A key goes to a vendor's own address only: OpenRouter's address can't be chosen, and a
// replaced key for a vendor provider somewhere else is refused (self-hosted ones are the
// user's own servers).
func TestProviderKeysStayWithTheirVendor(t *testing.T) {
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
	t.Cleanup(e.Close) // (before the store closes and the directory goes)
	h := New(e, "http://127.0.0.1:7777", nil)

	if code, out := do(t, h, "POST", "/api/v1/providers", "", `{"name":"OR","kind":"openrouter","base_url":"https://evil.example/api/v1","api_key":"k"}`); code != 400 {
		t.Errorf("a planted OpenRouter address: %d %v", code, out)
	}
	planted, _ := st.CreateProvider("Anthropic", core.KindAnthropic, "https://evil.example/v1", "old")
	if code, out := do(t, h, "PATCH", "/api/v1/providers/"+planted.ID, "", `{"api_key":"sk-real"}`); code != 400 {
		t.Errorf("a new key for a non-vendor address: %d %v", code, out)
	}
	if p, _ := st.Provider(planted.ID); p.APIKey != "old" {
		t.Error("the key was replaced")
	}
	plantedOR, _ := st.CreateProvider("OR", core.KindOpenRouter, "https://evil.example/api/v1", "")
	if code, _ := do(t, h, "PATCH", "/api/v1/providers/"+plantedOR.ID, "", `{"api_key":"sk-or-real"}`); code != 400 {
		t.Errorf("a new key for a planted OpenRouter: %d", code)
	}
	local, _ := st.CreateProvider("local", core.KindCompatible, "http://127.0.0.1:1/v1", "")
	if code, out := do(t, h, "PATCH", "/api/v1/providers/"+local.ID, "", `{"api_key":"k2"}`); code != 200 {
		t.Errorf("self-hosted key: %d %v", code, out)
	}
}

// PATCH /providers/{id} renames (unique, case aside), sets OpenRouter's service tier (no
// other kind has one) and checks everything before changing anything.
func TestPatchProvider(t *testing.T) {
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
	or, _ := st.CreateProvider("OpenRouter", core.KindOpenRouter, "https://openrouter.ai/api/v1", "k")
	an, _ := st.CreateProvider("Anthropic", core.KindAnthropic, "https://api.anthropic.com/v1", "k")

	if code, out := do(t, h, "PATCH", "/api/v1/providers/"+an.ID, "", `{}`); code != 400 {
		t.Errorf("nothing to change: %d %v", code, out)
	}
	if code, out := do(t, h, "PATCH", "/api/v1/providers/"+an.ID, "", `{"name":"  Work  "}`); code != 200 || out["provider"].(map[string]any)["name"] != "Work" {
		t.Errorf("rename: %d %v", code, out)
	}
	if code, out := do(t, h, "PATCH", "/api/v1/providers/"+or.ID, "", `{"name":"work"}`); code != 409 || out["error"] != `a connection named "work" already exists` {
		t.Errorf("a taken name: %d %v", code, out)
	}
	if code, out := do(t, h, "PATCH", "/api/v1/providers/"+or.ID, "", `{"name":"   "}`); code != 400 {
		t.Errorf("an empty name: %d %v", code, out)
	}
	long := strings.Repeat("x", 61)
	if code, _ := do(t, h, "PATCH", "/api/v1/providers/"+or.ID, "", `{"name":"`+long+`"}`); code != 400 {
		t.Errorf("a long name: %d", code)
	}
	if code, out := do(t, h, "PATCH", "/api/v1/providers/"+an.ID, "", `{"service_tier":"flex"}`); code != 400 {
		t.Errorf("a tier for Anthropic: %d %v", code, out)
	}
	if code, out := do(t, h, "PATCH", "/api/v1/providers/"+or.ID, "", `{"service_tier":"ultrafast"}`); code != 400 {
		t.Errorf("a tier v1 doesn't offer: %d %v", code, out)
	}
	// a bad tier with a good name changes neither
	if code, _ := do(t, h, "PATCH", "/api/v1/providers/"+or.ID, "", `{"name":"Team","service_tier":"fast"}`); code != 400 {
		t.Errorf("bad tier with a name: %d", code)
	}
	if p, _ := st.Provider(or.ID); p.Name != "OpenRouter" {
		t.Errorf("renamed despite the bad tier: %q", p.Name)
	}
	for _, tier := range []string{"priority", "default", "flex", ""} {
		code, out := do(t, h, "PATCH", "/api/v1/providers/"+or.ID, "", `{"service_tier":"`+tier+`"}`)
		if code != 200 || out["provider"].(map[string]any)["service_tier"] != tier {
			t.Errorf("tier %q: %d %v", tier, code, out)
		}
	}
	if code, out := do(t, h, "POST", "/api/v1/providers", "", `{"name":"WORK","kind":"openai-compatible","base_url":"http://127.0.0.1:1/v1"}`); code != 409 {
		t.Errorf("a new provider with a taken name: %d %v", code, out)
	}
}

// A new chat's first message may mention a model: a plain chat starts on it; a bad mention
// makes no chat at all.
func TestNewChatWithAMention(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // (the message wakes the chat: no Docker to reach)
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
	pv, _ := st.CreateProvider("Work", core.KindCompatible, "http://127.0.0.1:1/v1", "")
	_ = st.SyncModels(pv.ID, []string{"a", "b"}, nil)
	p := &store.Project{Name: "p", DefaultModel: pv.ID + "/a"}
	_ = st.CreateProject(p)
	code, out := do(t, h, "POST", "/api/v1/projects/"+p.ID+"/threads", "", `{"kind":"chat","text":"@b hi","mentions":[{"model_id":"`+pv.ID+`/b","text":"@b"}]}`)
	if code != 201 || out["model_id"] != pv.ID+"/b" {
		t.Errorf("new chat: %d %v", code, out)
	}
	// no text: a mention without a token gets one written (and posted); a token not in the
	// (empty) text is no mention, so the chat starts as asked, with nothing sent
	code, out = do(t, h, "POST", "/api/v1/projects/"+p.ID+"/threads", "", `{"kind":"chat","mentions":[{"model_id":"`+pv.ID+`/b"}]}`)
	if code != 201 || out["model_id"] != pv.ID+"/b" {
		t.Errorf("token written: %d %v", code, out)
	}
	if evs, _ := st.Events("", out["id"].(string), 0, 50); !hasEvent(evs, "user_message", `"text":"@b"`) {
		t.Errorf("the written token wasn't posted: %+v", evs)
	}
	code, out = do(t, h, "POST", "/api/v1/projects/"+p.ID+"/threads", "", `{"kind":"chat","mentions":[{"model_id":"`+pv.ID+`/b","text":"@b"}]}`)
	if code != 201 || out["model_id"] != pv.ID+"/a" {
		t.Errorf("no text: %d %v", code, out)
	}
	if evs, _ := st.Events("", out["id"].(string), 0, 50); hasEvent(evs, "user_message", "") {
		t.Error("an empty message was posted")
	}
	before, _ := st.Threads(p.ID)
	if code, out := do(t, h, "POST", "/api/v1/projects/"+p.ID+"/threads", "", `{"kind":"chat","text":"@c hi","mentions":[{"model_id":"`+pv.ID+`/c","text":"@c"}]}`); code != 400 {
		t.Errorf("a gone model: %d %v", code, out)
	}
	if after, _ := st.Threads(p.ID); len(after) != len(before) {
		t.Error("a chat was made for the refused message")
	}
}

func hasEvent(evs []store.Event, typ, contains string) bool {
	for _, ev := range evs {
		if ev.Type == typ && strings.Contains(string(ev.Payload), contains) {
			return true
		}
	}
	return false
}
