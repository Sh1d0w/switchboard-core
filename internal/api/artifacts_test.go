package api

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

const apiPlan = "# Plan\nStatus: Draft\nEffort: 1 day · PRs: 1 · Risk: low\n\n## In short\nWhat: a\nWhy: b\nHow: c\n\n## Decide\n? Ship it?\n- Yes (recommended) :: Soon.\n- No :: Later.\n\n## Changes\nCore | One | S · 1 d\n\n## Proof\nIt runs | screenshot\n"

func TestArtifactBrowseAndDelete(t *testing.T) {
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
	h := New(e, "https://box.example.ts.net", nil)
	mk := func(project, kind, title, content string) string {
		a := &store.Artifact{ProjectID: project, ThreadID: "c", Kind: kind, Title: title, Content: content, Author: "c"}
		if err := st.CreateArtifact(a); err != nil {
			t.Fatal(err)
		}
		return a.ID
	}
	plan := mk("p1", "plan", "Rollout plan", apiPlan+"The GATEWAY ships first | recording\n")
	notes := mk("p1", "markdown", "Notes", "misc")
	spec := mk("p1", "markdown", "Spec", "gateway spec")
	foreign := mk("p2", "plan", "Other", "gateway")

	list := func(query string) ([]map[string]any, string) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/projects/p1/artifacts"+query, nil))
		if rec.Code != 200 {
			t.Fatalf("GET %s: %d %s", query, rec.Code, rec.Body)
		}
		var out []map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out, rec.Header().Get("X-Total-Count")
	}
	names := func(rows []map[string]any) string {
		var s []string
		for _, r := range rows {
			s = append(s, r["title"].(string))
		}
		return strings.Join(s, ",")
	}
	if rows, total := list(""); len(rows) != 3 || total != "3" || rows[0]["content"] != nil || rows[0]["versions"] != float64(1) || rows[0]["size"] == nil {
		t.Errorf("plain list (no content, with details): %v total %s", rows, total)
	}
	if rows, _ := list("?q=gateway&sort=title"); names(rows) != "Rollout plan,Spec" {
		t.Errorf("search: %s", names(rows))
	}
	for i := 0; i < 205; i++ { // a page is 200 unless asked otherwise
		mk("p3", "markdown", fmt.Sprintf("n%d", i), "x")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/projects/p3/artifacts", nil))
	var page []map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &page)
	if len(page) != 200 || rec.Header().Get("X-Total-Count") != "205" {
		t.Errorf("default page: %d rows, total %s", len(page), rec.Header().Get("X-Total-Count"))
	}
	if rows, total := list("?kind=markdown&sort=title&order=desc&limit=1"); names(rows) != "Spec" || total != "2" {
		t.Errorf("kind+sort+limit: %s (total %s)", names(rows), total)
	}
	if code, _ := do(t, h, "GET", "/api/v1/projects/p1/artifacts?sort=nope", "", ""); code != 400 {
		t.Errorf("bad sort: %d", code)
	}

	// a plan comes with its page, read or saved by the user (the apps show the page again)
	if code, out := do(t, h, "GET", "/api/v1/artifacts/"+plan, "", ""); code != 200 || !strings.Contains(fmt.Sprint(out["page"]), "<html") {
		t.Errorf("GET a plan: %d page %.40v", code, out["page"])
	}
	edit, _ := json.Marshal(map[string]any{"content": strings.Replace(apiPlan, "What: a", "What: Edited.", 1), "base_version": 1})
	if code, out := do(t, h, "PUT", "/api/v1/artifacts/"+plan, "", string(edit)); code != 200 || !strings.Contains(fmt.Sprint(out["page"]), "Edited.") {
		t.Errorf("PUT a plan: %d page %.40v", code, out["page"])
	}
	// a design canvas an older server built is read with this server's bar and script; what is
	// stored stays as it was
	oldPage := "<!doctype html>\n<html lang=\"en\">\n<head>\n<meta name=\"switchboard-canvas\" content=\"2\">\n<title>Flow</title>\n<style>\n#bar{}\n</style>\n" +
		"<script type=\"text/css\" id=\"sb-design\"></script>\n</head>\n<body>\n<div id=\"bar\"></div>\n<div id=\"viewport\">\n  <div id=\"world\">\n<!--sb-artboards-->\n" +
		"<section class=\"artboard\" data-artboard=\"A\"><p data-region=\"A1\">Hi</p></section>\n<!--/sb-artboards-->\n  </div>\n</div>\n<pre id=\"check\"></pre>\n<script>\nwindow.sbOld = 1;\n</script>\n</body>\n</html>\n"
	built := &store.Artifact{ProjectID: "p3", ThreadID: "c", Kind: "html", Title: "Flow", Content: oldPage, Author: "c", Canvas: 2}
	if err := st.CreateArtifact(built); err != nil {
		t.Fatal(err)
	}
	if code, out := do(t, h, "GET", "/api/v1/artifacts/"+built.ID, "", ""); code != 200 || strings.Contains(fmt.Sprint(out["content"]), "sbOld") || !strings.Contains(fmt.Sprint(out["content"]), "id=\"boardPick\"") || !strings.Contains(fmt.Sprint(out["content"]), "data-region=\"A1\"") || out["canvas"] != float64(2) {
		t.Errorf("GET an old canvas: %d, old script still there or artboards lost", code)
	}
	if ar, err := st.Artifact(built.ID, 0); err != nil || !strings.Contains(ar.Content, "sbOld") {
		t.Errorf("the stored canvas changed: %v", err)
	}
	// one the table says is a canvas, but the server can't serve with its own start and script
	// (a page written by hand with the marks, more after its end): no canvas, served as stored
	loose := &store.Artifact{ProjectID: "p3", ThreadID: "c", Kind: "html", Title: "Flow", Content: oldPage + "<script>x()</script>\n", Author: "c", Canvas: 2}
	if err := st.CreateArtifact(loose); err != nil {
		t.Fatal(err)
	}
	if _, out := do(t, h, "GET", "/api/v1/artifacts/"+loose.ID, "", ""); out["canvas"] != float64(0) || out["content"] != loose.Content {
		t.Errorf("a canvas the server can't serve as built: canvas %v", out["canvas"])
	}
	// the same page stored as it is (canvas 0: not one the server built) keeps what it has
	canvas := mk("p3", "html", "Flow", oldPage)
	if _, out := do(t, h, "GET", "/api/v1/artifacts/"+canvas, "", ""); out["content"] != oldPage {
		t.Error("a page stored as it is was given the canvas chrome")
	}
	if _, out := do(t, h, "GET", "/api/v1/artifacts/"+notes, "", ""); out["page"] != nil {
		t.Error("a markdown artifact has a page")
	}
	// "canvas": the server's word that it built the page, always there; a page stored as it is
	// isn't one, whatever it carries. The user's edit of an html artifact that is a canvas
	// source is built (canvas 2), and plain html stays plain (0).
	if _, out := do(t, h, "GET", "/api/v1/artifacts/"+canvas, "", ""); out["canvas"] != float64(0) {
		t.Errorf("a page stored as it is: canvas %v", out["canvas"])
	}
	if _, out := do(t, h, "GET", "/api/v1/artifacts/"+notes, "", ""); out["canvas"] != float64(0) {
		t.Errorf("canvas missing on a markdown artifact: %v", out["canvas"])
	}
	src := `<!doctype html><html><head><meta name=\"switchboard-canvas\" content=\"1\"><title>Flow</title><style id=\"design\">.c{color:red}</style></head><body><section class=\"artboard\" data-artboard=\"A\" data-title=\"A · One\"><p class=\"c\" data-region=\"A1\" data-label=\"Hi\">Hi</p></section></body></html>`
	pg := mk("p3", "html", "Page", "<p>x</p>")
	if code, out := do(t, h, "PUT", "/api/v1/artifacts/"+pg, "", `{"content":"`+src+`","base_version":1}`); code != 200 || out["canvas"] != float64(2) || !strings.Contains(fmt.Sprint(out["content"]), "<!--sb-artboards-->") {
		t.Errorf("PUT a canvas source: %d canvas %v", code, out["canvas"])
	}
	if code, out := do(t, h, "PUT", "/api/v1/artifacts/"+pg, "", `{"content":"<p>plain</p>","base_version":2}`); code != 200 || out["canvas"] != float64(0) || out["content"] != "<p>plain</p>" {
		t.Errorf("PUT plain html: %d canvas %v", code, out["canvas"])
	}
	// a canvas the check refuses is saved as a plain page, and the answer says why
	refusedSrc := strings.Replace(src, `>Hi</p>`, `>Hi<img src=\"data:,\" onerror=\"x()\"></p>`, 1)
	if code, out := do(t, h, "PUT", "/api/v1/artifacts/"+pg, "", `{"content":"`+refusedSrc+`","base_version":3}`); code != 200 || out["canvas"] != float64(0) || !strings.Contains(fmt.Sprint(out["canvas_refused"]), "onerror= handler") {
		t.Errorf("PUT a refused canvas: %d canvas %v refused %v", code, out["canvas"], out["canvas_refused"])
	}
	if _, out := do(t, h, "PUT", "/api/v1/artifacts/"+pg, "", `{"content":"<p>plain again</p>","base_version":4}`); out["canvas_refused"] != nil {
		t.Errorf("a plain page says it was refused: %v", out["canvas_refused"])
	}
	if _, out := do(t, h, "GET", "/api/v1/artifacts/"+pg+"?version=2", "", ""); out["canvas"] != float64(2) {
		t.Errorf("v2 read again: canvas %v", out["canvas"])
	}

	// bulk delete is all or nothing within the project
	if code, _ := do(t, h, "POST", "/api/v1/projects/p1/artifacts/delete", "", `{"ids":["`+notes+`","`+foreign+`"]}`); code != 404 {
		t.Errorf("mixed batch: %d", code)
	}
	if rows, _ := list(""); len(rows) != 3 {
		t.Fatal("a refused batch deleted something")
	}
	if code, out := do(t, h, "POST", "/api/v1/projects/p1/artifacts/delete", "", `{"ids":["`+notes+`","`+spec+`"]}`); code != 200 || len(out["deleted"].([]any)) != 2 {
		t.Errorf("bulk delete: %d %v", code, out)
	}
	if code, _ := do(t, h, "DELETE", "/api/v1/artifacts/"+plan, "", ""); code != 200 {
		t.Errorf("delete: %d", code)
	}
	if code, _ := do(t, h, "GET", "/api/v1/artifacts/"+plan, "", ""); code != 404 {
		t.Errorf("deleted artifact still readable: %d", code)
	}
	if rows, _ := list(""); len(rows) != 0 {
		t.Errorf("left: %s", names(rows))
	}
	if _, err := st.Artifact(foreign, 0); err != nil {
		t.Error("another project's artifact was deleted")
	}
	// the browser deletes a whole page at once (more than an agent may)
	var many []string
	for i := 0; i < 150; i++ {
		many = append(many, `"`+mk("p1", "markdown", fmt.Sprintf("bulk %d", i), "x")+`"`)
	}
	if code, out := do(t, h, "POST", "/api/v1/projects/p1/artifacts/delete", "", `{"ids":[`+strings.Join(many, ",")+`]}`); code != 200 || len(out["deleted"].([]any)) != 150 {
		t.Errorf("bulk delete of 150: %d %v", code, out)
	}
	// the user's deletes are announced live but not kept (nor the deleted titles with them)
	evs, _ := st.Events("p1", "", 0, 0)
	for _, ev := range evs {
		if ev.Type == "artifacts_deleted" {
			t.Errorf("a user's delete was stored: %s", ev.Payload)
		}
	}
}

// A design canvas is sent with the SVG definitions its artboards share once, and what is
// stored never is: the page sent back unchanged saves as the page that was stored, byte for
// byte; one whose marks were broken, or that names a definition a thousand times, isn't saved.
func TestCanvasSentWithItsDefinitionsOnce(t *testing.T) {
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
	h := New(e, "https://box.example.ts.net", nil)
	a := &store.Artifact{ProjectID: "p1", ThreadID: "c", Kind: "html", Title: "Flow", Content: "<p>x</p>", Author: "c"}
	if err := st.CreateArtifact(a); err != nil {
		t.Fatal(err)
	}
	put := func(content string, base int) (int, map[string]any) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"content": content, "base_version": base})
		return do(t, h, "PUT", "/api/v1/artifacts/"+a.ID, "", string(body))
	}
	stored := func(version int) string {
		t.Helper()
		ar, err := st.Artifact(a.ID, version)
		if err != nil {
			t.Fatal(err)
		}
		return ar.Content
	}
	logo := `<symbol id="i-logo" viewBox="0 0 24 24"><circle r="2"/></symbol>`
	src := `<!doctype html><html><head><meta name="switchboard-canvas" content="1"><title>Flow</title><style id="design">.c{color:red}</style></head><body>` +
		`<svg style="display:none">` + logo + `</svg>` +
		`<section class="artboard" data-artboard="A" data-title="A · One"><p class="c" data-region="A1" data-label="Hi"><svg><use href="#i-logo"/></svg></p></section>` +
		`<section class="artboard" data-artboard="B" data-title="B · Two"><p class="c" data-region="B1" data-label="Hi"><svg><use href="#i-logo"/></svg></p></section></body></html>`
	code, out := put(src, 1)
	sent := fmt.Sprint(out["content"])
	if code != 200 || out["canvas"] != float64(2) || strings.Count(sent, logo) != 1 || !strings.Contains(sent, `<template id="sb-defs-store">`) || strings.Count(sent, `data-sb-refs="0"`) != 2 {
		t.Fatalf("PUT a canvas source: %d canvas %v, the logo %d times in what is sent", code, out["canvas"], strings.Count(sent, logo))
	}
	v2 := stored(2)
	// (its artboards: the page's script, after them, names the marks itself)
	boards := v2[strings.Index(v2, "<!--sb-artboards-->"):strings.Index(v2, "<!--/sb-artboards-->")]
	if strings.Count(v2, logo) != 2 || strings.Contains(boards, "sb-defs-store") || strings.Contains(boards, "data-sb-refs") {
		t.Fatalf("stored: the logo %d times (want a copy in each artboard), or the marks of a page sent", strings.Count(v2, logo))
	}
	// read, and sent back unchanged: stored as it was
	if _, got := do(t, h, "GET", "/api/v1/artifacts/"+a.ID, "", ""); got["content"] != sent {
		t.Error("GET doesn't answer what the PUT answered")
	}
	if code, out := put(sent, 2); code != 200 || out["canvas"] != float64(2) || out["version"] != float64(3) || out["content"] != sent {
		t.Fatalf("PUT the page as it was sent: %d canvas %v version %v", code, out["canvas"], out["version"])
	}
	if stored(3) != v2 {
		t.Error("the page sent back unchanged isn't stored as the page it was")
	}
	// an edit in the page sent is kept, in every artboard
	if code, _ := put(strings.Replace(sent, `<circle r="2"/>`, `<circle r="5"/>`, 1), 3); code != 200 || strings.Count(stored(4), `<circle r="5"/>`) != 2 {
		t.Errorf("PUT an edited definition: %d, %d copies edited", code, strings.Count(stored(4), `<circle r="5"/>`))
	}
	// marks that don't read as they were sent: nothing is saved
	if code, out := put(strings.Replace(sent, `data-sb-refs="0"`, `data-sb-refs="7"`, 1), 4); code != 400 || !strings.Contains(fmt.Sprint(out["error"]), "sb-defs-store") {
		t.Errorf("PUT a list naming no definition: %d %v", code, out["error"])
	}
	bomb := strings.Replace(strings.Replace(sent, `<circle r="2"/>`, `<circle r="2"/><path d="`+strings.Repeat("M0 0h1", 20<<10)+`"/>`, 1), `data-sb-refs="0"`, `data-sb-refs="`+strings.Repeat("0 ", 1000)+`0"`, 1)
	if code, out := put(bomb, 4); code != 400 || !strings.Contains(fmt.Sprint(out["error"]), "too large") {
		t.Errorf("PUT a definition named a thousand times: %d %v", code, out["error"])
	}
	if ar, err := st.Artifact(a.ID, 0); err != nil || ar.Version != 4 {
		t.Errorf("a refused save made a version: %v", err)
	}
}

// A plan's page has answer buttons for an app that sends the pick (level 5), and only on the
// newest version; the pick is one message and one new version, and a second tap is a 409.
func TestPlanAnswerRoute(t *testing.T) {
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
	h := New(e, "https://box.example.ts.net", nil)
	p := &store.Project{Name: "p"}
	if err := st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	th := &store.Thread{ProjectID: p.ID, Kind: "chat", Title: "chat"}
	if err := st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	ar := &store.Artifact{ProjectID: p.ID, ThreadID: th.ID, Kind: "plan", Title: "Plan", Author: th.ID, Content: apiPlan}
	if err := st.CreateArtifact(ar); err != nil {
		t.Fatal(err)
	}
	old := &store.Artifact{ProjectID: p.ID, ThreadID: th.ID, Kind: "plan", Title: "Old", Content: "# Old\n\n## Summary\n- x"}
	if err := st.CreateArtifact(old); err != nil {
		t.Fatal(err)
	}
	do := func(method, path, level, body string) (int, map[string]any) {
		t.Helper()
		r := httptest.NewRequest(method, "/api/v1/artifacts/"+path, strings.NewReader(body))
		if level != "" {
			r.Header.Set(ClientAPIHeader, level)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	buttons := func(m map[string]any) int {
		page, _ := m["page"].(string)
		if page == "" {
			t.Error("no page")
		}
		return strings.Count(page, "<button")
	}
	for level, want := range map[string]int{"": 0, "4": 0, "5": 2, "6": 2} {
		if _, m := do("GET", ar.ID, level, ""); buttons(m) != want {
			t.Errorf("level %q: %d buttons, want %d", level, buttons(m), want)
		}
	}
	if _, m := do("GET", old.ID, "5", ""); m["page"] != nil || m["content"] == nil {
		t.Errorf("a plan in another shape: %v", m)
	}
	pick := fmt.Sprintf(`{"version":1,"q":0,"a":1,"thread_id":%q}`, th.ID)
	if code, _ := do("POST", ar.ID+"/answer", "5", `{"version":1,"q":0,"a":1,"thread_id":"t_other"}`); code != 400 {
		t.Errorf("another chat: %d", code)
	}
	for _, body := range []string{`{"version":1,"thread_id":%q}`, `{"version":1,"q":null,"a":null,"thread_id":%q}`, `{"version":1,"q":0,"thread_id":%q}`} {
		if code, _ := do("POST", ar.ID+"/answer", "5", fmt.Sprintf(body, th.ID)); code != 400 {
			t.Errorf("no answer named, %s: %d", body, code)
		}
	}
	code, m := do("POST", ar.ID+"/answer", "5", pick)
	if code != 200 || m["version"] != float64(2) || buttons(m) != 0 || !strings.Contains(m["content"].(string), "\n= No\n") {
		t.Fatalf("answer: %d %v", code, m)
	}
	if code, _ := do("POST", ar.ID+"/answer", "5", pick); code != 409 {
		t.Errorf("a second tap: %d", code)
	}
	if _, m := do("GET", ar.ID+"?version=1", "5", ""); buttons(m) != 0 {
		t.Error("an older version has buttons")
	}
	sent := 0
	_ = st.ThreadEvents(th.ID, store.EventsQuery{}, func(evs []store.Event) error {
		for _, ev := range evs {
			if ev.Type == "user_message" {
				sent++
			}
		}
		return nil
	})
	if sent != 1 {
		t.Errorf("%d messages sent", sent)
	}
}
