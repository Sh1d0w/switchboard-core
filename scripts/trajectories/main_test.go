package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/trajectory"
)

// writeExport makes an export's zip of the renderer's test rows; change may spoil its files.
func writeExport(t *testing.T, change func(files map[string][]byte)) string {
	t.Helper()
	in, err := os.ReadFile("../../internal/trajectory/glimmer/testdata/rows.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	spool, err := os.Create(filepath.Join(t.TempDir(), "spool"))
	if err != nil {
		t.Fatal(err)
	}
	defer spool.Close()
	set := trajectory.NewDataset(spool)
	for i, line := range bytes.Split(bytes.TrimSpace(in), []byte("\n")) {
		row := &trajectory.Trajectory{}
		if err := json.Unmarshal(line, row); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			row.Effort = "max"
		}
		if why, err := set.Add(row, nil); why != "" || err != nil {
			t.Fatal(why, err)
		}
	}
	m := trajectory.Manifest{Schema: trajectory.Schema, Version: trajectory.Version, Fidelity: map[string]int{}}
	var rows bytes.Buffer
	res, err := set.Finish(&rows, 1, 0.25, func(x *trajectory.Trajectory) { m.Fidelity[x.Fidelity.Level]++ })
	if err != nil {
		t.Fatal(err)
	}
	m.Trajectories = trajectory.File{Path: trajectory.RowsPath, Rows: res.Rows, Bytes: res.Bytes, SHA256: res.SHA256}
	m.Split = res.Split
	manifest, _ := json.Marshal(m)
	files := map[string][]byte{trajectory.RowsPath: rows.Bytes(), trajectory.ManifestPath: manifest}
	if change != nil {
		change(files)
	}
	path := filepath.Join(t.TempDir(), "export.zip")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	z := zip.NewWriter(f)
	for name, b := range files {
		w, _ := z.Create(name)
		w.Write(b)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()
	return path
}

func TestValidateAndRender(t *testing.T) {
	path := writeExport(t, nil)
	var out, notes bytes.Buffer
	if err := run([]string{"validate", path}, &out, &notes); err != nil || !strings.Contains(out.String(), "valid: 4 trajectories") {
		t.Fatalf("validate: %v %s", err, out.String())
	}
	out.Reset()
	if err := run([]string{"render", path}, &out, &notes); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(out.String(), "\n"); n != 3 || !strings.Contains(notes.String(), `left out 1: effort "max"`) {
		t.Errorf("rendered %d rows: %s", n, notes.String())
	}
	file := filepath.Join(t.TempDir(), "rows.jsonl")
	if err := run([]string{"render", "-effort", "xhigh", "-o", file, path}, &out, &notes); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(file); bytes.Count(b, []byte("\n")) != 4 {
		t.Errorf("with an effort given: %s", b)
	}
	for _, bad := range [][]string{nil, {"train", path}, {"render"}, {"render", "-split", "eval", path}} {
		if run(bad, &out, &notes) == nil {
			t.Errorf("%v was taken", bad)
		}
	}
}

func TestBadExportsAreRefused(t *testing.T) {
	replace := func(path, old, with string) func(map[string][]byte) {
		return func(files map[string][]byte) {
			if !bytes.Contains(files[path], []byte(old)) {
				t.Fatalf("%s has no %s", path, old)
			}
			files[path] = bytes.Replace(files[path], []byte(old), []byte(with), 1)
		}
	}
	for want, change := range map[string]func(map[string][]byte){
		"no training export":  func(files map[string][]byte) { delete(files, trajectory.ManifestPath) },
		"version 9":           replace(trajectory.ManifestPath, `"version":1`, `"version":9`),
		"doesn't match":       replace(trajectory.RowsPath, "four columns", "nine columns"),
		"unknown field":       replace(trajectory.RowsPath, `"task_id"`, `"grade":1,"task_id"`),
		"looks like a secret": replace(trajectory.RowsPath, "four columns", "password=abcdef123456"),
	} {
		var out bytes.Buffer
		if err := run([]string{"render", writeExport(t, change)}, &out, &out); err == nil || !strings.Contains(err.Error(), want) || out.Len() > 0 {
			t.Errorf("%v, want %q; wrote %d bytes", err, want, out.Len())
		}
	}
	both := writeExport(t, func(files map[string][]byte) {
		rows := strings.Split(strings.TrimSpace(string(files[trajectory.RowsPath])), "\n")
		other := strings.NewReplacer(`"attempt_id":"`, `"attempt_id":"x`, `"split":"train"`, `"split":"validation"`, `"split":"validation"`, `"split":"train"`).Replace(rows[0])
		files[trajectory.RowsPath] = []byte(strings.Join(append(rows, other), "\n") + "\n")
	})
	if err := run([]string{"validate", both}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "is in both") {
		t.Errorf("a family in both splits: %v", err)
	}
}
