package runner

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"image/jpeg"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// The runner's MCP server (mcp.ts) answers design_kit in the container and reads an artifact's
// content from file for artifact_create, so the server gets the text, never the path; a file
// outside the workspace is refused there.
func TestMCPDesignKitAndFile(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	dir := t.TempDir()
	sock, work := filepath.Join(dir, "sock"), filepath.Join(dir, "work")
	for _, d := range []string{sock, filepath.Join(work, ".scratch"), filepath.Join(work, "app", "src")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(work, "app", "package.json"), []byte(`{"dependencies":{"react":"19.0.0"}}`), 0o644)
	_ = os.WriteFile(filepath.Join(work, "app", "src", "app.css"), []byte(`:root { --brand: #0fa489; }`), 0o644)
	page := "<!doctype html><html><head><title>A long page</title></head><body>" + strings.Repeat("<p>Hello</p>", 2000) + "</body></html>"
	_ = os.WriteFile(filepath.Join(work, ".scratch", "page.html"), []byte(page), 0o644)

	// the chat's control socket, as the server (swbctl serve) serves it: the tools it got, as it got them
	got := make(chan map[string]any, 4)
	bootSrv := make(chan string, 1) // (the project's script, as the server answers project_bootstrap)
	ln, err := net.Listen("unix", filepath.Join(sock, "ctl.sock"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/tool" {
			var body map[string]any
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &body)
			got <- body
			if body["name"] == "project_bootstrap" {
				resp, _ := json.Marshal(map[string]any{"text": "Bootstrap script (…)", "bootstrap": <-bootSrv})
				_, _ = w.Write(resp)
				return
			}
			_, _ = w.Write([]byte(`{"text":"Created artifact ar_1 (version 1)."}`))
			return
		}
		_, _ = w.Write([]byte(`{}`))
	})}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "mcp.ts")
	cmd.Dir = "."
	cmd.Env = append(os.Environ(), "SB_GUEST=", "SB_SOCK_DIR="+sock, "SB_WORK_DIR="+work) // (a consult's shell would route its calls to /consult/<id>)
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	lines := bufio.NewScanner(out)
	lines.Buffer(make([]byte, 1<<20), 8<<20)
	call := func(id int, name string, args map[string]any) (string, bool) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
		_, _ = in.Write(append(b, '\n'))
		done := make(chan bool, 1)
		var res struct {
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
				IsError bool `json:"isError"`
			} `json:"result"`
		}
		go func() { done <- lines.Scan() }()
		select {
		case ok := <-done:
			if !ok {
				t.Fatalf("%s: no answer", name)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("%s: no answer in 30 s", name)
		}
		if err := json.Unmarshal(lines.Bytes(), &res); err != nil || len(res.Result.Content) == 0 {
			t.Fatalf("%s: %v %s", name, err, lines.Bytes())
		}
		return res.Result.Content[0].Text, res.Result.IsError
	}

	// design_kit: answered in the container, never sent to the server
	if text, isErr := call(1, "design_kit", map[string]any{"repo": "/work/app"}); isErr || !strings.Contains(text, "--brand: #0fa489") {
		t.Fatalf("design_kit: %v %s", isErr, text)
	}
	// artifact_create with file: the server gets the content, and the agent is told the artifact is the copy that counts
	if text, isErr := call(2, "artifact_create", map[string]any{"title": "Page", "kind": "html", "file": "/work/.scratch/page.html"}); isErr || !strings.Contains(text, "Created") ||
		!strings.Contains(text, "The user sees the artifact, not /work/.scratch/page.html: a later change reaches them only through artifact_update") {
		t.Fatalf("artifact_create: %v %s", isErr, text)
	}
	select {
	case body := <-got:
		args, _ := body["args"].(map[string]any)
		if body["name"] != "artifact_create" || args["content"] != page || args["file"] != nil {
			t.Fatalf("the server got %v with content %d bytes and file %v", body["name"], len(args["content"].(string)), args["file"])
		}
	default:
		t.Fatal("design_kit or artifact_create didn't reach the server as it should")
	}
	if len(got) != 0 {
		t.Fatal("design_kit went to the server")
	}
	// project_bootstrap leaves the script as saved in .scratch/bootstrap.sh, and
	// project_bootstrap_save with file sends the file's text as the script
	boot := "apt-get install -y jq\n" + strings.Repeat("echo step\n", 500)
	bootSrv <- boot
	if text, isErr := call(8, "project_bootstrap", map[string]any{}); isErr || !strings.Contains(text, "/work/.scratch/bootstrap.sh") {
		t.Fatalf("project_bootstrap: %v %s", isErr, text)
	}
	<-got
	if b, err := os.ReadFile(filepath.Join(work, ".scratch", "bootstrap.sh")); err != nil || string(b) != boot {
		t.Fatalf("the script left to edit: %v %q", err, b)
	}
	_ = os.WriteFile(filepath.Join(work, ".scratch", "bootstrap.sh"), []byte(boot+"apt-get install -y gh\n"), 0o644)
	if _, isErr := call(9, "project_bootstrap_save", map[string]any{"file": "/work/.scratch/bootstrap.sh", "reason": "add gh"}); isErr {
		t.Fatal("project_bootstrap_save with file failed")
	}
	if body := <-got; body["name"] != "project_bootstrap_save" {
		t.Fatalf("got %v", body["name"])
	} else if args, _ := body["args"].(map[string]any); args["script"] != boot+"apt-get install -y gh\n" || args["file"] != nil {
		t.Fatalf("the server got script %q, file %v", args["script"], args["file"])
	}
	if _, isErr := call(10, "project_bootstrap_save", map[string]any{"file": "/etc/passwd", "reason": "x"}); !isErr {
		t.Fatal("a script from outside the workspace went through")
	}
	// a file outside the workspace is refused in the container
	if text, isErr := call(3, "artifact_create", map[string]any{"title": "x", "kind": "html", "file": "/etc/passwd"}); !isErr || !strings.Contains(text, "workspace") {
		t.Fatalf("outside: %v %s", isErr, text)
	}
	if text, isErr := call(4, "artifact_create", map[string]any{"title": "x", "kind": "html", "file": "../../etc/passwd"}); !isErr || !strings.Contains(text, "workspace") {
		t.Fatalf("outside, relative: %v %s", isErr, text)
	}
	// a file in a repository linked into the workspace is the workspace's
	linked := t.TempDir()
	_ = os.WriteFile(filepath.Join(linked, "p.html"), []byte(page), 0o644)
	_ = os.WriteFile(filepath.Join(linked, "package.json"), []byte(`{}`), 0o644) // (a repository)
	_ = os.Symlink(linked, filepath.Join(work, "repo"))
	if text, isErr := call(7, "artifact_create", map[string]any{"title": "x", "kind": "html", "file": "/work/repo/p.html"}); isErr {
		t.Fatalf("a linked repository's file: %s", text)
	}
	<-got
	// a link in the workspace that leads out, and a pipe (its read would block), are refused
	_ = os.Symlink("/etc/hostname", filepath.Join(work, ".scratch", "out.html"))
	if text, isErr := call(5, "artifact_create", map[string]any{"title": "x", "kind": "html", "file": "/work/.scratch/out.html"}); !isErr || !strings.Contains(text, "workspace") {
		t.Fatalf("a link out: %v %s", isErr, text)
	}
	if err := syscall.Mkfifo(filepath.Join(work, ".scratch", "pipe.html"), 0o644); err != nil {
		t.Fatal(err)
	}
	if text, isErr := call(6, "artifact_create", map[string]any{"title": "x", "kind": "html", "file": "/work/.scratch/pipe.html"}); !isErr || !strings.Contains(text, "isn't a file") {
		t.Fatalf("a pipe: %v %s", isErr, text)
	}
}

// attach on a video (one that didn't come from record: it opens on black) streams the video and
// a poster of its first frame that shows something to the server (PUT /blob), and names the
// poster's blob with the call (poster_sha); a picture gets none, and a poster_sha the agent
// passes itself never reaches the server.
func TestMCPAttachVideoPoster(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed (it is in the chat image)", tool)
		}
	}
	dir := t.TempDir()
	sock, work := filepath.Join(dir, "sock"), filepath.Join(dir, "work")
	for _, d := range []string{sock, filepath.Join(work, ".scratch")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	vid := filepath.Join(work, ".scratch", "flow.mp4")
	if b, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "color=black:s=320x240:r=25:d=1",
		"-f", "lavfi", "-i", "testsrc=s=320x240:r=25:d=1.5", "-filter_complex", "[0][1]concat=n=2:v=1",
		"-pix_fmt", "yuv420p", "-c:v", "libx264", vid).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v %s", err, b)
	}
	pic := filepath.Join(work, ".scratch", "shot.png")
	if b, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc=s=320x240", "-frames:v", "1", pic).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v %s", err, b)
	}

	// the chat's control socket: the blobs it stored by sha, and the tool calls it got
	type stored struct {
		name string
		data []byte
	}
	var mu sync.Mutex
	blobs := map[string]stored{}
	got := make(chan map[string]any, 8)
	ln, err := net.Listen("unix", filepath.Join(sock, "ctl.sock"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "PUT" && strings.HasSuffix(r.URL.Path, "/blob"):
			b, _ := io.ReadAll(r.Body)
			sum := sha256.Sum256(b)
			sha := hex.EncodeToString(sum[:])
			mu.Lock()
			blobs[sha] = stored{r.URL.Query().Get("name"), b}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"sha": sha, "size": len(b), "name": r.URL.Query().Get("name"), "mime": http.DetectContentType(b)})
		case r.URL.Path == "/tool":
			var body map[string]any
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &body)
			got <- body
			_, _ = w.Write([]byte(`{"text":"Shown to the user."}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "mcp.ts")
	cmd.Env = append(os.Environ(), "SB_GUEST=", "SB_SOCK_DIR="+sock, "SB_WORK_DIR="+work) // (a consult's shell would route its calls to /consult/<id>)
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	lines := bufio.NewScanner(out)
	lines.Buffer(make([]byte, 1<<20), 64<<20)
	id := 0
	// attach until it goes to the server (the first call of an unseen file is the look at it)
	attach := func(path string, extra map[string]any) map[string]any {
		t.Helper()
		last := ""
		for try := 0; try < 3; try++ {
			id++
			args := map[string]any{"path": path, "caption": "c"}
			for k, v := range extra {
				args[k] = v
			}
			b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": "attach", "arguments": args}})
			_, _ = in.Write(append(b, '\n'))
			done := make(chan bool, 1)
			go func() { done <- lines.Scan() }()
			select {
			case ok := <-done:
				if !ok {
					t.Fatalf("attach %s: no answer", path)
				}
			case <-time.After(60 * time.Second):
				t.Fatalf("attach %s: no answer in 60 s", path)
			}
			select {
			case body := <-got:
				a, _ := body["args"].(map[string]any)
				return a
			default: // (the look: attach again)
				last = lines.Text()
			}
		}
		t.Fatalf("attach %s never reached the server: %.600s", path, last)
		return nil
	}

	args := attach("/work/.scratch/flow.mp4", map[string]any{"poster_sha": strings.Repeat("f", 64)})
	vsha, _ := args["sha"].(string)
	psha, _ := args["poster_sha"].(string)
	mu.Lock()
	v, p := blobs[vsha], blobs[psha]
	mu.Unlock()
	if v.name != "flow.mp4" || len(v.data) == 0 {
		t.Fatalf("the video wasn't streamed: %v", args)
	}
	if psha == "" || psha == strings.Repeat("f", 64) || p.name != "flow-poster.jpg" || http.DetectContentType(p.data) != "image/jpeg" {
		t.Fatalf("no poster of its own: %v (stored as %q, %d bytes)", args, p.name, len(p.data))
	}
	// the poster is a frame that shows something: not the black second it opens on
	img, err := jpeg.Decode(bytes.NewReader(p.data))
	if err != nil {
		t.Fatal(err)
	}
	var bright int
	bnds := img.Bounds()
	for y := bnds.Min.Y; y < bnds.Max.Y; y += 4 {
		for x := bnds.Min.X; x < bnds.Max.X; x += 4 {
			if r, g, b, _ := img.At(x, y).RGBA(); r+g+b > 3*0x4000 {
				bright++
			}
		}
	}
	if bnds.Dx() != 320 || bright < 100 {
		t.Fatalf("the poster is %dx%d with %d bright samples: black, not the first drawn frame", bnds.Dx(), bnds.Dy(), bright)
	}
	// a picture: no poster, and the agent's own poster_sha doesn't go through
	if args := attach("/work/.scratch/shot.png", map[string]any{"poster_sha": strings.Repeat("e", 64)}); args["poster_sha"] != nil || args["sha"] == nil {
		t.Fatalf("a picture went with %v", args)
	}
	// a file outside the workspace is refused in the container (absolute, relative, by a link)
	_ = os.Symlink("/etc/hostname", filepath.Join(work, ".scratch", "out.png"))
	for _, p := range []string{"/etc/hostname", "../../etc/hostname", "/work/../etc/hostname", "/work/.scratch/out.png"} {
		id++
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": "attach", "arguments": map[string]any{"path": p}}})
		_, _ = in.Write(append(b, '\n'))
		if !lines.Scan() || !strings.Contains(lines.Text(), `"isError":true`) {
			t.Fatalf("attach %s wasn't refused: %s", p, lines.Text())
		}
	}
	if len(got) != 0 {
		t.Fatal("a file outside the workspace reached the server")
	}
}

// upload_media streams the file to the server (PUT /blob) and names it with the call: an image
// as it is, a video over 10 MB re-encoded to an H.264 MP4 under it (upload_name says so); an mkv
// never leaves, and without ffmpeg a video over 10 MB is refused loudly, nothing uploaded.
func TestMCPUploadMedia(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed (it is in the chat image)", tool)
		}
	}
	dir := t.TempDir()
	sock, work := filepath.Join(dir, "sock"), filepath.Join(dir, "work")
	scratch := filepath.Join(work, ".scratch")
	for _, d := range []string{sock, scratch} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ff := func(args ...string) {
		t.Helper()
		if b, err := exec.Command("ffmpeg", append([]string{"-hide_banner", "-loglevel", "error", "-y"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg: %v %s", err, b)
		}
	}
	ff("-f", "lavfi", "-i", "testsrc=s=320x240", "-frames:v", "1", filepath.Join(scratch, "shot.png"))
	ff("-f", "lavfi", "-i", "testsrc2=s=320x240", "-frames:v", "1", filepath.Join(scratch, "again.png"))
	// noise makes it big: about 20 MB in 4 s
	ff("-f", "lavfi", "-i", "testsrc2=s=640x360:r=25:d=4,noise=alls=30:allf=t", "-c:v", "libx264", "-preset", "ultrafast", "-qp", "18",
		"-pix_fmt", "yuv420p", filepath.Join(scratch, "big.mov"))
	if st, _ := os.Stat(filepath.Join(scratch, "big.mov")); st == nil || st.Size() <= 10<<20 {
		t.Fatalf("the test video isn't over 10 MB: %v", st)
	}
	ff("-f", "lavfi", "-i", "testsrc=s=320x240:r=25:d=1", "-c:v", "libx264", "-pix_fmt", "yuv420p", filepath.Join(scratch, "flow.mkv"))
	// small, but in a codec browsers don't play (as HEVC or ProRes from a phone or a Mac)
	ff("-f", "lavfi", "-i", "testsrc=s=320x240:r=25:d=2", "-c:v", "mpeg4", filepath.Join(scratch, "old.mp4"))

	var mu sync.Mutex
	blobs, puts := map[string][]byte{}, map[string]int{}
	var gone atomic.Bool
	got := make(chan map[string]any, 8)
	ln, err := net.Listen("unix", filepath.Join(sock, "ctl.sock"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "PUT" && strings.HasSuffix(r.URL.Path, "/blob"):
			b, _ := io.ReadAll(r.Body)
			sum := sha256.Sum256(b)
			sha := hex.EncodeToString(sum[:])
			mu.Lock()
			blobs[sha] = b
			puts[r.URL.Query().Get("name")]++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"sha": sha, "size": len(b), "name": r.URL.Query().Get("name")})
		case r.URL.Path == "/tool":
			var body map[string]any
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &body)
			// (the file's hold gone before the call came: the runner streams it again, once)
			if a, _ := body["args"].(map[string]any); a["upload_name"] == "again.png" && !gone.Swap(true) {
				_, _ = w.Write([]byte(`{"text":"Error: could not read again.png: send it again","is_error":true}`))
				return
			}
			got <- body
			_, _ = w.Write([]byte(`{"text":"Uploaded. Paste this"}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	// PATH: a directory without ffmpeg, for the runner that must refuse
	noFF := filepath.Join(dir, "bin")
	_ = os.MkdirAll(noFF, 0o755)
	for _, tool := range []string{"nice", "ffprobe", "git"} {
		if p, err := exec.LookPath(tool); err == nil {
			_ = os.Symlink(p, filepath.Join(noFF, tool))
		}
	}
	start := func(env ...string) (func(args map[string]any) (string, map[string]any), func()) {
		cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "mcp.ts")
		cmd.Env = append(append(os.Environ(), "SB_GUEST=", "SB_SOCK_DIR="+sock, "SB_WORK_DIR="+work), env...)
		in, _ := cmd.StdinPipe()
		out, _ := cmd.StdoutPipe()
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		lines := bufio.NewScanner(out)
		lines.Buffer(make([]byte, 1<<20), 64<<20)
		id := 0
		// the call's answer, and the args the server got (nil: it got none)
		call := func(args map[string]any) (string, map[string]any) {
			t.Helper()
			for try := 0; try < 3; try++ {
				id++
				b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": "upload_media", "arguments": args}})
				_, _ = in.Write(append(b, '\n'))
				done := make(chan bool, 1)
				go func() { done <- lines.Scan() }()
				select {
				case ok := <-done:
					if !ok {
						t.Fatalf("upload_media %v: no answer", args)
					}
				case <-time.After(200 * time.Second):
					t.Fatalf("upload_media %v: no answer in 200 s", args)
				}
				select {
				case body := <-got:
					a, _ := body["args"].(map[string]any)
					return lines.Text(), a
				default:
					if !strings.Contains(lines.Text(), "upload_media again") {
						return lines.Text(), nil
					}
				}
			}
			t.Fatalf("upload_media %v never reached the server", args)
			return "", nil
		}
		return call, func() { _ = in.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() }
	}

	call, stop := start()
	defer stop()
	_, a := call(map[string]any{"path": "/work/.scratch/shot.png", "sha": strings.Repeat("f", 64)})
	mu.Lock()
	shot := blobs[a["sha"].(string)]
	mu.Unlock()
	if a["upload_name"] != "shot.png" || a["path"] != "/work/.scratch/shot.png" || http.DetectContentType(shot) != "image/png" || a["data_b64"] != nil {
		t.Fatalf("the picture went as %v", a)
	}
	if out, a := call(map[string]any{"path": "/work/.scratch/again.png"}); a == nil || puts["again.png"] != 2 || !strings.Contains(out, "Uploaded") {
		t.Fatalf("a file whose hold went: %s %v, streamed %d times", out, a, puts["again.png"])
	}
	if out, a := call(map[string]any{"path": "/work/.scratch/flow.mkv"}); a != nil || !strings.Contains(out, "mp4, mov and webm") {
		t.Fatalf("an mkv: %s %v", out, a)
	}
	_, a = call(map[string]any{"path": "/work/.scratch/big.mov"})
	mu.Lock()
	vid := blobs[a["sha"].(string)]
	mu.Unlock()
	if a["upload_name"] != "big.mp4" || len(vid) == 0 || len(vid) > 10<<20 {
		t.Fatalf("the video went as %v, %d bytes", a, len(vid))
	}
	re := filepath.Join(dir, "re.mp4")
	_ = os.WriteFile(re, vid, 0o644)
	if b, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v", "-show_entries", "stream=codec_name,pix_fmt", "-of", "csv=p=0", re).Output(); err != nil || strings.TrimSpace(string(b)) != "h264,yuv420p" {
		t.Fatalf("the re-encoded video: %v %q", err, b)
	}
	out, a := call(map[string]any{"path": "/work/.scratch/old.mp4"})
	if a == nil {
		t.Fatalf("an mpeg4 video: %s", out)
	}
	mu.Lock()
	old := blobs[a["sha"].(string)]
	mu.Unlock()
	_ = os.WriteFile(re, old, 0o644)
	if b, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v", "-show_entries", "stream=codec_name", "-of", "csv=p=0", re).Output(); err != nil || strings.TrimSpace(string(b)) != "h264" || a["upload_name"] != "old.mp4" {
		t.Fatalf("an mpeg4 video went as %v: %v %q", a, err, b)
	}
	if left, _ := filepath.Glob(filepath.Join(os.TempDir(), "sb-media-*", "*.mp4")); len(left) > 0 {
		t.Errorf("the re-encoded copy stayed: %v", left)
	}

	call, stop2 := start("PATH=" + noFF)
	defer stop2()
	if out, a := call(map[string]any{"path": "/work/.scratch/big.mov"}); a != nil || !strings.Contains(out, "no ffmpeg") {
		t.Fatalf("without ffmpeg: %s %v", out, a)
	}
}
