package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A request's diff and the user's comment on it, for the apps' request view. The diff comes
// from the same read of the host as the preview (prpreview.go), so both name the same head.

// PullDiff is a request's changed files with their patches.
type PullDiff struct {
	HeadSHA   string       `json:"head_sha"`
	Files     []PRFileDiff `json:"files"`
	Truncated bool         `json:"files_truncated"`
	Note      string       `json:"files_note,omitempty"` // the files couldn't be read
}

type PRFileDiff struct {
	PRFile
	Patch string `json:"patch"` // from the first hunk; "" when there is none to show:
	// Omitted: why (large: the host or the server left it out; renamed: nothing but the name
	// changed; binary: a binary or empty file, or a mode change)
	Omitted string `json:"omitted,omitempty"`
}

// PullDiff reads a request's diff (from the preview's cache, unless fresh).
func (e *Engine) PullDiff(ctx context.Context, projectID, repo string, n int, fresh bool) (*PullDiff, error) {
	pv, err := e.PullPreview(ctx, projectID, repo, n, fresh)
	if err != nil {
		return nil, err
	}
	out := &PullDiff{HeadSHA: pv.HeadSHA, Truncated: pv.FilesMore, Note: pv.FilesNote, Files: make([]PRFileDiff, 0, len(pv.Files))}
	for _, f := range pv.Files {
		d := PRFileDiff{PRFile: f, Patch: f.patch}
		switch {
		case f.patch != "":
		case f.tooLarge:
			d.Omitted = "large"
		case f.Status == "renamed":
			d.Omitted = "renamed"
		default:
			d.Omitted = "binary"
		}
		out.Files = append(out.Files, d)
	}
	return out, nil
}

// filesRead ends the files' read: a failure is said (the list isn't simply empty), and the
// patches past maxPatch each and prPatchesMax together are let go.
func (p *PullPreview) filesRead(err error) {
	if err != nil {
		p.FilesNote = "the changed files couldn't be read"
	}
	total := 0
	for i := range p.Files {
		f := &p.Files[i]
		if len(f.patch) > maxPatch || total+len(f.patch) > prPatchesMax {
			f.patch, f.tooLarge = "", true
		}
		total += len(f.patch)
	}
}

func (p *PullPreview) commentsRead(more bool, err error) {
	switch {
	case err != nil:
		p.CommentsNote = "comments couldn't be read"
	case more:
		p.CommentsNote = "more comments than can be read here"
	}
}

// commentAs: the account a comment through the connection is posted by.
func commentAs(c *store.Connection) string {
	if c.Kind == "github" {
		var sec githubSecret
		if json.Unmarshal(c.Secret, &sec) == nil && !sec.isPAT() && sec.Slug != "" {
			return sec.Slug + "[bot]"
		}
	}
	return c.Account
}

// a line GitLab runs as a quick action, past the gates of MergePull
var gitlabMergeCommand = regexp.MustCompile(`(?im)^\s*/merge\b`)

const prCommentMax = 60000 // characters (GitHub takes 65,536)

// CommentPull posts the user's comment on a request's conversation, with the connection's
// account.
func (e *Engine) CommentPull(ctx context.Context, projectID, repo string, n int, body string) (*PRComment, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return nil, errors.New("body is required")
	}
	if utf8.RuneCountInString(body) > prCommentMax {
		return nil, fmt.Errorf("a comment can have at most %d characters", prCommentMax)
	}
	_, _, r, err := e.trackedPull(projectID, repo, n)
	if err != nil {
		return nil, err
	}
	c, token, err := e.hostToken(ctx, r)
	if err != nil {
		return nil, err
	}
	if c.Kind == "gitlab" && gitlabMergeCommand.MatchString(body) {
		return nil, errors.New("GitLab would run /merge from a comment, without the checks here: use Merge instead")
	}
	out := &PRComment{Author: commentAs(c), Body: body, At: time.Now().UTC().Format(time.RFC3339)}
	in := map[string]any{"body": body}
	switch c.Kind {
	case "github":
		owner, name, ok := githubOwnerRepo(r.URL)
		if !ok {
			return nil, fmt.Errorf("not a GitHub repository URL: %s", r.URL)
		}
		err = httpJSON(ctx, "POST", fmt.Sprintf("%s/repos/%s/%s/issues/%d/comments", githubAPI, owner, name, n), ghHeaders(token, "token"), in, nil)
	case "gitlab":
		path, perr := gitlabProjectPath(c.BaseURL, r.URL)
		if perr != nil {
			return nil, perr
		}
		u := strings.TrimRight(c.BaseURL, "/") + "/api/v4/projects/" + url.PathEscape(path) + fmt.Sprintf("/merge_requests/%d/notes", n)
		err = httpJSON(ctx, "POST", u, map[string]string{"PRIVATE-TOKEN": token}, in, nil)
	default:
		err = fmt.Errorf("unsupported connection %q", c.Kind)
	}
	if err != nil {
		return nil, err
	}
	prPreviews.Delete(fmt.Sprintf("%s/%s/%d", projectID, repo, n))
	return out, nil
}
