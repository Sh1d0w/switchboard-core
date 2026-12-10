package runner

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// zeros is an endless reader of zero bytes (a file's worth of them, without the memory).
type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// Files into and out of the container are streamed (ctl.ts): a 300 MB attachment is written to
// the workspace and a 300 MB file goes out with PUT /blob while the runner's memory stays
// flat; a short download leaves no file behind; the server's refusal reaches the caller in
// its own words.
func TestRunnerStreamsBigFiles(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	const big = 300 << 20
	dir := t.TempDir()
	sock, work := filepath.Join(dir, "sock"), filepath.Join(dir, "work")
	_ = os.MkdirAll(sock, 0o755)
	_ = os.MkdirAll(work, 0o755)
	out := filepath.Join(dir, "out.bin")
	f, _ := os.Create(out)
	_ = f.Truncate(big) // (sparse: no disk, no memory)
	f.Close()
	good, short := strings.Repeat("a", 64), strings.Repeat("b", 64)

	var putLen int64
	var putName string
	ln, err := net.Listen("unix", filepath.Join(sock, "ctl.sock"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/attachments/"+good:
			w.Header().Set("Content-Length", strconv.Itoa(big))
			_, _ = io.CopyN(w, zeros{}, big)
		case r.Method == "GET" && r.URL.Path == "/attachments/"+short: // (the connection breaks midway)
			w.Header().Set("Content-Length", strconv.Itoa(10<<20))
			_, _ = io.CopyN(w, zeros{}, 1<<20)
			panic(http.ErrAbortHandler)
		case r.Method == "PUT" && r.URL.Path == "/blob" && r.URL.Query().Get("name") == "too big.mp4":
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_, _ = w.Write([]byte(`{"error":"file too large (max 4 GB)"}`))
		case r.Method == "PUT" && r.URL.Path == "/blob":
			h := sha256.New()
			n, _ := io.Copy(h, r.Body)
			putLen, putName = n, r.URL.Query().Get("name")
			if r.ContentLength != n {
				http.Error(w, "length", http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"sha": hex.EncodeToString(h.Sum(nil)), "mime": "video/mp4", "size": n, "name": putName})
		default:
			http.NotFound(w, r)
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	script := `
import fs from "node:fs";
import { saveFiles, ctlPutFile } from "./ctl.ts";
let peak = 0;
const tick = setInterval(() => (peak = Math.max(peak, process.memoryUsage().rss)), 20);
const base = process.memoryUsage().rss;
const note = await saveFiles([
  { sha: "` + good + `", path: "/work/.attachments/` + good[:12] + `/footage.mp4" },
  { sha: "` + short + `", path: "/work/.attachments/` + short[:12] + `/cut.mp4" },
]);
const put = await ctlPutFile(process.env.OUT, "render.mp4");
const refused = await ctlPutFile(process.env.OUT, "too big.mp4").then(() => "", (e) => e.message);
clearInterval(tick);
peak = Math.max(peak, process.memoryUsage().rss);
console.log(JSON.stringify({ note, put, refused, grew: peak - base }));
`
	cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e", script)
	cmd.Dir = "."
	cmd.Env = append(os.Environ(), "SB_SOCK_DIR="+sock, "SB_WORK_DIR="+work, "OUT="+out)
	cmd.Stderr = os.Stderr
	res, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Note    string
		Put     map[string]any
		Refused string
		Grew    float64
	}
	if err := json.Unmarshal(res, &got); err != nil {
		t.Fatalf("%v: %s", err, res)
	}
	fi, err := os.Stat(filepath.Join(work, ".attachments", good[:12], "footage.mp4"))
	if err != nil || fi.Size() != big {
		t.Fatalf("the attachment: %v %v", fi, err)
	}
	if _, err := os.Stat(filepath.Join(work, ".attachments", short[:12], "cut.mp4")); !os.IsNotExist(err) {
		t.Errorf("a short download left a file: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(work, ".attachments", "*", "*.tmp")); len(left) > 0 {
		t.Errorf("temporary files left: %v", left)
	}
	if !strings.Contains(got.Note, "cut.mp4") || strings.Contains(got.Note, "footage.mp4") {
		t.Errorf("note: %q", got.Note)
	}
	if putLen != big || putName != "render.mp4" || got.Put["size"] != float64(big) {
		t.Errorf("PUT /blob got %d bytes named %q; the runner read %v", putLen, putName, got.Put)
	}
	if got.Refused != "file too large (max 4 GB)" {
		t.Errorf("refusal: %q", got.Refused)
	}
	if got.Grew > 150<<20 { // (whole-file buffers would be 300 MB and more)
		t.Errorf("the runner's memory grew %.0f MB moving 600 MB", got.Grew/(1<<20))
	}
	t.Logf("the runner's memory grew %.1f MB", got.Grew/(1<<20))
}
