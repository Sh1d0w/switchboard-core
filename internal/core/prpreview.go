package core

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The Ready to merge lane's preview of one request (GET …/pulls/{repo}/{n}/preview): what the
// host says of it now (its description rendered and sanitised, commits, files, checks with
// the failing ones' annotations, reviews and threads), the chat that opened it, its sibling
// requests, and the gates a merge from the apps needs (MergePull). Read-only, the user's.

type PullPreview struct {
	Repo         string      `json:"repo"`
	Number       int         `json:"number"`
	Kind         string      `json:"kind"`
	URL          string      `json:"url"`
	Title        string      `json:"title"`
	State        string      `json:"state"`
	Draft        bool        `json:"draft"`
	Branch       string      `json:"branch"`
	Base         string      `json:"base"`
	HeadSHA      string      `json:"head_sha"`
	Author       string      `json:"author"`
	Updated      string      `json:"updated"`
	Additions    int         `json:"additions"`
	Deletions    int         `json:"deletions"`
	ChangedFiles int         `json:"changed_files"`
	Description  string      `json:"description_html"`
	Commits      []PRCommit  `json:"commits"`
	Files        []PRFile    `json:"files"`
	FilesMore    bool        `json:"files_truncated"`
	Checks       PRChecks    `json:"checks"`
	Reviews      []PRReview  `json:"reviews"`
	Threads      []PRThread  `json:"threads"`
	Unresolved   int         `json:"unresolved"`
	ThreadsNote  string      `json:"threads_note,omitempty"`
	Agent        PRAgent     `json:"agent"`
	Related      []PRRelated `json:"related"`
	Gates        []PRGate    `json:"gates"`
	Mergeable    bool        `json:"mergeable"`
	Blocked      string      `json:"blocked,omitempty"`
	Fetched      int64       `json:"fetched"`
	updatedKey   string
	conflicting  bool
}

type PRCommit struct {
	SHA    string `json:"sha"`
	Title  string `json:"title"`
	Author string `json:"author"`
	At     string `json:"at"`
}

type PRFile struct {
	Path      string `json:"path"`
	Status    string `json:"status"` // added | modified | removed | renamed
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
}

type PRChecks struct {
	State string    `json:"state"` // passing | failing | pending | none | unknown
	Note  string    `json:"note,omitempty"`
	Runs  []PRCheck `json:"runs"`
}

type PRCheck struct {
	Name        string         `json:"name"`
	Status      string         `json:"status"` // passing | failing | pending | skipped
	Seconds     int            `json:"seconds,omitempty"`
	URL         string         `json:"url,omitempty"`
	Annotations []PRAnnotation `json:"annotations,omitempty"`
	LogTail     string         `json:"log_tail,omitempty"`
}

type PRAnnotation struct {
	Path    string `json:"path"`
	Line    int    `json:"line"`
	Level   string `json:"level"`
	Message string `json:"message"`
}

type PRReview struct {
	Author string `json:"author"`
	State  string `json:"state"` // approved | changes_requested | commented | dismissed
	At     string `json:"at"`
	Body   string `json:"body,omitempty"`
}

type PRThread struct {
	Path     string      `json:"path,omitempty"`
	Line     int         `json:"line,omitempty"`
	Resolved bool        `json:"resolved"`
	Comments []PRComment `json:"comments"`
}

type PRComment struct {
	Author string `json:"author"`
	Body   string `json:"body"`
	At     string `json:"at"`
}

type PRAgent struct {
	ThreadID string `json:"thread_id"`
	Title    string `json:"title"`
	Status   string `json:"status"`
	Role     string `json:"role"`
	ModelID  string `json:"model_id"`
	Advisor  string `json:"advisor"` // reviewed | running | missing | none (the project has no advisor)
}

type PRRelated struct {
	Repo    string `json:"repo"`
	Number  int    `json:"number"`
	Title   string `json:"title"`
	State   string `json:"state"`
	Checks  string `json:"checks"`
	URL     string `json:"url"`
	HeadSHA string `json:"head_sha"`
	Order   int    `json:"order"` // merge order, 1 first (the project's repository order)
	Current bool   `json:"current,omitempty"`
}

// PRGate is one condition a merge from the apps needs.
type PRGate struct {
	Key    string `json:"key"` // open | checks | conflict | draft | advisor | changes | threads
	OK     bool   `json:"ok"`
	Label  string `json:"label"`
	Detail string `json:"detail,omitempty"`
}

const (
	prPreviewTTL   = 60 * time.Second
	prMediaMax     = 50 << 20
	prLogTailLines = 200
	prFilesMax     = 300
)

type prPreviewEntry struct {
	p   *PullPreview
	at  time.Time
	key string
}

var prPreviews sync.Map // projectID/repo/n → prPreviewEntry

// ErrMergeGate: a merge from the apps refused by a gate (or a moved head).
var ErrMergeGate = errors.New("merge refused")

// MergeRefusal carries the preview a refused merge was judged on.
type MergeRefusal struct {
	Reason  string
	Preview *PullPreview
}

func (m *MergeRefusal) Error() string { return m.Reason }
func (m *MergeRefusal) Unwrap() error { return ErrMergeGate }

// trackedPull is the request a project's chat opened in repo with that number.
func (e *Engine) trackedPull(projectID, repo string, n int) (*store.PullRequest, *store.Project, store.Repo, error) {
	p, err := e.st.Project(projectID)
	if err != nil {
		return nil, nil, store.Repo{}, err
	}
	var r store.Repo
	for _, x := range ProjectRepos(p) {
		if x.Name == repo {
			r = x
		}
	}
	if r.Name == "" || r.Conn == "" {
		return nil, nil, store.Repo{}, fmt.Errorf("%w: no repository %s with a connection in this project", store.ErrNotFound, repo)
	}
	prs, err := e.st.PullRequests(projectID, "")
	if err != nil {
		return nil, nil, store.Repo{}, err
	}
	for i := range prs {
		if prs[i].Repo == repo && prs[i].Number == n {
			return &prs[i], p, r, nil
		}
	}
	return nil, nil, store.Repo{}, fmt.Errorf("%w: no request %s #%d of this project's chats", store.ErrNotFound, repo, n)
}

// PullPreview reads a request's preview (from the cache when its head and update time are
// the same and it's under a minute old, unless fresh).
func (e *Engine) PullPreview(ctx context.Context, projectID, repo string, n int, fresh bool) (*PullPreview, error) {
	pr, p, r, err := e.trackedPull(projectID, repo, n)
	if err != nil {
		return nil, err
	}
	c, token, err := e.hostToken(ctx, r)
	if err != nil {
		return nil, err
	}
	key := fmt.Sprintf("%s/%s/%d", projectID, repo, n)
	cached := func(updated string) *PullPreview { return cachedPreview(key, updated, fresh) }
	proxied := prMediaPath(projectID, repo, n)
	media := func(kind, base string) func(string) string {
		return func(abs string) string {
			u, err := url.Parse(abs)
			if err != nil {
				return ""
			}
			if _, ok := mediaOrigin(kind, base, u); !ok {
				return ""
			}
			return proxied(abs)
		}
	}
	var out *PullPreview
	switch c.Kind {
	case "github":
		out, err = githubPreview(ctx, r.URL, token, n, cached, media("github", ""))
	case "gitlab":
		out, err = gitlabPreview(ctx, c.BaseURL, r.URL, token, n, cached, media("gitlab", c.BaseURL))
	default:
		err = fmt.Errorf("unsupported connection %q", c.Kind)
	}
	if err != nil {
		return nil, err
	}
	prPreviews.Store(key, prPreviewEntry{p: out, at: time.Now(), key: out.updatedKey})
	res := *out // (the chat's side and the gates are read each time: they change here, not on the host)
	e.previewLocal(&res, pr, p, projectID)
	return &res, nil
}

func cachedPreview(key, updated string, fresh bool) *PullPreview {
	if fresh {
		return nil
	}
	if v, ok := prPreviews.Load(key); ok {
		ent := v.(prPreviewEntry)
		if ent.key == updated && time.Since(ent.at) < prPreviewTTL {
			return ent.p
		}
	}
	return nil
}

// previewLocal adds what Switchboard knows: the chat, its advisor review, the related
// requests, and the gates.
func (e *Engine) previewLocal(out *PullPreview, pr *store.PullRequest, p *store.Project, projectID string) {
	out.Repo, out.Kind, out.Branch, out.Base = pr.Repo, pr.Kind, pr.Branch, pr.Base
	out.Agent = PRAgent{ThreadID: pr.ThreadID, Advisor: "none"}
	if t, err := e.st.Thread(pr.ThreadID); err == nil {
		out.Agent.Title, out.Agent.Status, out.Agent.Role, out.Agent.ModelID = t.Title, t.Status, t.Role, t.ModelID
		out.Agent.Advisor = e.advisorReview(t)
	}
	order := map[string]int{}
	for i, r := range ProjectRepos(p) {
		order[r.Name] = i + 1
	}
	if prs, err := e.st.PullRequests(projectID, pr.ThreadID); err == nil {
		out.Related = []PRRelated{}
		for _, x := range prs {
			if x.State == "closed" {
				continue
			}
			out.Related = append(out.Related, PRRelated{Repo: x.Repo, Number: x.Number, Title: x.Title, State: x.State, Checks: x.Checks,
				URL: x.URL, HeadSHA: x.HeadSHA, Order: order[x.Repo], Current: x.Repo == pr.Repo && x.Number == pr.Number})
		}
		sort.SliceStable(out.Related, func(i, j int) bool { return out.Related[i].Order < out.Related[j].Order })
		if len(out.Related) < 2 {
			out.Related = []PRRelated{}
		}
	}
	out.Gates, out.Mergeable, out.Blocked = prGates(out)
}

// advisorReview: whether a consult on the project's advisor model reviewed the chat's work
// (the advisor code-review gate's consult; none when the project has no advisor).
func (e *Engine) advisorReview(t *store.Thread) string {
	m, _, ok := e.advisorFor(t)
	if !ok {
		return "none"
	}
	kids, _ := e.st.Children(t.ID)
	state := "missing"
	for _, k := range kids {
		if !isConsult(&k) || k.ModelID != m.ID {
			continue
		}
		if k.Status == "running" || k.Status == "starting" {
			state = "running"
			continue
		}
		return "reviewed"
	}
	return state
}

// prGates: the conditions a merge from the apps needs, all of them, and the first that fails.
func prGates(p *PullPreview) ([]PRGate, bool, string) {
	advisor := "Advisor review"
	if p.Agent.Advisor == "none" {
		advisor = "No advisor set"
	}
	g := []PRGate{
		{Key: "open", OK: p.State == "open", Label: "Open", Detail: map[bool]string{true: "", false: "it is " + p.State}[p.State == "open"]},
		{Key: "checks", OK: p.Checks.State == "passing", Label: "Checks passing"},
		{Key: "conflict", OK: !p.conflict(), Label: "No conflicts"},
		{Key: "draft", OK: !p.Draft, Label: "Ready for review"},
		{Key: "advisor", OK: p.Agent.Advisor == "reviewed" || p.Agent.Advisor == "none", Label: advisor},
		{Key: "changes", OK: !p.changesRequested(), Label: "No changes requested"},
		{Key: "threads", OK: p.Unresolved == 0, Label: "Threads resolved"},
	}
	for i := range g {
		if g[i].OK {
			continue
		}
		switch g[i].Key {
		case "checks":
			switch p.Checks.State {
			case "failing":
				var names []string
				for _, r := range p.Checks.Runs {
					if r.Status == "failing" {
						names = append(names, r.Name)
					}
				}
				g[i].Detail = "failing: " + strings.Join(clipList(names, 4), ", ")
			case "pending":
				g[i].Detail = "still running"
			case "none":
				g[i].Detail = "no checks ran on this commit"
			default:
				g[i].Detail = "unknown"
				if p.Checks.Note != "" {
					g[i].Detail = p.Checks.Note
				}
			}
		case "conflict":
			g[i].Detail = "conflicts with " + p.Base
		case "draft":
			g[i].Detail = "still a draft"
		case "advisor":
			g[i].Detail = map[string]string{"running": "the review is still running", "missing": "the advisor hasn't reviewed it"}[p.Agent.Advisor]
		case "changes":
			g[i].Detail = "a reviewer asked for changes"
		case "threads":
			g[i].Detail = fmt.Sprintf("%d unresolved", p.Unresolved)
		}
	}
	for _, x := range g {
		if !x.OK {
			why := x.Label
			if x.Detail != "" {
				why += ": " + x.Detail
			}
			return g, false, why
		}
	}
	return g, true, ""
}

func (p *PullPreview) conflict() bool { return p.conflicting }
func (p *PullPreview) changesRequested() bool {
	latest := map[string]string{}
	for _, r := range p.Reviews {
		if r.State != "commented" {
			latest[r.Author] = r.State
		}
	}
	for _, s := range latest {
		if s == "changes_requested" {
			return true
		}
	}
	return false
}

// MergePull merges a request from the apps (the user's click): only at sha, the head the
// user saw, and only while every gate holds, read from the host now.
func (e *Engine) MergePull(ctx context.Context, projectID, repo string, n int, sha, method string) (*PullPreview, error) {
	switch method {
	case "":
		method = "merge"
	case "merge", "squash", "rebase":
	default:
		return nil, fmt.Errorf("method must be merge, squash or rebase")
	}
	if sha == "" {
		return nil, fmt.Errorf("sha is required: the head commit you reviewed")
	}
	pv, err := e.PullPreview(ctx, projectID, repo, n, true)
	if err != nil {
		return nil, err
	}
	if pv.HeadSHA != sha {
		return nil, &MergeRefusal{Reason: fmt.Sprintf("the branch moved: its head is %s now, not %s; review the new commit first", short(pv.HeadSHA), short(sha)), Preview: pv}
	}
	if !pv.Mergeable {
		return nil, &MergeRefusal{Reason: "not mergeable: " + pv.Blocked, Preview: pv}
	}
	pr, _, r, err := e.trackedPull(projectID, repo, n)
	if err != nil {
		return nil, err
	}
	c, token, err := e.hostToken(ctx, r)
	if err != nil {
		return nil, err
	}
	switch c.Kind {
	case "github":
		owner, name, _ := githubOwnerRepo(r.URL)
		var m struct {
			Message string `json:"message"`
			Merged  bool   `json:"merged"`
		}
		if err := httpJSON(ctx, "PUT", fmt.Sprintf("%s/repos/%s/%s/pulls/%d/merge", githubAPI, owner, name, n), ghHeaders(token, "token"),
			map[string]any{"merge_method": method, "sha": sha}, &m); err != nil {
			return nil, err
		}
		if !m.Merged {
			return nil, fmt.Errorf("GitHub did not merge PR #%d: %s", n, m.Message)
		}
	case "gitlab":
		path, err := gitlabProjectPath(c.BaseURL, r.URL)
		if err != nil {
			return nil, err
		}
		in := map[string]any{"sha": sha}
		if method == "squash" {
			in["squash"] = true
		}
		u := strings.TrimRight(c.BaseURL, "/") + "/api/v4/projects/" + url.PathEscape(path) + fmt.Sprintf("/merge_requests/%d/merge", n)
		if err := httpJSON(ctx, "PUT", u, map[string]string{"PRIVATE-TOKEN": token}, in, nil); err != nil {
			return nil, err
		}
	}
	prPreviews.Delete(fmt.Sprintf("%s/%s/%d", projectID, repo, n))
	go func() { // (the watcher's read marks it merged and tells the chats, as for a merge on the host)
		c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		e.checkPull(c, pr)
		e.emitPulls(projectID)
	}()
	pv.State, pv.Mergeable = "merged", false
	return pv, nil
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// ---------- media ----------

// PullMedia fetches an image or video a request's description shows, for the apps: only from
// the host's own attachment origins, with the connection's token where the host needs it
// (it never reaches the apps), and only bytes that are an image or a video.
func (e *Engine) PullMedia(ctx context.Context, projectID, repo string, n int, raw, rng string) (*http.Response, error) {
	_, _, r, err := e.trackedPull(projectID, repo, n)
	if err != nil {
		return nil, err
	}
	c, token, err := e.hostToken(ctx, r)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("bad media URL")
	}
	base := ""
	if c.Kind == "gitlab" {
		base = c.BaseURL
	}
	auth, ok := mediaOrigin(c.Kind, base, u)
	if !ok {
		return nil, fmt.Errorf("%w: not one of the host's attachment URLs", errMediaOrigin)
	}
	req, err := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	if err != nil {
		return nil, err
	}
	if auth {
		if c.Kind == "github" {
			req.Header.Set("Authorization", "token "+token)
		} else {
			req.Header.Set("PRIVATE-TOKEN", token)
		}
	}
	if rng != "" {
		req.Header.Set("Range", rng)
	}
	resp, err := mediaClient(c.Kind, base).Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 && resp.StatusCode != 206 {
		resp.Body.Close()
		return nil, &httpError{Status: resp.StatusCode, Msg: fmt.Sprintf("%s answered HTTP %d", u.Host, resp.StatusCode)}
	}
	if resp.ContentLength > prMediaMax {
		resp.Body.Close()
		return nil, fmt.Errorf("media too large")
	}
	return resp, nil
}

var errMediaOrigin = errors.New("media refused")

// ErrMediaOrigin: PullMedia refused a URL outside the host's attachment origins.
var ErrMediaOrigin = errMediaOrigin

// mediaOrigin: a URL a request's media may come from, and whether it needs the token there.
// GitHub: its attachments (github.com/user-attachments, and a repository's assets), and the
// signed and proxied image hosts (signed URLs: no token); GitLab: the instance's uploads.
func mediaOrigin(kind, gitlabBase string, u *url.URL) (bool, bool) {
	if u.Scheme != "https" || u.User != nil || (u.Port() != "" && u.Port() != "443") {
		return false, false
	}
	h := strings.ToLower(u.Hostname())
	switch kind {
	case "github":
		switch h {
		case "github.com":
			ok := strings.HasPrefix(u.Path, "/user-attachments/") || (strings.Contains(u.Path, "/assets/") && strings.Count(u.Path, "/") >= 4)
			return ok, ok
		case "private-user-images.githubusercontent.com", "user-images.githubusercontent.com", "camo.githubusercontent.com":
			return false, true
		}
	case "gitlab":
		b, err := url.Parse(gitlabBase)
		if err != nil || !strings.EqualFold(b.Hostname(), h) || u.Port() != b.Port() {
			return false, false
		}
		ok := strings.Contains(u.Path, "/uploads/")
		return ok, ok
	}
	return false, false
}

// mediaClient follows redirects only to another allowed media origin, and sends the token on
// none of them (Go drops Authorization off the first host; a GitLab token header is dropped here).
func mediaClient(kind, gitlabBase string) *http.Client {
	return &http.Client{
		Timeout: 60 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > 3 {
				return errors.New("too many redirects")
			}
			if _, ok := mediaOrigin(kind, gitlabBase, req.URL); !ok {
				return errors.New("refusing a redirect off the host's media origins")
			}
			if req.URL.Host != via[0].URL.Host {
				req.Header.Del("PRIVATE-TOKEN")
				req.Header.Del("Authorization")
			}
			return nil
		},
	}
}

// MediaType: an image or video's content type from its first bytes ("" for anything else).
func MediaType(head []byte) string {
	if len(head) >= 8 && (string(head[4:8]) == "ftyp" || string(head[4:8]) == "moov" || string(head[4:8]) == "mdat") {
		if len(head) >= 12 && string(head[8:10]) == "qt" {
			return "video/quicktime"
		}
		return "video/mp4"
	}
	if len(head) >= 4 && head[0] == 0x1a && head[1] == 0x45 && head[2] == 0xdf && head[3] == 0xa3 {
		return "video/webm"
	}
	switch t := http.DetectContentType(head); t {
	case "image/png", "image/jpeg", "image/gif", "image/webp", "image/bmp":
		return t
	}
	return ""
}

// prMediaPath is the server's proxy path for a request's media (relative to the server).
func prMediaPath(projectID, repo string, n int) func(string) string {
	return func(abs string) string {
		return fmt.Sprintf("/api/v1/projects/%s/pulls/%s/%d/media?u=%s", url.PathEscape(projectID), url.PathEscape(repo), n, url.QueryEscape(abs))
	}
}

// HostStatus is the HTTP status a host answered an API call with (0 if it isn't a host's answer).
func HostStatus(err error) int { return statusOf(err) }
