// Command seedvideo writes video artifacts into a server's data directory, for testing the apps'
// video card and viewer without an agent or a chat container. Dev-only: not part of swbctl.
//
//	go run ./internal/tools/seedvideo -data <dir> -project <id> -thread <id|new> -title "…" -file in.mp4 [-versions 3] [-changes] [-artifact <id>]
//
// -thread new makes the chat first (no model: a message to it starts nothing).
// Each version is a full-quality file made from -file with "v<N> · frame <n>" burned in (so
// versions look different and a frame can be told by eye), a review copy as the video tool
// makes it (the same frame rate and frame count, H.264 Main yuv420p, a keyframe every 0.5 s,
// AAC stereo 48 kHz, faststart, 720p on the short side at most), a JPEG poster 1280 wide and an
// .srt of two lines. It's written through the store's own functions, so blob references and
// retention (only the newest version keeps its full-quality file) are as a delivery's, and an
// artifact event is stored for each version. A running server doesn't push those events live
// (its event hub is in its own process): an app sees them when its event stream reconnects.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func main() {
	log.SetFlags(0)
	data := flag.String("data", "", "the server's data directory (holds switchboard.db and blobs/)")
	project := flag.String("project", "", "the project's id")
	thread := flag.String("thread", "", "the chat that made the video (its artifact's chat and every version's author); new: make one (no model)")
	title := flag.String("title", "Seeded video", "the video's title")
	file := flag.String("file", "", "the source video (any format ffmpeg reads)")
	versions := flag.Int("versions", 1, "how many versions to write")
	changes := flag.Bool("changes", false, "versions after the first say they come from review notes, with a change list")
	artifact := flag.String("artifact", "", "add the versions to this video artifact instead of making a new one")
	flag.Parse()
	if *data == "" || *project == "" || *thread == "" || *file == "" || *versions < 1 {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(*data, *project, *thread, *title, *file, *versions, *changes, *artifact); err != nil {
		log.Fatal("seedvideo: ", err)
	}
}

type probe struct {
	duration      float64
	width, height int
	fps           float64
	fpsExpr       string // as ffprobe says it (30000/1001)
	audio         bool
}

func run(data, projectID, threadID, title, file string, versions int, changes bool, artifactID string) error {
	st, err := store.Open(filepath.Join(data, "switchboard.db"))
	if err != nil {
		return err
	}
	defer st.Close()
	if threadID == "new" {
		if _, err := st.Project(projectID); err != nil {
			return fmt.Errorf("project %s: %w", projectID, err)
		}
		nt := &store.Thread{ProjectID: projectID, Kind: "chat", Title: "Video edit"}
		if err := st.CreateThread(nt); err != nil {
			return err
		}
		payload, _ := json.Marshal(nt)
		if err := st.AppendEvent(&store.Event{ProjectID: projectID, ThreadID: nt.ID, Type: "thread", Payload: payload}); err != nil {
			return err
		}
		threadID = nt.ID
		fmt.Printf("made chat %s\n", threadID)
	}
	t, err := st.Thread(threadID)
	if err != nil {
		return fmt.Errorf("chat %s: %w", threadID, err)
	}
	if t.ProjectID != projectID {
		return fmt.Errorf("chat %s is in project %s, not %s", threadID, t.ProjectID, projectID)
	}
	first := 1
	if artifactID != "" {
		a, err := st.ArtifactInfo(artifactID)
		if err != nil {
			return fmt.Errorf("artifact %s: %w", artifactID, err)
		}
		if a.Kind != store.VideoKind || a.ProjectID != projectID {
			return fmt.Errorf("artifact %s is no video of project %s", artifactID, projectID)
		}
		first = a.Version + 1
	}
	src, err := probeFile(file)
	if err != nil {
		return err
	}
	work, err := os.MkdirTemp("", "seedvideo-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	for v := first; v < first+versions; v++ {
		blobs, err := renderVersion(work, file, src, v)
		if err != nil {
			return fmt.Errorf("version %d: %w", v, err)
		}
		shas := map[string]*store.Blob{}
		for role, p := range blobs {
			b, err := putBlob(st, data, projectID, p, role)
			if err != nil {
				return err
			}
			shas[role] = b
		}
		m := manifest(src, v, title, shas, changes && v > 1)
		raw, _ := json.Marshal(m)
		checked, err := core.ParseVideoManifest(raw, func(sha string) (*store.Blob, error) {
			b, err := st.Blob(sha)
			if err == nil && b.ProjectID != projectID {
				return nil, store.ErrNotFound
			}
			return b, err
		})
		if err != nil {
			return err
		}
		vt := ""
		if artifactID == "" {
			vt = store.ArtifactTitle(store.VideoKind, title)
		}
		ar, created, orphans, err := st.PutVideoVersion(store.VideoVersion{ArtifactID: artifactID, ProjectID: projectID, ThreadID: threadID,
			Title: vt, Author: threadID, Content: checked.Content(), Size: checked.File.Size, Retire: core.RetireVideoFile})
		if err != nil {
			return err
		}
		artifactID = ar.ID
		if err := st.Durable(); err == nil { // (the retired files, as the server's removeBlobs)
			for _, sha := range orphans {
				_ = os.Remove(filepath.Join(data, "blobs", sha))
			}
		}
		action := "updated"
		if created {
			action = "created"
		}
		payload, _ := json.Marshal(map[string]any{"id": ar.ID, "title": ar.Title, "kind": ar.Kind, "version": ar.Version, "action": action, "by": threadID})
		if err := st.AppendEvent(&store.Event{ProjectID: projectID, ThreadID: threadID, Type: "artifact", Payload: payload}); err != nil {
			return err
		}
		fmt.Printf("%s version %d: file %s, review %s, poster %s\n", ar.ID, ar.Version, short(shas["file"]), short(shas["review"]), short(shas["poster"]))
	}
	out, _ := json.Marshal(map[string]any{"artifact": artifactID, "thread": threadID, "versions": first + versions - 1})
	fmt.Println(string(out))
	return nil
}

func short(b *store.Blob) string { return b.SHA[:12] }

func probeFile(file string) (*probe, error) {
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration:stream=codec_type,width,height,r_frame_rate",
		"-of", "json", file).Output()
	if err != nil {
		return nil, fmt.Errorf("ffprobe %s: %w", file, err)
	}
	var res struct {
		Format  struct{ Duration string }
		Streams []struct {
			CodecType  string `json:"codec_type"`
			Width      int
			Height     int
			RFrameRate string `json:"r_frame_rate"`
		}
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return nil, err
	}
	p := &probe{}
	p.duration, _ = strconv.ParseFloat(res.Format.Duration, 64)
	for _, s := range res.Streams {
		switch {
		case s.CodecType == "video" && p.width == 0:
			p.width, p.height, p.fpsExpr = s.Width, s.Height, s.RFrameRate
			if n, d, ok := strings.Cut(s.RFrameRate, "/"); ok {
				a, _ := strconv.ParseFloat(n, 64)
				b, _ := strconv.ParseFloat(d, 64)
				if b > 0 {
					p.fps = a / b
				}
			}
		case s.CodecType == "audio":
			p.audio = true
		}
	}
	if p.width == 0 || p.duration <= 0 || p.fps <= 0 || p.fps > 120 {
		return nil, fmt.Errorf("%s: no video stream ffprobe can measure", file)
	}
	return p, nil
}

// renderVersion makes a version's files: file (full quality), review, poster, captions.
func renderVersion(work, file string, src *probe, v int) (map[string]string, error) {
	colors := []string{"red", "orange", "yellow", "lime", "cyan", "dodgerblue", "magenta"}
	color := colors[(v-1)%len(colors)]
	gop := strconv.Itoa(max(1, int(src.fps/2+0.5)))
	full := filepath.Join(work, fmt.Sprintf("v%d.mp4", v))
	mark := fmt.Sprintf("drawbox=x=0:y=0:w=iw/6:h=ih/14:color=%s@0.85:t=fill", color)
	text := fmt.Sprintf(",drawtext=text='v%d  frame %%{n}':x=12:y=(h/14-th)/2:fontsize=h/24:fontcolor=black", v)
	audioIn := []string{}
	audioMap := []string{"-map", "0:a:0"}
	if !src.audio { // (a delivered video always has sound: silence)
		audioIn = []string{"-f", "lavfi", "-t", fmt.Sprintf("%.3f", src.duration), "-i", "anullsrc=channel_layout=stereo:sample_rate=48000"}
		audioMap = []string{"-map", "1:a:0"}
	}
	encode := func(vf string) error {
		args := append([]string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y", "-i", file}, audioIn...)
		args = append(args, "-map", "0:v:0")
		args = append(args, audioMap...)
		args = append(args, "-vf", vf+",format=yuv420p", "-fps_mode", "cfr", "-r", src.fpsExpr,
			"-c:v", "libx264", "-preset", "veryfast", "-crf", "20", "-profile:v", "high",
			"-c:a", "aac", "-ac", "2", "-ar", "48000", "-b:a", "192k", "-shortest", "-movflags", "+faststart", full)
		return ffmpeg(args...)
	}
	if err := encode(mark + text); err != nil { // (an ffmpeg without fonts: the box alone)
		if err := encode(mark); err != nil {
			return nil, err
		}
	}
	review := filepath.Join(work, fmt.Sprintf("v%d-review.mp4", v))
	scale := "scale='if(gt(iw,ih),-2,min(720,iw))':'if(gt(iw,ih),min(720,ih),-2)'"
	if err := ffmpeg("-hide_banner", "-loglevel", "error", "-nostdin", "-y", "-i", full, "-map", "0:v:0", "-map", "0:a:0",
		"-vf", scale+",format=yuv420p", "-fps_mode", "passthrough",
		"-c:v", "libx264", "-preset", "veryfast", "-crf", "23", "-maxrate", "2500k", "-bufsize", "5000k", "-profile:v", "main",
		"-g", gop, "-keyint_min", gop, "-sc_threshold", "0",
		"-c:a", "aac", "-ac", "2", "-ar", "48000", "-b:a", "128k", "-movflags", "+faststart", review); err != nil {
		return nil, err
	}
	poster := filepath.Join(work, fmt.Sprintf("v%d-poster.jpg", v))
	at := fmt.Sprintf("%.3f", min(src.duration/10, 5))
	if err := ffmpeg("-hide_banner", "-loglevel", "error", "-nostdin", "-y", "-ss", at, "-i", full, "-frames:v", "1",
		"-vf", "scale=1280:-2", "-q:v", "3", poster); err != nil {
		return nil, err
	}
	captions := filepath.Join(work, fmt.Sprintf("v%d.srt", v))
	end := min(src.duration, 4)
	srt := fmt.Sprintf("1\n00:00:00,000 --> %s\nVersion %d of the seeded video\n\n2\n%s --> %s\nCaptions come with each version\n",
		srtTime(end/2), v, srtTime(end/2), srtTime(end))
	if err := os.WriteFile(captions, []byte(srt), 0o600); err != nil {
		return nil, err
	}
	return map[string]string{"file": full, "review": review, "poster": poster, "captions": captions}, nil
}

func srtTime(sec float64) string {
	ms := int64(sec * 1000)
	return fmt.Sprintf("%02d:%02d:%02d,%03d", ms/3600000, ms/60000%60, ms/1000%60, ms%1000)
}

func ffmpeg(args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ffmpeg: %v: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// putBlob stores a file as a blob of the project (as the server does: content-addressed,
// streamed, its type from its bytes and name).
func putBlob(st *store.Store, data, projectID, path, role string) (*store.Blob, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	h := sha256.New()
	head := make([]byte, 512)
	n, _ := io.ReadFull(f, head)
	h.Write(head[:n])
	size, err := io.Copy(h, f)
	if err != nil {
		return nil, err
	}
	size += int64(n)
	sha := hex.EncodeToString(h.Sum(nil))
	dst := filepath.Join(data, "blobs", sha)
	if _, err := os.Stat(dst); errors.Is(err, os.ErrNotExist) {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		tmp := dst + ".seed"
		out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
		if err != nil {
			return nil, err
		}
		_, err = io.Copy(out, f)
		if err == nil {
			err = out.Sync()
		}
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err == nil {
			err = os.Rename(tmp, dst)
		}
		if err != nil {
			os.Remove(tmp)
			return nil, err
		}
	}
	name := filepath.Base(path)
	mime := map[string]string{"file": "video/mp4", "review": "video/mp4", "poster": "image/jpeg", "captions": "text/plain; charset=utf-8"}[role]
	b := &store.Blob{SHA: sha, Mime: mime, Size: size, Name: name, ProjectID: projectID}
	if err := st.PutBlob(b); err != nil {
		return nil, err
	}
	return st.Blob(sha)
}

// manifest is a version's manifest as the video tool writes it.
func manifest(src *probe, v int, title string, b map[string]*store.Blob, fromNotes bool) map[string]any {
	rw, rh := src.width, src.height
	if short := min(rw, rh); short > 720 {
		if rw <= rh {
			rh, rw = rh*720/rw, 720
		} else {
			rw, rh = rw*720/rh, 720
		}
		rw, rh = rw/2*2, rh/2*2
	}
	stem := strings.Trim(strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return r
		}
		if r >= 'A' && r <= 'Z' {
			return r + 32
		}
		return '-'
	}, title), "-")
	for strings.Contains(stem, "--") {
		stem = strings.ReplaceAll(stem, "--", "-")
	}
	if stem == "" {
		stem = "video"
	}
	d := src.duration
	m := map[string]any{
		"sbvideo": 1, "duration": d, "width": src.width, "height": src.height, "fps": src.fps,
		"file":     map[string]any{"sha": b["file"].SHA, "name": stem + ".mp4"},
		"review":   map[string]any{"sha": b["review"].SHA, "width": rw, "height": rh},
		"poster":   map[string]any{"sha": b["poster"].SHA, "w": 1280, "h": 1280 * src.height / src.width / 2 * 2, "at": min(d/10, 5)},
		"captions": []map[string]any{{"sha": b["captions"].SHA, "name": stem + ".srt", "lang": "en"}},
		"chapters": []map[string]any{{"t": 0, "title": "Start"}, {"t": d / 2, "title": "The middle"}},
		"summary":  fmt.Sprintf("Version %d of the seeded video: the source with its version and frame number burned in, top left.", v),
		"checks": []map[string]any{
			{"name": "Loudness", "ok": true, "text": "−14.1 LUFS, peak −1.6 dBTP"},
			{"name": "Black frames", "ok": true},
		},
		"project": "seeded",
	}
	if fromNotes {
		m["from_notes"] = map[string]any{"version": v - 1, "count": 3}
		m["changes"] = []map[string]any{
			{"n": 1, "status": "done", "at": min(d, 2.5), "text": "Circle on the button while you say it, 1.4 s."},
			{"n": 2, "status": "partly", "at": min(d, d*0.6), "text": "Slide added; you are bottom left, not right: the right covers the price."},
			{"n": 3, "status": "skipped", "at": nil, "text": "Couldn't remove the cup: it is in front of you the whole shot. I can blur or crop it."},
		}
	}
	return m
}
