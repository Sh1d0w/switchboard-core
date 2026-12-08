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
	plan := mk("p1", "plan", "Rollout plan", "Ship the GATEWAY first")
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
	if code, out := do(t, h, "PUT", "/api/v1/artifacts/"+plan, "", `{"content":"# Rollout\n\nEdited.","base_version":1}`); code != 200 || !strings.Contains(fmt.Sprint(out["page"]), "Edited.") {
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
