package core

// Editing a pull request's title/description and uploading screenshots and videos for its markdown, from the
// control plane (tokens never enter containers). Restricted to the chat's repositories, like
// the issue tools. Draft/ready state is set_pull_request_state's (prstate.go); the base branch
// is deliberately not reachable.

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

var prToolDefs = []ToolDef{
	{"update_pull_request", "Change the title and/or description of a pull request (GitHub) or merge request (GitLab) on one of your repositories. The body replaces the whole description: read it first if you only want to add to it. To show a screenshot or video in it, upload_media first and paste what it returns.",
		obj(map[string]any{"repo": str("Repository name; optional if the project has one"), "number": map[string]any{"type": "integer", "description": "Pull request / merge request number"}, "title": str("Optional: new title"), "body": str("Optional: new description (markdown), replaces the old one")}, "number")},
	{"upload_media", "Upload a screenshot or video from your workspace (images: png, jpg, gif, webp, max 10 MB; videos: mp4, mov, webm, re-encoded to an H.264 MP4 under 10 MB when larger or in a codec browsers don't play; path under /work) so a pull request description or comment can show it inline. Returns what to paste into update_pull_request, open_pull_request or comment_pull_request: markdown for an image; for a video on GitHub a bare URL, which plays only on a line of its own with a blank line before and after. On GitHub it uploads with the project's GH_TOKEN secret (the user's own token): without one GitHub refuses, and you attach the file in your chat instead (switchboard_attach). Never commit screenshots or videos to your branch for this.",
		obj(map[string]any{"repo": str("Repository name; optional if the project has one"), "path": str("Absolute path under /work")}, "path")},
}

func init() { allTools = append(allTools, prToolDefs...) }

// Where GitHub takes attachments (tests point it at a fake).
var githubUploads = "https://uploads.github.com"

// maxPRMedia: our cap on a file put in a pull request, images and videos alike: GitHub's for
// images, and for videos on free plans (paid: 100 MB); the runner re-encodes a larger video to
// fit (runner/prmedia.ts).
const maxPRMedia = 10 << 20

var mediaExts = map[string]string{".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif", ".webp": "image/webp",
	".mp4": "video/mp4", ".mov": "video/quicktime", ".webm": "video/webm"}

func isVideoName(name string) bool {
	return strings.HasPrefix(mediaExts[strings.ToLower(path.Ext(name))], "video/")
}

// uploadedText starts upload_media's answer when the file went; the proof gate reads it (helperwork.go uploaded).
const uploadedText = "Uploaded. Paste"

var unsafeName = lazyRegexp(`[^A-Za-z0-9._-]+`)

func (e *Engine) prTool(ctx context.Context, t *store.Thread, name string, a map[string]any) (string, error) {
	s := func(k string) string { v, _ := a[k].(string); return strings.TrimSpace(v) }
	var num int
	switch v := a["number"].(type) {
	case float64:
		num = int(v)
	case int:
		num = v
	case string:
		num, _ = strconv.Atoi(strings.TrimSpace(v))
	}
	var fileName string
	var data []byte
	switch name {
	case "update_pull_request":
		if num <= 0 {
			return "", fmt.Errorf("number is required")
		}
		if s("title") == "" && s("body") == "" {
			return "", fmt.Errorf("title or body is required")
		}
	case "upload_media":
		sha := s("sha")
		if sha == "" {
			return "", fmt.Errorf("upload_media needs the file streamed by this chat's runner, which is older than the server: attach the file in the chat instead (switchboard_attach)")
		}
		var err error
		if fileName, data, err = e.mediaUpload(t, cmp.Or(s("upload_name"), s("path")), sha); err != nil {
			return "", err
		}
	default:
		return "", fmt.Errorf("unknown tool %q", name)
	}
	_, r, err := e.issueRepoFor(t, s("repo"))
	if err != nil {
		return "", err
	}
	c, token, err := e.hostToken(ctx, r)
	if err != nil {
		return "", err
	}
	switch c.Kind {
	case "github":
		owner, repo, ok := githubOwnerRepo(r.URL)
		if !ok {
			return "", fmt.Errorf("not a GitHub repository URL: %s", r.URL)
		}
		h := ghHeaders(token, "token")
		if name == "update_pull_request" {
			return githubUpdatePR(ctx, fmt.Sprintf("%s/repos/%s/%s", githubAPI, owner, repo), h, num, s("title"), s("body"))
		}
		return e.uploadToGitHub(ctx, t.ProjectID, owner, repo, token, fileName, data)
	case "gitlab":
		p, err := gitlabProjectPath(c.BaseURL, r.URL)
		if err != nil {
			return "", err
		}
		h := map[string]string{"PRIVATE-TOKEN": token}
		base := strings.TrimRight(c.BaseURL, "/") + "/api/v4/projects/" + url.PathEscape(p)
		if name == "update_pull_request" {
			return gitlabUpdateMR(ctx, base, h, num, s("title"), s("body"))
		}
		return gitlabUploadMedia(ctx, base, h, fileName, data)
	}
	return "", fmt.Errorf("unsupported connection %q", c.Kind)
}

// mediaUpload reads a file the runner streamed out for this chat (PUT /blob), checked like
// mediaFile.
func (e *Engine) mediaUpload(t *store.Thread, p, sha string) (string, []byte, error) {
	if err := checkMediaName(p); err != nil {
		return "", nil, err
	}
	if !store.ValidBlobSHA(sha) || !e.st.HeldBy(t.ID, sha) {
		return "", nil, fmt.Errorf("could not read %s: send it again", p)
	}
	if b, err := e.st.Blob(sha); err != nil {
		return "", nil, fmt.Errorf("could not read %s: send it again", p)
	} else if b.Size > maxPRMedia {
		return "", nil, errTooLarge(p)
	}
	data, err := os.ReadFile(e.BlobPath(sha))
	if err != nil {
		return "", nil, fmt.Errorf("could not read %s: send it again", p)
	}
	return mediaFile(p, data)
}

// dropUploadHold lets go of a file streamed out for an upload, and removes it when nothing else
// refers to it (the same bytes attached in the chat stay).
func (e *Engine) dropUploadHold(t *store.Thread, sha string) {
	if !store.ValidBlobSHA(sha) {
		return
	}
	if orphans, err := e.st.ReleaseHold(t.ID, sha); err == nil {
		e.removeBlobs(orphans)
	}
}

func checkMediaName(p string) error {
	if _, ok := mediaExts[strings.ToLower(path.Ext(p))]; !ok {
		return fmt.Errorf("only png, jpg, gif and webp images and mp4, mov and webm videos can be uploaded")
	}
	return nil
}

func errTooLarge(p string) error {
	if isVideoName(p) {
		return fmt.Errorf("video too large (max 10 MB): make it shorter or smaller, or attach it in the chat instead (switchboard_attach)")
	}
	return fmt.Errorf("image too large (max 10 MB)")
}

// mediaBytesMatch: the bytes are of the type the name gives the host (its content type).
func mediaBytesMatch(ext string, data []byte) bool {
	switch mediaExts[ext] {
	case "video/mp4", "video/quicktime": // (a QuickTime file may start with another atom than ftyp)
		return len(data) >= 8 && slices.Contains([]string{"ftyp", "moov", "mdat", "wide", "free", "skip"}, string(data[4:8]))
	case "video/webm":
		return bytes.HasPrefix(data, []byte{0x1a, 0x45, 0xdf, 0xa3})
	}
	return http.DetectContentType(data) == mediaExts[ext]
}

// mediaFile validates an upload's name and bytes and returns a safe file name.
func mediaFile(p string, data []byte) (string, []byte, error) {
	if err := checkMediaName(p); err != nil {
		return "", nil, err
	}
	ext := strings.ToLower(path.Ext(p))
	if len(data) == 0 {
		return "", nil, fmt.Errorf("could not read %s", p)
	}
	if len(data) > maxPRMedia {
		return "", nil, errTooLarge(p)
	}
	if !mediaBytesMatch(ext, data) {
		return "", nil, fmt.Errorf("%s isn't the %s file its name says", p, strings.TrimPrefix(ext, "."))
	}
	base := strings.Trim(unsafeName.ReplaceAllString(strings.TrimSuffix(path.Base(p), path.Ext(p)), "-"), "-.")
	if base == "" {
		base = "media"
	}
	if len(base) > 60 {
		base = base[:60]
	}
	rb := make([]byte, 4)
	_, _ = rand.Read(rb)
	return fmt.Sprintf("%s-%s-%s%s", time.Now().UTC().Format("20060102-150405"), hex.EncodeToString(rb), base, ext), data, nil
}

// ---------- GitHub ----------

func githubUpdatePR(ctx context.Context, base string, h map[string]string, num int, title, body string) (string, error) {
	in := map[string]any{}
	if title != "" {
		in["title"] = title
	}
	if body != "" {
		in["body"] = body
	}
	var pr struct {
		HTMLURL string `json:"html_url"`
	}
	if err := httpJSON(ctx, "PATCH", fmt.Sprintf("%s/pulls/%d", base, num), h, in, &pr); err != nil {
		return "", err
	}
	return fmt.Sprintf("Updated PR #%d: %s", num, pr.HTMLURL), nil
}

// githubUploadMedia uploads like the browser's drag and drop (and gh --attach) do: to the
// repository's user attachments. Nothing is committed to the repository.
func githubUploadMedia(ctx context.Context, owner, repo string, h map[string]string, name string, data []byte) (string, error) {
	var info struct {
		ID int64 `json:"id"`
	}
	if err := httpJSON(ctx, "GET", fmt.Sprintf("%s/repos/%s/%s", githubAPI, owner, repo), h, nil, &info); err != nil {
		return "", err
	}
	q := url.Values{"name": {name}, "content_type": {mediaExts[strings.ToLower(path.Ext(name))]}, "repository_id": {strconv.FormatInt(info.ID, 10)}}
	req, err := http.NewRequestWithContext(ctx, "POST", githubUploads+"/user-attachments/assets?"+q.Encode(), bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	for k, v := range h {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Accept", "application/json")
	resp, err := gitHostClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var out struct {
		URL     string `json:"url"`
		Href    string `json:"href"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(b, &out)
	if out.URL == "" {
		out.URL = out.Href
	}
	if resp.StatusCode >= 300 || out.URL == "" {
		return "", &uploadRefusal{code: resp.StatusCode, msg: out.Message}
	}
	if isVideoName(name) {
		// (GitHub plays a video only for its bare URL alone in a paragraph: as ![](…) it's a broken
		// picture, in a sentence a plain link)
		return uploadedText + " this URL into the pull request description or a comment on a line of its own, with a blank line before and after " +
			"(GitHub shows a player only then; not as ![](…), not inside a sentence):\n\n" + out.URL + "\n", nil
	}
	return fmt.Sprintf(uploadedText+" this markdown into the pull request description or a comment:\n\n![%s](%s)", name, out.URL), nil
}

// uploadRefusedFor: after GitHub refuses a repository's upload for good (the token can't
// use the user-attachments endpoint: 404, or 401), later uploads there with that token fail at
// once for this long. (403 may be a rate limit and 422 the file: those are tried again.) Uploads failed 80 times in the live server's logs, 69 of them 404s, often in
// bursts of retries (8 in a row in one chat), each a wasted call.
const uploadRefusedFor = time.Hour

type uploadRefusal struct {
	code int
	msg  string
}

func (r *uploadRefusal) Error() string {
	if r.permanent() {
		return fmt.Sprintf("GitHub refused the upload (HTTP %d %s): don't try again; show the file in the chat instead (switchboard_attach)", r.code, r.msg)
	}
	return fmt.Sprintf("GitHub refused the upload (HTTP %d %s): show the file in the chat instead (switchboard_attach)", r.code, r.msg)
}

// permanent: a refusal that another try with the same token won't change.
func (r *uploadRefusal) permanent() bool {
	return r.code == 401 || r.code == 404
}

// refusedLately: GitHub refused this repository's uploads for good lately (uploadGitHub).
type refusedLately string

func (r refusedLately) Error() string { return string(r) }

// refusedForGood: an upload refused, and another try with the same token won't change that.
func refusedForGood(err error) bool {
	var refused *uploadRefusal
	var lately refusedLately
	return errors.As(err, &refused) && refused.permanent() || errors.As(err, &lately)
}

// uploadGitHub uploads a file, unless GitHub refused this repository's uploads for good
// lately: then it fails at once, saying not to try again.
func (e *Engine) uploadGitHub(ctx context.Context, owner, repo, token string, h map[string]string, name string, data []byte) (string, error) {
	sum := sha256.Sum256([]byte(token)) // (another token, a reconnected GitHub, tries again)
	key := strings.ToLower(owner+"/"+repo) + "\x00" + hex.EncodeToString(sum[:8])
	if at, ok := e.uploadRefused.Load(key); ok && time.Since(at.(time.Time)) < uploadRefusedFor {
		return "", refusedLately(fmt.Sprintf("GitHub refuses uploads for %s/%s (it did %s ago): don't try again. Attach the file in the chat instead "+
			"(switchboard_attach): the user sees it there, and you can say in the pull request that the screenshots or videos are in the chat",
			owner, repo, time.Since(at.(time.Time)).Round(time.Minute)))
	}
	out, err := githubUploadMedia(ctx, owner, repo, h, name, data)
	var refused *uploadRefusal
	if errors.As(err, &refused) && refused.permanent() {
		e.uploadRefused.Store(key, time.Now())
	}
	return out, err
}

// githubUserTokenNames: a chat-scope project secret of one of these names is the user's own
// GitHub token, given to the project's agents (gh reads it from the environment). GitHub takes
// uploads only from a user's token, never from a GitHub App's (404), so upload_media
// uses it when there is one (docs/site/concepts/access-decisions.md).
var githubUserTokenNames = []string{"GH_TOKEN", "GITHUB_TOKEN"}

// githubUserToken is the project's GitHub token for its agents ("" none).
func (e *Engine) githubUserToken(projectID string) (name, token string) {
	ss, err := e.st.Secrets(projectID)
	if err != nil {
		return "", ""
	}
	for _, want := range githubUserTokenNames {
		for _, x := range ss {
			if x.Name == want && x.Scope == "chat" && strings.TrimSpace(x.Value) != "" {
				return x.Name, strings.TrimSpace(x.Value)
			}
		}
	}
	return "", ""
}

// uploadToGitHub uploads a file with the project's own GitHub token when it has one, else
// (or when that's refused) with the connection's (appToken), which GitHub refuses when it's an
// App's.
func (e *Engine) uploadToGitHub(ctx context.Context, projectID, owner, repo, appToken, fileName string, data []byte) (string, error) {
	name, tok := e.githubUserToken(projectID)
	if tok != "" {
		out, err := e.uploadGitHub(ctx, owner, repo, tok, ghHeaders(tok, "token"), fileName, data)
		if err == nil {
			return out, nil
		}
		if out, err2 := e.uploadGitHub(ctx, owner, repo, appToken, ghHeaders(appToken, "token"), fileName, data); err2 == nil {
			return out, nil
		}
		return "", fmt.Errorf("%w (tried with the project's %s secret, then the GitHub connection's token)", err, name)
	}
	out, err := e.uploadGitHub(ctx, owner, repo, appToken, ghHeaders(appToken, "token"), fileName, data)
	if refusedForGood(err) {
		return "", fmt.Errorf("%w. For uploads to work, the user saves a GitHub token of their own as the project secret GH_TOKEN (chat scope; a classic token with the repo scope)", err)
	}
	return out, err
}

// ---------- GitLab ----------

func gitlabUpdateMR(ctx context.Context, base string, h map[string]string, num int, title, body string) (string, error) {
	in := map[string]any{}
	if title != "" {
		in["title"] = title
	}
	if body != "" {
		in["description"] = body
	}
	var mr struct {
		WebURL string `json:"web_url"`
	}
	if err := httpJSON(ctx, "PUT", fmt.Sprintf("%s/merge_requests/%d", base, num), h, in, &mr); err != nil {
		return "", err
	}
	return fmt.Sprintf("Updated MR #%d: %s", num, mr.WebURL), nil
}

// gitlabUploadMedia: GitLab's markdown for an upload, ![name](/uploads/…), shows a video's player
// for a video file (mp4, mov, webm), so it's returned as it is for both.
func gitlabUploadMedia(ctx context.Context, base string, h map[string]string, name string, data []byte) (string, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", name)
	if err != nil {
		return "", err
	}
	_, _ = fw.Write(data)
	_ = mw.Close()
	req, err := http.NewRequestWithContext(ctx, "POST", base+"/uploads", &buf)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Accept", "application/json")
	for k, v := range h {
		req.Header.Set(k, v)
	}
	resp, err := gitHostClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var out struct {
		Markdown string `json:"markdown"`
		Message  any    `json:"message"`
	}
	_ = json.Unmarshal(b, &out)
	if resp.StatusCode >= 300 || out.Markdown == "" {
		return "", fmt.Errorf("could not upload the file: HTTP %d %v", resp.StatusCode, out.Message)
	}
	return uploadedText + " this markdown into the merge request description or a comment (it only works in this project):\n\n" + out.Markdown, nil
}
