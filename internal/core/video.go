package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"regexp"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A delivered video is an artifact of kind video: each version's content is a manifest naming
// its blobs (the full-quality file, a review copy the apps play, a poster) with what the agent
// says of it. Only the runner's video tool writes one (the ctl tool video_deliver, not listed
// to the model); the page writes refuse the kind (store.ErrVideoKind). Only the newest version
// keeps its full-quality file: writing a version retires the file of every older one (its
// manifest says file null, file_removed true), and the blob goes unless something else has
// it. Every version keeps its review copy, poster and captions.
// switchboard-core: docs/site/reference/client-contract.md (the video kind).

// Bounds of a manifest.
const (
	maxVideoSummary   = 2000
	maxVideoChange    = 500
	maxVideoChanges   = 100
	maxVideoChapters  = 200
	maxVideoChapter   = 200
	maxVideoChecks    = 50
	maxVideoCheckText = 500
	maxVideoCaptions  = 20
	maxVideoDuration  = 24 * 3600 // seconds
	maxVideoSide      = 16384     // pixels
)

// VideoManifest is a video version's content (version sbvideo 1). The JSON keys are a public
// contract: the apps read them.
type VideoManifest struct {
	SBVideo     int             `json:"sbvideo"`
	Duration    float64         `json:"duration"`
	Width       int             `json:"width"`
	Height      int             `json:"height"`
	FPS         float64         `json:"fps"`
	Summary     string          `json:"summary,omitempty"` // (early: a list's snippet reads the start)
	File        *VideoFile      `json:"file"`              // null once retired (FileRemoved)
	FileRemoved bool            `json:"file_removed,omitempty"`
	Review      *VideoReview    `json:"review"`
	Poster      *VideoPoster    `json:"poster"`
	Captions    []VideoCaption  `json:"captions,omitempty"`
	Chapters    []VideoChapter  `json:"chapters,omitempty"`
	FromNotes   *VideoFromNotes `json:"from_notes,omitempty"`
	Changes     []VideoChange   `json:"changes,omitempty"`
	Checks      []VideoCheck    `json:"checks,omitempty"`
	Project     string          `json:"project,omitempty"`
}

type VideoFile struct {
	SHA  string `json:"sha"`
	Name string `json:"name"`
	Mime string `json:"mime"`
	Size int64  `json:"size"`
}

type VideoReview struct {
	SHA    string `json:"sha"`
	Size   int64  `json:"size"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

type VideoPoster struct {
	SHA string  `json:"sha"`
	W   int     `json:"w"`
	H   int     `json:"h"`
	At  float64 `json:"at"`
}

type VideoCaption struct {
	SHA  string `json:"sha"`
	Name string `json:"name"`
	Lang string `json:"lang,omitempty"`
}

type VideoChapter struct {
	T     float64 `json:"t"`
	Title string  `json:"title"`
}

type VideoFromNotes struct {
	Version int `json:"version"`
	Count   int `json:"count"`
}

type VideoChange struct {
	N      int      `json:"n"`
	Status string   `json:"status"` // done | partly | skipped
	At     *float64 `json:"at"`     // null: no one time
	Text   string   `json:"text"`
}

type VideoCheck struct {
	Name string `json:"name"`
	OK   bool   `json:"ok"`
	Text string `json:"text,omitempty"`
}

var videoLangRe = regexp.MustCompile(`^[A-Za-z]{2,3}(-[A-Za-z0-9]{1,8}){0,3}$`)

// ParseVideoManifest checks a manifest an agent's tool sent (unknown keys are dropped, strings
// clipped to their bounds) and returns it as the server stores it. blob reads a blob of the
// delivering chat's project (ErrNotFound for any other): every file it names must be one, the
// file and review copy MP4s, the poster an image; their sizes and types are the server's.
func ParseVideoManifest(raw []byte, blob func(sha string) (*store.Blob, error)) (*VideoManifest, error) {
	var m VideoManifest
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("manifest: %v", err)
	}
	if m.SBVideo != 1 {
		return nil, fmt.Errorf("manifest: sbvideo must be 1")
	}
	finite := func(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }
	if !finite(m.Duration) || m.Duration <= 0 || m.Duration > maxVideoDuration {
		return nil, fmt.Errorf("manifest: duration must be above 0 and at most %d seconds", maxVideoDuration)
	}
	side := func(n int) bool { return n > 0 && n <= maxVideoSide }
	if !side(m.Width) || !side(m.Height) {
		return nil, fmt.Errorf("manifest: width and height must be 1 to %d", maxVideoSide)
	}
	if !finite(m.FPS) || m.FPS <= 0 || m.FPS > 1000 {
		return nil, fmt.Errorf("manifest: fps must be above 0")
	}
	inTime := func(t float64) bool { return finite(t) && t >= 0 && t <= m.Duration }
	// a file of the project, of the kind it must be
	own := func(what, sha string, ok func(mime string) bool, want string) (*store.Blob, error) {
		if !store.ValidBlobSHA(sha) {
			return nil, fmt.Errorf("manifest: %s.sha must be a file's id (64 hex digits)", what)
		}
		b, err := blob(sha)
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("manifest: %s %s is no file of this project (send it with PUT /blob first)", what, sha[:12])
		} else if err != nil {
			return nil, err
		}
		if !ok(b.Mime) {
			return nil, fmt.Errorf("manifest: %s must be %s, and %s is %s", what, want, sha[:12], b.Mime)
		}
		return b, nil
	}
	isMP4 := func(m string) bool { return m == "video/mp4" }
	if m.File == nil {
		return nil, fmt.Errorf("manifest: file is required")
	}
	fb, err := own("file", m.File.SHA, isMP4, "video/mp4")
	if err != nil {
		return nil, err
	}
	name := m.File.Name
	if strings.TrimSpace(name) == "" {
		name = fb.Name
	}
	m.File = &VideoFile{SHA: fb.SHA, Name: CleanAttachmentName(name), Mime: fb.Mime, Size: fb.Size}
	m.FileRemoved = false // (retention's alone)
	if m.Review == nil {
		return nil, fmt.Errorf("manifest: review is required")
	}
	rb, err := own("review", m.Review.SHA, isMP4, "video/mp4")
	if err != nil {
		return nil, err
	}
	if !side(m.Review.Width) || !side(m.Review.Height) {
		return nil, fmt.Errorf("manifest: review.width and review.height must be 1 to %d", maxVideoSide)
	}
	m.Review.Size = rb.Size
	if m.Poster == nil {
		return nil, fmt.Errorf("manifest: poster is required")
	}
	if _, err := own("poster", m.Poster.SHA, func(m string) bool { return strings.HasPrefix(m, "image/") && m != "image/svg+xml" }, "a JPEG or PNG"); err != nil {
		return nil, err
	}
	if !side(m.Poster.W) || !side(m.Poster.H) || !inTime(m.Poster.At) {
		return nil, fmt.Errorf("manifest: poster needs w and h (1 to %d) and at, a time in the video", maxVideoSide)
	}
	if len(m.Captions) > maxVideoCaptions {
		return nil, fmt.Errorf("manifest: at most %d captions files", maxVideoCaptions)
	}
	for i := range m.Captions {
		c := &m.Captions[i]
		cb, err := own(fmt.Sprintf("captions[%d]", i), c.SHA, func(m string) bool { return strings.HasPrefix(m, "text/") }, "a text file (.srt or .vtt)")
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(c.Name) == "" {
			c.Name = cb.Name
		}
		c.Name = CleanAttachmentName(c.Name)
		if c.Lang != "" && !videoLangRe.MatchString(c.Lang) {
			return nil, fmt.Errorf("manifest: captions[%d].lang %q is no language tag (en, pt-BR)", i, clip(c.Lang, 20))
		}
	}
	if len(m.Chapters) > maxVideoChapters {
		return nil, fmt.Errorf("manifest: at most %d chapters", maxVideoChapters)
	}
	for i := range m.Chapters {
		c := &m.Chapters[i]
		if !inTime(c.T) {
			return nil, fmt.Errorf("manifest: chapters[%d].t must be a time in the video", i)
		}
		if c.Title = videoLine(c.Title, maxVideoChapter); c.Title == "" {
			return nil, fmt.Errorf("manifest: chapters[%d] needs a title", i)
		}
	}
	m.Summary = clipText(m.Summary, maxVideoSummary)
	if m.FromNotes != nil && (m.FromNotes.Version < 1 || m.FromNotes.Count < 0 || m.FromNotes.Count > 1000) {
		return nil, fmt.Errorf("manifest: from_notes needs the version reviewed (1 or more) and how many notes")
	}
	if len(m.Changes) > maxVideoChanges {
		return nil, fmt.Errorf("manifest: at most %d changes", maxVideoChanges)
	}
	for i := range m.Changes {
		c := &m.Changes[i]
		switch c.Status {
		case "done", "partly", "skipped":
		default:
			return nil, fmt.Errorf("manifest: changes[%d].status must be done, partly or skipped", i)
		}
		if c.N < 1 {
			return nil, fmt.Errorf("manifest: changes[%d].n must be the note's number (1 or more)", i)
		}
		if c.At != nil && !inTime(*c.At) {
			return nil, fmt.Errorf("manifest: changes[%d].at must be a time in the video, or null", i)
		}
		c.Text = clipText(c.Text, maxVideoChange)
	}
	if len(m.Checks) > maxVideoChecks {
		return nil, fmt.Errorf("manifest: at most %d checks", maxVideoChecks)
	}
	for i := range m.Checks {
		m.Checks[i].Name = videoLine(m.Checks[i].Name, 100)
		m.Checks[i].Text = clipText(m.Checks[i].Text, maxVideoCheckText)
	}
	m.Project = videoLine(m.Project, 64)
	return &m, nil
}

// clipText trims s and cuts it to n characters (valid UTF-8, no NULs).
func clipText(s string, n int) string {
	s = strings.ReplaceAll(strings.ToValidUTF8(s, ""), "\x00", "")
	return clip(strings.TrimSpace(s), n)
}

// videoLine is clipText on one line.
func videoLine(s string, n int) string { return clipText(strings.Join(strings.Fields(s), " "), n) }

// Content is the manifest as a version stores it.
func (m *VideoManifest) Content() string {
	b, _ := json.Marshal(m)
	return string(b)
}

// RetireVideoFile is retention for an older version: its full-quality file goes (the review
// copy, poster and captions stay). ok false: nothing to change (retired already, or not a
// manifest).
func RetireVideoFile(content string) (string, bool) {
	var m VideoManifest
	if json.Unmarshal([]byte(content), &m) != nil || m.SBVideo != 1 || m.File == nil {
		return content, false
	}
	m.File, m.FileRemoved = nil, true
	return m.Content(), true
}

// videoBlob reads a blob a chat may name in a manifest: one of its project (stored for it
// first, held for one of its chats, or named by one of its videos).
func (e *Engine) videoBlob(projectID string) func(string) (*store.Blob, error) {
	return func(sha string) (*store.Blob, error) {
		b, err := e.st.Blob(sha)
		if err != nil {
			return nil, err
		}
		if b.ProjectID == projectID || e.st.HeldInProject(projectID, sha) || e.st.VideoBlobInProject(projectID, sha) {
			return b, nil
		}
		return nil, store.ErrNotFound
	}
}

// deliverVideo is video_deliver: a version of a video artifact (a new one with no artifact),
// written as the manifest says once it's checked. It answers {"id", "version"}.
// isMP4File reports whether a stored file starts as an ISO media file does: a box named ftyp.
func (e *Engine) isMP4File(sha string) bool {
	f, err := os.Open(e.BlobPath(sha))
	if err != nil {
		return false
	}
	defer f.Close()
	head := make([]byte, 8)
	if _, err := io.ReadFull(f, head); err != nil {
		return false
	}
	return string(head[4:8]) == "ftyp"
}

func (e *Engine) deliverVideo(t *store.Thread, raw json.RawMessage) (string, error) {
	var req struct {
		Artifact string          `json:"artifact"`
		Title    string          `json:"title"`
		Manifest json.RawMessage `json:"manifest"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return "", fmt.Errorf("bad arguments: %v", err)
	}
	if len(req.Manifest) == 0 {
		return "", fmt.Errorf("manifest is required")
	}
	m, err := ParseVideoManifest(req.Manifest, e.videoBlob(t.ProjectID))
	if err != nil {
		return "", err
	}
	// an MP4 by its bytes, not only by the name it was sent under (a blob's type comes from its
	// first name: "x.mp4" over any bytes would pass as the video)
	for _, f := range [][2]string{{"file", m.File.SHA}, {"review", m.Review.SHA}} {
		if !e.isMP4File(f[1]) {
			return "", fmt.Errorf("manifest: %s %s isn't an MP4 file (no ftyp box at its start)", f[0], f[1][:12])
		}
	}
	title := store.ArtifactTitle(store.VideoKind, req.Title)
	if strings.TrimSpace(req.Artifact) == "" && title == "" {
		return "", fmt.Errorf("title is required for a new video")
	}
	files := m.shas()
	var held []string
	for _, sha := range files {
		if e.st.HeldBy(t.ID, sha) {
			held = append(held, sha)
		}
	}
	ar, created, orphans, err := e.st.PutVideoVersion(store.VideoVersion{ArtifactID: strings.TrimSpace(req.Artifact), ProjectID: t.ProjectID, ThreadID: t.ID,
		Title: title, Author: t.ID, Content: m.Content(), Size: m.File.Size, Files: files, Held: held, Retire: RetireVideoFile})
	if err != nil {
		return "", err
	}
	e.removeBlobs(orphans)
	action := "updated"
	if created {
		action = "created"
	}
	e.Emit(t.ProjectID, t.ID, "artifact", map[string]any{"id": ar.ID, "title": ar.Title, "kind": ar.Kind, "version": ar.Version, "action": action, "by": t.ID}, false)
	out, _ := json.Marshal(map[string]any{"id": ar.ID, "version": ar.Version})
	return string(out), nil
}

// shas lists the files a manifest names.
func (m *VideoManifest) shas() []string {
	var out []string
	if m.File != nil {
		out = append(out, m.File.SHA)
	}
	if m.Review != nil {
		out = append(out, m.Review.SHA)
	}
	if m.Poster != nil {
		out = append(out, m.Poster.SHA)
	}
	for _, c := range m.Captions {
		out = append(out, c.SHA)
	}
	return out
}

// videoReadBack is artifact_read of a video: what it is and what the agent said of it, in
// words (the manifest's ids mean nothing to a model).
func videoReadBack(ar *store.Artifact, newest int) string {
	head := artifactHead(ar, newest) + "\n"
	var m VideoManifest
	if json.Unmarshal([]byte(ar.Content), &m) != nil || m.SBVideo != 1 {
		return head + "(this version's manifest can't be read)"
	}
	var b strings.Builder
	b.WriteString(head)
	fmt.Fprintf(&b, "Video: %s long, %d×%d, %s fps.\n", clock(m.Duration), m.Width, m.Height, trimFloat(m.FPS))
	if m.File != nil {
		fmt.Fprintf(&b, "File: %s (%s). Only the newest version keeps its full-quality file.\n", m.File.Name, humanSize(m.File.Size))
	} else {
		b.WriteString("File: removed (only the newest version keeps its full-quality file; this version's preview remains).\n")
	}
	if m.Project != "" {
		fmt.Fprintf(&b, "Project: %s\n", m.Project)
	}
	if m.Summary != "" {
		fmt.Fprintf(&b, "\nSummary: %s\n", m.Summary)
	}
	if m.FromNotes != nil {
		fmt.Fprintf(&b, "\nMade from the review of version %d (%d notes).\n", m.FromNotes.Version, m.FromNotes.Count)
	}
	if len(m.Changes) > 0 {
		b.WriteString("\nChanges:\n")
		for _, c := range m.Changes {
			at := ""
			if c.At != nil {
				at = " at " + clock(*c.At)
			}
			fmt.Fprintf(&b, "%d. %s%s: %s\n", c.N, c.Status, at, c.Text)
		}
	}
	if len(m.Chapters) > 0 {
		b.WriteString("\nChapters:\n")
		for _, c := range m.Chapters {
			fmt.Fprintf(&b, "- %s %s\n", clock(c.T), c.Title)
		}
	}
	if len(m.Captions) > 0 {
		var names []string
		for _, c := range m.Captions {
			names = append(names, strings.TrimSpace(c.Name+" "+c.Lang))
		}
		fmt.Fprintf(&b, "\nCaptions: %s\n", strings.Join(names, ", "))
	}
	if len(m.Checks) > 0 {
		b.WriteString("\nChecks:\n")
		for _, c := range m.Checks {
			state := "ok"
			if !c.OK {
				state = "not ok"
			}
			fmt.Fprintf(&b, "- %s: %s%s\n", c.Name, state, map[bool]string{true: ", " + c.Text, false: ""}[c.Text != ""])
		}
	}
	b.WriteString("\nTo change it, load the video-edit skill and use switchboard_video (its notes action reads the user's review notes); deliver makes the next version.")
	return b.String()
}

// clock is a time in a video as people write it: 1:24.6, 1:02:03.5.
func clock(sec float64) string {
	if !(sec >= 0) {
		sec = 0
	}
	tenths := int64(math.Round(sec * 10))
	h, m, s, d := tenths/36000, tenths/600%60, tenths/10%60, tenths%10
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d.%d", h, m, s, d)
	}
	return fmt.Sprintf("%d:%02d.%d", m, s, d)
}

func trimFloat(f float64) string {
	return strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%.3f", f), "0"), ".")
}

// errVideoPage: artifact_create and artifact_update don't write videos.
var errVideoPage = errors.New("a video is changed with switchboard_video deliver (load the video-edit skill first)")

// runnerTool answers the tool calls the runner's file I/O needs, before callTool (tools.go):
// video_deliver (the video tool's own call: not listed to the model), attach of a file the
// runner streamed out first (sha: PUT /blob), and artifact_read of a video. ok false: callTool
// answers it.
func (e *Engine) runnerTool(t *store.Thread, name string, raw json.RawMessage) (out string, ok bool, err error) {
	var a map[string]any
	switch name {
	case "video_deliver", "attach", "artifact_read":
		if len(raw) > 0 && json.Unmarshal(raw, &a) != nil {
			return "", false, nil // (callTool says what's wrong)
		}
	default:
		return "", false, nil
	}
	s := func(k string) string { v, _ := a[k].(string); return strings.TrimSpace(v) }
	switch name {
	case "video_deliver":
		if e.isTidy(t) || e.leanNow(t) { // (the video tool works in the chat's container)
			return "", true, fmt.Errorf("tool %q is not available to this agent", name)
		}
		out, err := e.deliverVideo(t, raw)
		return out, true, err
	case "attach":
		if _, streamed := a["sha"]; !streamed || !e.offers(t, "attach") {
			return "", false, nil
		}
		pages, _ := a["preview_pages"].(float64) // (agentPreview takes 0 to 100000)
		out, err := e.attachStreamed(t, s("sha"), s("path"), s("caption"), s("preview_b64"), int(max(0, min(pages, 1e6))), s("poster_sha"))
		return out, true, err
	case "artifact_read":
		if info, err := e.st.ArtifactInfo(s("id")); err != nil || info.Kind != store.VideoKind || !e.offers(t, name) {
			return "", false, nil
		}
		ar, newest, err := e.artifactToRead(t, a)
		if err != nil {
			return "", false, nil // (callTool says what's wrong)
		}
		return videoReadBack(ar, newest), true, nil
	}
	return "", false, nil
}

// offers: the chat's agent has the tool.
func (e *Engine) offers(t *store.Thread, name string) bool {
	for _, d := range e.toolsFor(t) {
		if d.Name == name {
			return true
		}
	}
	return false
}

// attachStreamed is attach for a file the runner sent with PUT /blob first: shown as a file
// the agent attached (showMedia), the base64 route's behaviour without its size cap.
func (e *Engine) attachStreamed(t *store.Thread, sha, attached, caption, previewB64 string, pages int, posterSHA string) (string, error) {
	// (held for this call from now: a sweep can't take the file before the media event names it)
	if !store.ValidBlobSHA(sha) || !e.st.RenewHold(t.ID, sha, e.now().Add(heldBlobGrace).UnixMilli()) {
		return "", fmt.Errorf("could not read %s: send it again", attached)
	}
	blob, err := e.st.Blob(sha)
	if err != nil {
		return "", err
	}
	if base := CleanAttachmentName(attached[strings.LastIndex(attached, "/")+1:]); base != "" {
		blob.Name = base // (the name it was attached as, whoever stored the bytes first)
	}
	// a document's pages for the apps: the PDF the runner made for its look, else one made here
	preview := e.agentPreview(blob, e.blobHead(sha), previewB64, pages)
	// a video's poster, streamed by the runner just before: held by this chat, or it's left out
	if posterSHA != "" && (posterSHA == sha || !store.ValidBlobSHA(posterSHA) || !e.st.RenewHold(t.ID, posterSHA, e.now().Add(heldBlobGrace).UnixMilli())) {
		posterSHA = ""
	}
	out := e.showMedia(t, blob, caption, attached, preview, posterSHA) // (a helper's: in the main chat too)
	orphans, err := e.st.ReleaseHold(t.ID, sha)                        // (the media event refers to it now)
	e.removeBlobs(orphans)
	if posterSHA != "" {
		if orphans, perr := e.st.ReleaseHold(t.ID, posterSHA); perr == nil {
			e.removeBlobs(orphans)
		}
	}
	return out, err
}
