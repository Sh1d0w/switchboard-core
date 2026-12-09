package core

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Artifacts: deleting them (the user from the app, or an agent the user asked), and the
// agent tools that list, search and delete them. Agents only ever see their own project's.
// In chat, an artifact is referenced as a markdown link [Title](artifact:<id>), which the
// app opens in its side panel.

const (
	maxAgentDelete = 100  // ids per artifact_delete call
	maxUserDelete  = 1000 // ids per delete from the app (a page of the browser)
)

// ArtifactLink is how agents (and their messages) refer to an artifact: the title on one line,
// brackets as parentheses, at most 120 characters (the apps' "#" writes the same), so that a
// link is always one artifactLinkRe finds; the id when it has no title.
func ArtifactLink(a *store.Artifact) string {
	title := clip(strings.Join(strings.Fields(strings.NewReplacer("[", "(", "]", ")").Replace(a.Title)), " "), 120)
	if title == "" {
		title = a.ID
	}
	return fmt.Sprintf("[%s](artifact:%s)", title, a.ID)
}

// artifactLinkRe finds the artifact links in a message, [Title](artifact:<id>): what the apps'
// composer writes for an artifact picked with "#", what a design canvas comment starts with,
// and what agents write. The apps open the same forms (artifact:<id>, artifact://<id>/).
var artifactLinkRe = regexp.MustCompile(`(?i)\[[^\]\n]{0,300}\]\(artifact:(?://)?(ar_[0-9a-f]{10})/?\)`)

const maxArtifactRefs = 10 // artifacts a message's note names at most

// artifactRefNote is what the agent reads, under the user's message, about the artifacts it
// links: each one of this project that exists, once, in the order linked, by the server's own
// title, kind and version (the title in the link is the one the user saw), and that it reads
// them with artifact_read. The title and the kind are an agent's words (artifact_create takes
// any): each is flattened to one quoted line, so neither can pose as Switchboard's. "" when it links none. Another project's artifact, or one that is
// gone, isn't named. The transcript keeps the message as typed.
func (e *Engine) artifactRefNote(projectID, text string) string {
	if !strings.Contains(strings.ToLower(text), "](artifact:") {
		return ""
	}
	var lines []string
	seen := map[string]bool{}
	more := false
	for _, m := range artifactLinkRe.FindAllStringSubmatch(text, -1) {
		id := strings.ToLower(m[1])
		if seen[id] {
			continue
		}
		seen[id] = true
		if len(seen) > maxArtifactRefs*3 { // (a message of links: only so many are looked up)
			more = true
			break
		}
		a, err := e.st.ArtifactInfo(id) // (not its content: a message may link many)
		if err != nil || a.ProjectID != projectID {
			continue
		}
		if len(lines) == maxArtifactRefs {
			more = true
			break
		}
		lines = append(lines, fmt.Sprintf("- %q: id %s, kind %q, version %d", stateLine(a.Title, 120), a.ID, stateLine(a.Kind, 24), a.Version))
	}
	if len(lines) == 0 {
		return ""
	}
	if more {
		lines = append(lines, "- and more: artifact_read the others the message links by their ids")
	}
	return "[Switchboard] The user's message refers to these artifacts of this project. Read them with artifact_read (by id) before you act on it:\n" +
		strings.Join(lines, "\n")
}

// withArtifactRefs is a message for the agent with its artifact note (artifactRefNote) under it.
func (e *Engine) withArtifactRefs(projectID, body, text string) string {
	if note := e.artifactRefNote(projectID, text); note != "" {
		return body + "\n\n" + note
	}
	return body
}

// DeleteArtifacts deletes artifacts of one project for good, with all their versions and
// the attachments only they referred to. All or nothing: an id that isn't this project's
// deletes nothing. by is "user" or the chat that asked; threadID is the chat whose
// transcript shows it ("" for the user's own deletes: no transcript shows them, and their
// event isn't kept, so the deleted titles aren't either).
func (e *Engine) DeleteArtifacts(projectID, threadID, by string, ids []string, reason string) ([]store.Artifact, error) {
	if len(ids) > maxUserDelete {
		return nil, fmt.Errorf("at most %d artifacts at a time", maxUserDelete)
	}
	deleted, blobs, err := e.st.DeleteArtifacts(projectID, ids)
	if err != nil {
		return nil, err
	}
	e.removeBlobs(blobs)
	gone, titles := make([]string, len(deleted)), make([]string, len(deleted))
	for i, a := range deleted {
		gone[i], titles[i] = a.ID, a.Title
	}
	e.Emit(projectID, threadID, "artifacts_deleted", map[string]any{
		"ids": gone, "titles": titles, "count": len(gone), "reason": reason, "by": by,
	}, threadID == "")
	return deleted, nil
}

// idsArg reads a list of ids from a tool argument: an array of strings, or one string
// (comma or space separated).
func idsArg(v any) []string {
	var out []string
	switch x := v.(type) {
	case []any:
		for _, s := range x {
			if str, ok := s.(string); ok {
				out = append(out, strings.Fields(strings.ReplaceAll(str, ",", " "))...)
			}
		}
	case string:
		out = strings.Fields(strings.ReplaceAll(x, ",", " "))
	}
	return out
}

func agentTime(ms int64) string { return time.UnixMilli(ms).UTC().Format("2006-01-02 15:04 UTC") }

// who names a chat (or the user) for an agent.
func (e *Engine) who(id string) string {
	if id == "user" || id == "" {
		return "the user"
	}
	if t, err := e.st.Thread(id); err == nil {
		name := t.Title
		if name == "" {
			name = t.Role
		}
		if name != "" {
			return fmt.Sprintf("%s (%s)", name, id)
		}
	}
	return id
}

// artifactFilterArgs reads the filters artifact_list and artifact_search share.
func artifactFilterArgs(a map[string]any, defLimit int) store.ArtifactFilter {
	s := func(k string) string { v, _ := a[k].(string); return strings.TrimSpace(v) }
	n := func(k string) int { v, _ := a[k].(float64); return int(v) }
	f := store.ArtifactFilter{Query: s("query"), Sort: s("sort"), Order: s("order"), Limit: n("limit"), Offset: n("offset")}
	if k := s("kind"); k != "" {
		f.Kinds = strings.Fields(strings.ReplaceAll(k, ",", " "))
	}
	if d := n("older_than_days"); d > 0 {
		f.UpdatedBefore = time.Now().Add(-time.Duration(d) * 24 * time.Hour).UnixMilli()
	}
	if f.Limit <= 0 {
		f.Limit = defLimit
	}
	if f.Limit > 200 {
		f.Limit = 200
	}
	if f.Offset < 0 {
		f.Offset = 0
	}
	return f
}

func (e *Engine) toolArtifactList(t *store.Thread, a map[string]any) (string, error) {
	f := artifactFilterArgs(a, 50)
	list, total, err := e.st.ListArtifacts(t.ProjectID, f)
	if err != nil {
		return "", err
	}
	if total == 0 {
		if f.Query != "" || len(f.Kinds) > 0 || f.UpdatedBefore > 0 {
			return "No artifacts match.", nil
		}
		return "No artifacts yet.", nil
	}
	var lines []string
	for i := range list {
		ar := &list[i]
		lines = append(lines, fmt.Sprintf("%s v%d [%s] %s · updated %s · created %s by %s · %d versions · %s · link: %s",
			ar.ID, ar.Version, ar.Kind, ar.Title, agentTime(ar.Updated), agentTime(ar.Created), e.who(ar.ThreadID),
			ar.Versions, humanSize(ar.Size), ArtifactLink(ar)))
	}
	if len(list) < total {
		lines = append(lines, fmt.Sprintf("(%d–%d of %d; pass offset=%d for more)", f.Offset+1, f.Offset+len(list), total, f.Offset+len(list)))
	}
	return strings.Join(lines, "\n"), nil
}

func (e *Engine) toolArtifactSearch(t *store.Thread, a map[string]any) (string, error) {
	f := artifactFilterArgs(a, 10)
	if f.Query == "" {
		return "", fmt.Errorf("query is required (artifact_list lists everything)")
	}
	f.Offset = 0
	list, total, err := e.st.ListArtifacts(t.ProjectID, f)
	if err != nil {
		return "", err
	}
	if total == 0 {
		return fmt.Sprintf("No artifacts match %q.", f.Query), nil
	}
	var parts []string
	for i := range list {
		ar := &list[i]
		p := fmt.Sprintf("%s — id %s, %s, v%d, updated %s, created %s\n  link: %s",
			ar.Title, ar.ID, ar.Kind, ar.Version, agentTime(ar.Updated), agentTime(ar.Created), ArtifactLink(ar))
		if ar.Snippet != "" {
			p += "\n  " + ar.Snippet
		}
		parts = append(parts, p)
	}
	out := strings.Join(parts, "\n\n")
	if len(list) < total {
		out += fmt.Sprintf("\n\n(%d of %d matches; narrow the query or raise limit)", len(list), total)
	}
	return out, nil
}

// errNotAskedToDelete: artifact_delete is only for a turn in which the user spoke (their
// message started it or arrived during it, or they answered a question), never for one an
// agent's message, a helper's report, a schedule or an approval started.
var errNotAskedToDelete = errors.New("deleting artifacts needs the user's request in this turn; nothing was deleted. Ask the user, or tell them which artifacts could go")

func (e *Engine) toolArtifactDelete(t *store.Thread, a map[string]any) (string, error) {
	if t.Kind == "sub" { // (not in a helper's tools either)
		return "", fmt.Errorf("an agent started by another chat can't delete artifacts; tell the agent that started you which ones could go")
	}
	if !e.st.Grant(t.ID).User {
		return "", errNotAskedToDelete
	}
	ids := idsArg(a["ids"])
	reason, _ := a["reason"].(string)
	reason = strings.TrimSpace(reason)
	if len(ids) == 0 {
		return "", fmt.Errorf("ids is required: the artifact ids to delete")
	}
	if reason == "" {
		return "", fmt.Errorf("reason is required: say why, e.g. what the user asked for")
	}
	if len(ids) > maxAgentDelete {
		return "", fmt.Errorf("at most %d artifacts per call; nothing was deleted", maxAgentDelete)
	}
	deleted, err := e.DeleteArtifacts(t.ProjectID, t.ID, t.ID, ids, reason)
	if err != nil {
		return "", fmt.Errorf("%v (nothing was deleted; check the ids with artifact_list)", err)
	}
	titles := make([]string, len(deleted))
	for i, d := range deleted {
		titles[i] = fmt.Sprintf("%s (%s)", d.Title, d.ID)
	}
	return fmt.Sprintf("Deleted %d artifact(s) for good: %s. The user sees this in the chat.", len(deleted), strings.Join(titles, ", ")), nil
}
