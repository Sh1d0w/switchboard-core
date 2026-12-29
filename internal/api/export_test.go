package api

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The export: a zip of events.jsonl files and a manifest, for the chats active in the range, in the
// projects and with the models asked for (a model counts when the chat made a request with it,
// not only when it's the chat's model now). The preview counts the same chats.
func TestExport(t *testing.T) {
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

	pa, pb := &store.Project{Name: "Alpha Site"}, &store.Project{Name: "Beta"}
	for _, p := range []*store.Project{pa, pb} {
		if err := st.CreateProject(p); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.PutSecret(pa.ID, "TOKEN", "sk-live-0123456789", "env"); err != nil {
		t.Fatal(err)
	}
	// (a title a model wrote, with a secret in it: masked in the heading, the manifest and the path)
	local := &store.Thread{ProjectID: pa.ID, Kind: "chat", Title: "Fix the `parser`/lexer! sk-live-0123456789", ModelID: "pv_1/claude"}
	other := &store.Thread{ProjectID: pb.ID, Kind: "chat", Title: "Other", ModelID: "pv_1/claude"}
	for _, x := range []*store.Thread{local, other} {
		if err := st.CreateThread(x); err != nil {
			t.Fatal(err)
		}
	}
	// the local chat used a local model for a while (a request with it, metered now: the events
	// are dated around it, so it lands between the first turn's events and the rest)
	if err := st.AddUsage(store.Usage{ProjectID: pa.ID, ThreadID: local.ID, ModelID: "pv_2/qwen3-coder", Input: 10, Output: 5, Cached: 3, CacheWrite: 2, Cost: 0.25}); err != nil {
		t.Fatal(err)
	}
	ts := time.Now().UnixMilli() - 60_000
	add := func(th *store.Thread, typ string, p any) {
		b, ok := p.([]byte)
		if !ok {
			b, _ = json.Marshal(p)
		}
		ts += 10
		if typ == "context_compacted" {
			ts += 120_000 // (after the request)
		}
		if err := st.AppendEvent(&store.Event{ProjectID: th.ProjectID, ThreadID: th.ID, Type: typ, Payload: b, TS: ts}); err != nil {
			t.Fatal(err)
		}
	}
	add(local, "user_message", map[string]any{"text": "Why does it crash?"})
	add(local, "run_started", map[string]any{"mail_ids": []int{1}})
	add(local, "reasoning", map[string]any{"text": "Look at the lexer first."})
	add(local, "tool_call", map[string]any{"id": "c1", "title": "read lexer.go", "kind": "read", "status": "failed",
		"input": `{"path":"lexer.go"}`, "output": "has ```fences``` inside"})
	add(local, "handoff", map[string]any{"from": "pv_1/claude", "to": "pv_2/qwen3-coder", "reason": "user"})
	add(local, "error", map[string]any{"message": "tool call JSON did not parse"})
	add(local, "context_compacted", map[string]any{"from": 120000, "limit": 128000, "summary": "so far"})
	add(local, "assistant_text", map[string]any{"text": "It was the lexer."})
	add(local, "run_finished", map[string]any{"stop_reason": "end_turn"})
	add(local, "todo_update", map[string]any{"todos": []any{map[string]any{"content": "fix", "status": "completed"}}})
	add(local, "status", map[string]any{"status": "idle"})
	add(local, "warning", []byte(`{"message": "cut off`)) // (not JSON: kept, as a string)
	add(other, "user_message", map[string]any{"text": "hello"})

	now := time.Now().UnixMilli()
	rng := fmt.Sprintf("from=%d&to=%d", now-3600_000, now+3600_000)

	// preview
	code, r := do(t, h, "GET", "/api/v1/export/preview?"+rng, "", "")
	if code != 200 || r["chats"] != float64(2) || r["events"] != float64(13) || r["requests"] != float64(1) {
		t.Fatalf("preview all: %d %v", code, r)
	}
	if ms := fmt.Sprint(r["models"]); ms != "[map[chats:2 id:pv_1/claude] map[chats:1 id:pv_2/qwen3-coder]]" {
		t.Errorf("preview models: %v", ms)
	}
	code, r = do(t, h, "GET", "/api/v1/export/preview?"+rng+"&model=pv_2/qwen3-coder", "", "")
	if code != 200 || r["chats"] != float64(1) || r["events"] != float64(12) || len(r["projects"].([]any)) != 2 {
		t.Errorf("preview by model: %d %v", code, r)
	}
	code, r = do(t, h, "GET", "/api/v1/export/preview?"+rng+"&project="+pb.ID, "", "")
	if code != 200 || r["chats"] != float64(1) || r["events"] != float64(1) {
		t.Errorf("preview by project: %d %v", code, r)
	}
	code, r = do(t, h, "GET", "/api/v1/export/preview?from=0&to=1000", "", "")
	if code != 200 || r["chats"] != float64(0) {
		t.Errorf("preview out of range: %d %v", code, r)
	}
	for _, bad := range []string{"", "from=5&to=1", "from=x&to=1"} {
		if code, _ := do(t, h, "GET", "/api/v1/export?"+bad, "", ""); code != 400 {
			t.Errorf("export ?%s: %d, want 400", bad, code)
		}
	}

	// the zip, by model
	req := httptest.NewRequest("GET", "/api/v1/export?"+rng+"&model=pv_2/qwen3-coder", nil)
	req.Header.Set("Accept-Encoding", "gzip") // (a zip isn't compressed again)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/zip" || rec.Header().Get("Content-Encoding") != "" ||
		!strings.HasPrefix(rec.Header().Get("Content-Disposition"), `attachment; filename="switchboard-export-`) {
		t.Fatalf("export: %d %v", rec.Code, rec.Header())
	}
	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, f := range zr.File {
		rc, _ := f.Open()
		b, _ := io.ReadAll(rc)
		rc.Close()
		files[f.Name] = string(b)
	}
	day := time.UnixMilli(local.Created).UTC().Format("2006-01-02")
	path := "chats/alpha-site/" + day + "-fix-the-parser-lexer-" + local.ID + "/events.jsonl" // (••• slugs to nothing)
	jl, ok := files[path]
	if !ok || len(files) != 5 { // events.jsonl, manifest, training/{train,eval}.jsonl, training/stats.json
		t.Fatalf("files: %v", keys(files))
	}
	// the training dataset is on by default; this fixture's turns are too short
	// to survive, so the files are empty but present and the stats say why
	if _, ok := files["training/train.jsonl"]; !ok {
		t.Fatalf("training/train.jsonl missing: %v", keys(files))
	}
	if _, ok := files["training/eval.jsonl"]; !ok {
		t.Fatalf("training/eval.jsonl missing: %v", keys(files))
	}
	var tst core.TrainingStats
	if err := json.Unmarshal([]byte(files["training/stats.json"]), &tst); err != nil || tst.Conversations != 1 || tst.Surviving != 0 {
		t.Fatalf("training stats: %v %s", err, files["training/stats.json"])
	}
	// one JSON object per line: the chat, then every event in id order with the request
	// merged in by time
	lines := strings.Split(strings.TrimSuffix(jl, "\n"), "\n")
	var recs []map[string]any
	for i, l := range lines {
		var r map[string]any
		if err := json.Unmarshal([]byte(l), &r); err != nil {
			t.Fatalf("line %d: %v: %s", i+1, err, l)
		}
		recs = append(recs, r)
	}
	var got []string
	for _, r := range recs {
		got = append(got, fmt.Sprint(r["record"], ":", r["type"]))
	}
	want := "chat:<nil> event:user_message event:run_started event:reasoning event:tool_call event:handoff event:error " +
		"usage:<nil> event:context_compacted event:assistant_text event:run_finished event:todo_update event:status event:warning"
	if strings.Join(got, " ") != want {
		t.Fatalf("records:\n%s\nwant\n%s", strings.Join(got, " "), want)
	}
	chat := recs[0]
	if chat["id"] != local.ID || chat["title"] != "Fix the `parser`/lexer! •••" || chat["project"] != "Alpha Site" ||
		fmt.Sprint(chat["models"]) != "[pv_1/claude pv_2/qwen3-coder]" || chat["events"] != float64(12) || chat["requests"] != float64(1) ||
		chat["path"] != nil {
		t.Errorf("chat line: %v", chat)
	}
	var last float64
	for _, r := range recs[1:] {
		if r["record"] == "event" {
			if id := r["id"].(float64); id <= last {
				t.Errorf("event ids out of order: %v", r)
			} else {
				last = id
			}
		}
	}
	tool := recs[4]["payload"].(map[string]any)
	if tool["input"] != `{"path":"lexer.go"}` || tool["output"] != "has ```fences``` inside" || tool["status"] != "failed" {
		t.Errorf("tool call: %v", recs[4])
	}
	if p := recs[5]["payload"].(map[string]any); p["from"] != "pv_1/claude" || p["to"] != "pv_2/qwen3-coder" {
		t.Errorf("handoff: %v", recs[5])
	}
	if u := recs[7]; u["model_id"] != "pv_2/qwen3-coder" || u["input"] != float64(10) || u["output"] != float64(5) ||
		u["cached"] != float64(3) || u["cache_write"] != float64(2) || u["cost"] != 0.25 || u["id"] == nil || u["ts"] == nil {
		t.Errorf("usage: %v", u)
	}
	if p := recs[8]["payload"].(map[string]any); p["summary"] != "so far" || p["from"] != float64(120000) {
		t.Errorf("compaction: %v", recs[8])
	}
	if w := recs[13]; w["payload"] != nil || w["payload_raw"] != `{"message": "cut off` {
		t.Errorf("broken payload: %v", w)
	}
	for name, body := range files {
		if strings.Contains(name, "sk-live") || strings.Contains(body, "sk-live") {
			t.Errorf("the secret is in %s", name)
		}
	}
	for _, leak := range []string{"session_id", "machine_id", "disk", "done_by", "branch"} {
		if strings.Contains(files["manifest.json"], `"`+leak+`"`) {
			t.Errorf("manifest has %s", leak)
		}
	}
	var m core.ExportManifest
	if err := json.Unmarshal([]byte(files["manifest.json"]), &m); err != nil || len(m.Chats) != 1 || m.Chats[0].ID != local.ID ||
		m.Chats[0].Path != path || m.Chats[0].Events != 12 || m.Chats[0].Requests != 1 || m.Chats[0].Project != "Alpha Site" ||
		m.Format != core.ExportFormat {
		t.Errorf("manifest: %v %s", err, files["manifest.json"])
	}
}

// The export's training dataset: complete turns become single-turn examples
// in training/{train,eval}.jsonl with a stats funnel, split by conversation;
// incomplete turns are dropped and counted. training_dataset=0 omits it.
func TestExportTrainingDataset(t *testing.T) {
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
	p := &store.Project{Name: "TrainProj"}
	if err := st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	th := &store.Thread{ProjectID: p.ID, Kind: "chat", Title: "T", ModelID: "m-good"}
	if err := st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	long := func(tag string) string {
		var b strings.Builder
		for i := 0; i < 40; i++ {
			if i > 0 {
				b.WriteByte(' ')
			}
			fmt.Fprintf(&b, "%s%d", tag, i)
		}
		return b.String()
	}
	var ts int64 = time.Now().UnixMilli() - 60_000
	add := func(typ string, payload any) {
		ts += 10
		b, _ := json.Marshal(payload)
		if err := st.AppendEvent(&store.Event{ProjectID: p.ID, ThreadID: th.ID, Type: typ, Payload: b, TS: ts}); err != nil {
			t.Fatal(err)
		}
	}
	turn := func(prompt, reply string) {
		add("user_message", map[string]any{"text": prompt})
		add("run_started", map[string]any{})
		add("assistant_text", map[string]any{"text": reply})
		add("run_finished", map[string]any{"stop_reason": "end_turn"})
	}
	for i := 0; i < 4; i++ {
		turn(long(fmt.Sprintf("prompt%d", i)), long(fmt.Sprintf("reply%d", i)))
	}
	add("user_message", map[string]any{"text": long("bad")})
	add("run_started", map[string]any{})
	add("error", map[string]any{"message": "boom"})
	add("assistant_text", map[string]any{"text": long("badreply")})
	add("run_finished", map[string]any{"stop_reason": "error"})

	now := time.Now().UnixMilli()
	download := func(qs string) map[string]string {
		req := httptest.NewRequest("GET", "/api/v1/export?from="+fmt.Sprint(now-3600_000)+"&to="+fmt.Sprint(now+3600_000)+qs, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("export %s: %d", qs, rec.Code)
		}
		zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, f := range zr.File {
			rc, _ := f.Open()
			b, _ := io.ReadAll(rc)
			rc.Close()
			out[f.Name] = string(b)
		}
		return out
	}
	files := download("")
	var tst core.TrainingStats
	if err := json.Unmarshal([]byte(files["training/stats.json"]), &tst); err != nil {
		t.Fatal(err)
	}
	if tst.Surviving != 4 || tst.Train+tst.Eval != 4 || tst.Dropped["bad_stop_reason"] != 1 || tst.ByModel["m-good"] != 4 {
		t.Fatalf("stats funnel: %+v", tst)
	}
	if err := core.ValidateTrainingDataset([]byte(files["training/train.jsonl"]), []byte(files["training/eval.jsonl"])); err != nil {
		t.Fatalf("validator: %v", err)
	}
	// one conversation: eval must stay empty rather than split it
	if files["training/eval.jsonl"] != "" {
		t.Errorf("eval holds a turn of the only conversation")
	}
	var man core.ExportManifest
	if err := json.Unmarshal([]byte(files["manifest.json"]), &man); err != nil || man.Training == nil ||
		man.Training.Train != "training/train.jsonl" || man.Training.Eval != "training/eval.jsonl" || man.Training.Stats != "training/stats.json" {
		t.Errorf("manifest training: %v %s", err, files["manifest.json"])
	}
	for _, qs := range []string{"&training_dataset=0", "&no_training_dataset=1"} {
		off := download(qs)
		for name := range off {
			if strings.HasPrefix(name, "training/") {
				t.Errorf("%s still wrote %s", qs, name)
			}
		}
		var offMan core.ExportManifest
		if err := json.Unmarshal([]byte(off["manifest.json"]), &offMan); err != nil || offMan.Training != nil {
			t.Errorf("%s manifest training: %v %s", qs, err, off["manifest.json"])
		}
	}
	for _, qs := range []string{"eval_frac=2", "eval_frac=NaN", "eval_frac=Inf"} {
		if code, _ := do(t, h, "GET", "/api/v1/export?from=0&to=999&"+qs, "", ""); code != 400 {
			t.Errorf("%s: %d, want 400", qs, code)
		}
	}
}

func keys(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// An export that fails once its answer has begun cuts the connection: the client sees a
// failed download, never a complete-looking answer holding a broken zip.
func TestExportFailureCutsTheConnection(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	e, err := core.New(core.Config{DataDir: dir, RunDir: filepath.Join(dir, "run"), UID: os.Getuid(), GID: os.Getgid()}, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	srv := httptest.NewServer(New(e, "https://box.example.ts.net", nil))
	t.Cleanup(srv.Close)
	srv.Config.ErrorLog = log.New(io.Discard, "", 0) // (the abort is expected)
	st.Close()                                       // (every query fails from here)
	resp, err := http.Get(srv.URL + "/api/v1/export?from=0&to=" + fmt.Sprint(time.Now().UnixMilli()))
	if err == nil {
		_, err = io.ReadAll(resp.Body)
		resp.Body.Close()
	}
	if err == nil {
		t.Fatalf("the export failed, but the client got a whole answer (%d)", resp.StatusCode)
	}
}
