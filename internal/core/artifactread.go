package core

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// artifact_read: an artifact's content for the agent, or with save the whole of it for the
// runner to write to a file in the workspace (runner/mcp.ts), so a canvas's CSS and images
// needn't pass through the model.

// fileToSave is a file a tool's answer asks the runner to write. The answer's own text says
// that none was written (an older runner knows nothing of this); once it is, the runner
// answers Head, a line with the path, and Note instead.
type fileToSave struct {
	Name    string `json:"name"`
	Content string `json:"content"`
	Head    string `json:"head"`
	Note    string `json:"note"`
}

// canvasOwnMark is the line design_kit ends the repository's CSS with (OWN_MARK in
// runner/designkit.ts); the design's own rules follow it.
const canvasOwnMark = "/* the canvas's own */"

type fileToSaveKey struct{}

func withFileToSave(ctx context.Context, f **fileToSave) context.Context {
	return context.WithValue(ctx, fileToSaveKey{}, f)
}

func setFileToSave(ctx context.Context, f *fileToSave) {
	if p, ok := ctx.Value(fileToSaveKey{}).(**fileToSave); ok {
		*p = f
	}
}

// versionArg is the version argument: 0 for the newest. One that can't be read is refused,
// never taken for the newest.
func versionArg(a map[string]any) (int, error) {
	switch v := a["version"].(type) {
	case nil:
		return 0, nil
	case float64:
		if v >= 0 && v <= math.MaxInt32 && v == math.Trunc(v) {
			return int(v), nil
		}
	case string:
		if v = strings.TrimSpace(v); v == "" {
			return 0, nil
		}
		if n, err := strconv.ParseInt(v, 10, 32); err == nil && n >= 0 {
			return int(n), nil
		}
	}
	return 0, fmt.Errorf("version must be a whole number, such as 3 (leave it out for the newest)")
}

// artifactToRead is the artifact and version an artifact_read asks for, and its newest version.
func (e *Engine) artifactToRead(t *store.Thread, a map[string]any) (ar *store.Artifact, newest int, err error) {
	id, _ := a["id"].(string)
	id = strings.TrimSpace(id)
	version, err := versionArg(a)
	if err != nil {
		return nil, 0, err
	}
	info, err := e.st.ArtifactInfo(id)
	if err != nil || info.ProjectID != t.ProjectID {
		return nil, 0, fmt.Errorf("no artifact %q", id)
	}
	if ar, err = e.st.Artifact(id, version); errors.Is(err, store.ErrNotFound) {
		return nil, 0, fmt.Errorf("artifact %s has no version %d: its newest is %d", id, version, info.Version)
	} else if err != nil {
		return nil, 0, err
	}
	if flagArg(a, "save") {
		switch {
		case ar.Kind == store.VideoKind:
			return nil, 0, fmt.Errorf("a video has no text to save: read it without save")
		case e.leanNow(t):
			return nil, 0, fmt.Errorf("save works in an agent's workspace, and this chat has none: read it without save, or have an agent save it")
		case e.advisorGuest(t):
			return nil, 0, fmt.Errorf("save writes a file, and you only read here: read it without save")
		}
	}
	return ar, max(info.Version, ar.Version), nil
}

func artifactHead(ar *store.Artifact, newest int) string {
	version := strconv.Itoa(ar.Version)
	if ar.Version < newest {
		version += fmt.Sprintf(" (the newest is %d)", newest)
	}
	return fmt.Sprintf("id: %s\ntitle: %s\nkind: %s\nversion: %s\nlast edited by: %s\n", ar.ID, ar.Title, ar.Kind, version, ar.Author)
}

func (e *Engine) toolArtifactRead(ctx context.Context, t *store.Thread, a map[string]any) (string, error) {
	ar, newest, err := e.artifactToRead(t, a)
	if err != nil {
		return "", err
	}
	head, back := artifactHead(ar, newest), readBack(ar)
	canvas := back != ar.Content // (a page the server built)
	if !flagArg(a, "save") {
		if canvas && ar.Version < newest && (canvasKeptNoteRe.MatchString(back) || canvasKeptURLRe.MatchString(back)) {
			head += fmt.Sprintf("note: an update fills the placeholders below from version %d, not from this one. To bring this version's CSS and images back, read it with save: true and update from that file\n", newest)
		}
		return head + "\n" + back, nil
	}
	f := &fileToSave{Name: fmt.Sprintf("%s-v%d%s", ar.ID, ar.Version, artifactExt(ar.Kind)), Content: ar.Content, Head: head,
		Note: "The file holds the whole content, exactly as stored."}
	if canvas {
		f.Content = canvasSource(ar.Content, true)
		f.Note = `The file is the canvas's source, whole: its CSS in <style id="design">, its images in place.`
		if design := pageDesign(ar.Content); strings.Contains(design, canvasOwnMark) {
			f.Note += " Write your rules after the last " + canvasOwnMark + " line: design_kit replaces the CSS before it with the repository's as it is now."
		} else if strings.TrimSpace(design) != "" {
			f.Note += " The CSS has no " + canvasOwnMark + " line, so design_kit takes all of it for your own. If an older design_kit put the repository's CSS there, take that out before you build again (keep the rules written for the design), or it is in twice and the old one wins."
		}
	}
	f.Note += fmt.Sprintf(" Read it there: it isn't repeated here. To change the artifact, edit the file and pass it to artifact_update (file, base_version %d).", newest)
	setFileToSave(ctx, f)
	return head + "saved to a file: no, nothing was written: this chat's runner is older and doesn't know save (a new chat gets the newer runner). The content as artifact_read gives it without save:\n\n" + back, nil
}

func artifactExt(kind string) string {
	switch kind {
	case "html":
		return ".html"
	case "markdown", "plan":
		return ".md"
	case "mermaid":
		return ".mmd"
	}
	return ".txt"
}

// readBack is an artifact's content as artifact_read gives it: an html canvas as its source,
// with long CSS and images as placeholders (compactCanvas); any other kind as it is.
func readBack(ar *store.Artifact) string {
	if ar.Kind != "html" {
		return ar.Content
	}
	return compactCanvas(ar.Content)
}
