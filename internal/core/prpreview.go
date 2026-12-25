package core

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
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
	FilesNote    string      `json:"files_note,omitempty"`
	Checks       PRChecks    `json:"checks"`
	Reviews      []PRReview  `json:"reviews"`
	ReviewsNote  string      `json:"reviews_note,omitempty"`
	Threads      []PRThread  `json:"threads"`
	Unresolved   int         `json:"unresolved"`
	ThreadsNote  string      `json:"threads_note,omitempty"`
	Comments     []PRComment `json:"comments"` // the conversation, outside review threads
	CommentsNote string      `json:"comments_note,omitempty"`
	CommentAs    string      `json:"comment_as,omitempty"` // whose name a comment from the apps carries
	Agent        PRAgent     `json:"agent"`
	Related      []PRRelated `json:"related"`
	Gates        []PRGate    `json:"gates"`
	advisorSet   bool
	started      []PRGate // of the reviewers and testers the coordinator started (work.go)
	Mergeable    bool     `json:"mergeable"`
	Blocked      string   `json:"blocked,omitempty"`
	Fetched      int64    `json:"fetched"`
	updatedKey   string
	uncacheable  bool // built while the host was still working the request out
	conflicting  bool
	hostBlock    string // what the host says blocks a merge beyond the other gates
}

type PRCommit struct {
	SHA    string `json:"sha"`
	Title  string `json:"title"`
	Author string `json:"author"`
	At     string `json:"at"`

	committed time.Time
}

type PRFile struct {
	Path      string `json:"path"`
	OldPath   string `json:"old_path,omitempty"` // a renamed file's name before
	Status    string `json:"status"`             // added | modified | removed | renamed
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`

	patch    string // (in PullDiff only: the preview is polled)
	tooLarge bool   // the host left the patch out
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
	Advisor  string `json:"advisor"` // reviewed | running, when a consult on the advisor reviews it; else none (no merge waits for one)
	// Stages: how the project's stage agents stand on its work (stages.go); none for a chat held to none
	Stages []stageState `json:"stages,omitempty"`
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
	Key    string `json:"key"` // open | checks | conflict | draft | advisor | tester | reviewer | changes | threads | host
	OK     bool   `json:"ok"`
	Label  string `json:"label"`
	Detail string `json:"detail,omitempty"`
	State  string `json:"state,omitempty"` // tester, reviewer: a stage's state (stages.go), or a started one's (work.go)
}

const (
	prPreviewTTL   = 60 * time.Second
	prMediaMax     = 50 << 20
	prLogTailLines = 200
	prFilesMax     = 300
	prPatchesMax   = 4 << 20 // all of a request's patches together
	prPreviewsMax  = 16      // requests kept in memory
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
	signed := &signedRecorder{urls: map[string]string{}}
	media := mediaRef(c.Kind, mediaScope(c, r), prMediaPath(projectID, repo, n), signed)
	var out *PullPreview
	switch c.Kind {
	case "github":
		out, err = githubPreview(ctx, r.URL, token, n, cached, media)
	case "gitlab":
		out, err = gitlabPreview(ctx, c.BaseURL, r.URL, token, n, cached, media)
	default:
		err = fmt.Errorf("unsupported connection %q", c.Kind)
	}
	if err != nil {
		return nil, err
	}
	if out.uncacheable {
		prPreviews.Delete(key)
		prSigned.Store(key, signed.set())
	} else if v, ok := prPreviews.Load(key); !ok || v.(prPreviewEntry).p != out { // (a hit keeps its age)
		prPreviews.Store(key, prPreviewEntry{p: out, at: time.Now(), key: out.updatedKey})
		prSigned.Store(key, signed.set())
		prunePreviews()
	}
	res := *out // (the chat's side and the gates are read each time: they change here, not on the host)
	res.CommentAs = commentAs(c)
	e.previewLocal(&res, pr, p, projectID)
	return &res, nil
}

// prunePreviews drops the requests no one has read for a while (closed, or no longer open in an app).
func prunePreviews() {
	prPreviews.Range(func(k, v any) bool {
		if time.Since(v.(prPreviewEntry).at) > 10*time.Minute {
			prPreviews.Delete(k)
			prSigned.Delete(k)
			prSignedLocks.Delete(k)
		}
		return true
	})
	for { // (each holds its patches)
		n, oldest, at := 0, any(nil), time.Time{}
		prPreviews.Range(func(k, v any) bool {
			if n++; oldest == nil || v.(prPreviewEntry).at.Before(at) {
				oldest, at = k, v.(prPreviewEntry).at
			}
			return true
		})
		if n <= prPreviewsMax {
			break
		}
		prPreviews.Delete(oldest)
	}
	prSigned.Range(func(k, v any) bool {
		if _, ok := prPreviews.Load(k); !ok && time.Now().After(v.(prSignedSet).until) {
			prSigned.Delete(k)
			prSignedLocks.Delete(k)
		}
		return true
	})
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
		switch a := e.advisorReview(t, out.headCommitted()); a {
		case "reviewed", "running":
			out.Agent.Advisor = a
		default:
			out.advisorSet = a != "none"
		}
		if out.Agent.Stages, err = e.stageStates(t, nil); err != nil { // (not read: closed, not open)
			out.Agent.Stages = []stageState{{Stage: stageReviewer, State: stageMissing, Detail: "Switchboard couldn't read how its stages stand"}}
		}
		checks, err := e.startedChecks(t)
		if err != nil {
			out.started = []PRGate{{Key: stageReviewer, Label: "Reviewers unknown", State: stageMissing, Detail: "Switchboard couldn't read who checks this work"}}
		}
		for _, s := range checks {
			if s.State != stageSkipped {
				out.started = append(out.started, e.startedGate(s))
			}
		}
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

// headCommitted: when the newest commit was made (zero when unknown).
func (p *PullPreview) headCommitted() time.Time {
	var at time.Time
	for _, c := range p.Commits {
		if c.committed.After(at) {
			at = c.committed
		}
	}
	return at
}

// advisorReview: whether a code review by a consult on the project's advisor model covers the
// chat's work (none when the project has no advisor). Only a consult that finished, reported
// and loaded the code-review skill counts: not one that failed or was stopped, nor the
// advisor's advice. Stale when every such review reported before the head's commit was made,
// or when that time isn't known.
func (e *Engine) advisorReview(t *store.Thread, head time.Time) string {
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
		rec, err := e.consultRecErr(k.ID)
		if err != nil || rec.Initiator == advisorInitiator || rec.Stage != "" { // (a stage has its own gate)
			continue
		}
		if k.Status == "running" || k.Status == "starting" {
			state = "running"
			continue
		}
		if k.Status != "done" || rec.Report == 0 || !e.loadedCodeReview(k.ID) {
			continue
		}
		ended := time.UnixMilli(k.Updated)
		if ml, err := e.st.MailByID(rec.Report); err == nil {
			ended = time.UnixMilli(ml.Created)
		}
		if head.IsZero() || ended.Before(head) {
			if state == "missing" {
				state = "stale"
			}
			continue
		}
		return "reviewed"
	}
	return state
}

// loadedCodeReview: the chat loaded the code-review skill (among its last 2000 tool calls).
func (e *Engine) loadedCodeReview(threadID string) bool {
	evs, err := e.st.RecentEvents(threadID, []string{"tool_call"}, 2000)
	if err != nil {
		return false
	}
	for _, ev := range evs {
		var s toolStep
		if json.Unmarshal(ev.Payload, &s) == nil && s.codeReviewLoad() {
			return true
		}
	}
	return false
}

// prGates: the conditions a merge from the apps needs, all of them, and the first that fails.
func prGates(p *PullPreview) ([]PRGate, bool, string) {
	advisor := map[string]string{"reviewed": "Advisor review", "running": "Advisor reviewing"}[p.Agent.Advisor]
	switch {
	case advisor == "" && p.advisorSet:
		advisor = "No advisor review needed"
	case advisor == "":
		advisor = "No advisor set"
	}
	checks := PRGate{Key: "checks", OK: p.Checks.State == "passing", Label: "Checks passing"}
	if p.Checks.State == "none" { // (a check the host requires is its own block: the host gate)
		checks.OK, checks.Label, checks.Detail = true, "No checks ran", "no checks ran on this commit"
	}
	g := []PRGate{
		{Key: "open", OK: p.State == "open", Label: "Open", Detail: map[bool]string{true: "", false: "it is " + p.State}[p.State == "open"]},
		checks,
		{Key: "conflict", OK: !p.conflict(), Label: "No conflicts"},
		{Key: "draft", OK: !p.Draft, Label: "Ready for review"},
		{Key: "advisor", OK: true, Label: advisor}, // (kept for older apps: a set reviewer is what a merge waits for)
	}
	for _, s := range p.Agent.Stages {
		if s.Stage != stagePlanner {
			g = append(g, stageGateOf(s))
		}
	}
	g = append(g, p.started...)
	g = append(g, []PRGate{
		{Key: "changes", OK: !p.changesRequested() && p.ReviewsNote == "", Label: "No changes requested"},
		{Key: "threads", OK: p.Unresolved == 0 && p.ThreadsNote == "", Label: "Threads resolved"},
	}...)
	if p.hostBlock != "" {
		host := "GitHub"
		if p.Kind == "merge_request" {
			host = "GitLab"
		}
		g = append(g, PRGate{Key: "host", OK: false, Label: host + " allows it", Detail: p.hostBlock})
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
				if len(names) == 0 { // GitLab: no job named as failed
					names = []string{"the pipeline"}
				}
				g[i].Detail = "failing: " + strings.Join(clipList(names, 4), ", ")
			case "pending":
				g[i].Detail = "still running"
				if p.Checks.Note != "" {
					g[i].Detail = p.Checks.Note
				}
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
		case "changes":
			g[i].Detail = "a reviewer asked for changes"
			if p.ReviewsNote != "" {
				g[i].Detail = p.ReviewsNote
			}
		case "threads":
			g[i].Detail = fmt.Sprintf("%d unresolved", p.Unresolved)
			if p.ThreadsNote != "" {
				g[i].Detail = p.ThreadsNote
			}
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
	_, _, r, err := e.trackedPull(projectID, repo, n)
	if err != nil {
		return nil, err
	}
	c, token, err := e.hostToken(ctx, r)
	if err != nil {
		return nil, err
	}
	if method == "rebase" && c.Kind == "gitlab" {
		return nil, fmt.Errorf("method must be merge or squash on GitLab")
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
	switch c.Kind {
	case "github":
		owner, name, _ := githubOwnerRepo(r.URL)
		var m struct {
			Message string `json:"message"`
			Merged  bool   `json:"merged"`
		}
		if err := httpJSON(ctx, "PUT", fmt.Sprintf("%s/repos/%s/%s/pulls/%d/merge", githubAPI, owner, name, n), ghHeaders(token, "token"),
			map[string]any{"merge_method": method, "sha": sha}, &m); err != nil {
			if githubWorkflowsRefusal(err.Error()) {
				err = fmt.Errorf("%w%s", err, workflowsRefused(c))
			}
			return nil, e.hostRefusal(ctx, projectID, repo, n, err)
		}
		if !m.Merged {
			return nil, fmt.Errorf("GitHub did not merge PR #%d: %s", n, m.Message)
		}
	case "gitlab":
		path, err := gitlabProjectPath(c.BaseURL, r.URL)
		if err != nil {
			return nil, err
		}
		in := map[string]any{"sha": sha, "squash": method == "squash"}
		u := strings.TrimRight(c.BaseURL, "/") + "/api/v4/projects/" + url.PathEscape(path) + fmt.Sprintf("/merge_requests/%d/merge", n)
		if err := httpJSON(ctx, "PUT", u, map[string]string{"PRIVATE-TOKEN": token}, in, nil); err != nil {
			return nil, e.hostRefusal(ctx, projectID, repo, n, err)
		}
	}
	prPreviews.Delete(fmt.Sprintf("%s/%s/%d", projectID, repo, n))
	e.goBG(func() { // (the watcher's read marks it merged and tells the chats, as for a merge on the host)
		c, cancel := context.WithTimeout(e.bgCtx, 2*time.Minute) // (a running sweep may be waited for)
		defer cancel()
		e.refreshPull(c, projectID, repo, n)
	})
	pv.State, pv.Mergeable = "merged", false
	return pv, nil
}

// hostRefusal: the host's no to a merge the gates allowed (a rule it checks that no gate
// knew, a push that raced the merge) is a refusal with the fresh preview, as the gates' is.
func (e *Engine) hostRefusal(ctx context.Context, projectID, repo string, n int, err error) error {
	switch statusOf(err) {
	case 405, 406, 409, 422:
		pv, perr := e.PullPreview(ctx, projectID, repo, n, true)
		if perr != nil {
			return err
		}
		return &MergeRefusal{Reason: "the host refused the merge: " + err.Error(), Preview: pv}
	}
	return err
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
	m, err := e.mediaAuth(ctx, projectID, repo, n)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("bad media URL")
	}
	auth, ok := m.origin(u)
	if !ok {
		return nil, fmt.Errorf("%w: not one of the host's attachment URLs", errMediaOrigin)
	}
	get := func(u *url.URL) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
		if err != nil {
			return nil, err
		}
		if auth {
			if m.kind == "github" {
				req.Header.Set("Authorization", "token "+m.token)
			} else {
				req.Header.Set("PRIVATE-TOKEN", m.token)
			}
		}
		if rng != "" {
			req.Header.Set("Range", rng)
		}
		return mediaClient(m.kind, m.scope, e.mediaRT).Do(req)
	}
	var resp *http.Response
	if api := gitlabUploadAPI(m, u); api != nil { // (the web route wants a session on a private project; older instances lack the API's)
		if resp, err = get(api); err == nil && resp.StatusCode == 404 {
			resp.Body.Close()
			resp = nil
		}
	}
	if stable, ok := stableMediaURL(u); ok && m.kind == "github" && stable == u.String() {
		key := fmt.Sprintf("%s/%s/%d", projectID, repo, n)
		for again := false; ; again = true {
			s, err := e.signedMedia(ctx, key, n, m, stable, again)
			if err != nil || s == nil {
				break // (not in the description any more: the host's own answer, below)
			}
			if resp, err = get(s); err != nil {
				return nil, err
			}
			if again || (resp.StatusCode != 403 && resp.StatusCode != 404) {
				break
			}
			resp.Body.Close() // (signed a moment too early, or rotated: sign it again once)
			resp = nil
		}
	}
	if resp == nil {
		if resp, err = get(u); err != nil {
			return nil, err
		}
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

type prMediaAuth struct {
	kind, scope, project, token string
	at                          time.Time
}

var prMediaAuths sync.Map // projectID/repo/n → prMediaAuth

// mediaAuth: the request's host and token for its media, kept a few minutes (a description's
// images come in a burst).
func (e *Engine) mediaAuth(ctx context.Context, projectID, repo string, n int) (prMediaAuth, error) {
	key := fmt.Sprintf("%s/%s/%d", projectID, repo, n)
	if v, ok := prMediaAuths.Load(key); ok && time.Since(v.(prMediaAuth).at) < time.Minute { // (a removed connection's token stops soon)
		return v.(prMediaAuth), nil
	}
	_, _, r, err := e.trackedPull(projectID, repo, n)
	if err != nil {
		return prMediaAuth{}, err
	}
	c, token, err := e.hostToken(ctx, r)
	if err != nil {
		return prMediaAuth{}, err
	}
	m := prMediaAuth{kind: c.Kind, scope: mediaScope(c, r), token: token, at: time.Now()}
	if c.Kind == "gitlab" {
		m.project, _ = gitlabProjectPath(c.BaseURL, r.URL)
	}
	prMediaAuths.Range(func(k, v any) bool {
		if time.Since(v.(prMediaAuth).at) > time.Minute {
			prMediaAuths.Delete(k)
		}
		return true
	})
	prMediaAuths.Store(key, m)
	return m, nil
}

// mediaScope: what mediaOrigin checks against: the GitHub repository (owner/name) or the
// GitLab instance's base URL.
func mediaScope(c *store.Connection, r store.Repo) string {
	if c.Kind == "gitlab" {
		return c.BaseURL
	}
	owner, name, _ := githubOwnerRepo(r.URL)
	return owner + "/" + name
}

var gitlabUploadPath = lazyRegexp(`^(?:/-/project/(\d+)|/((?:[^/-][^/]*/)*[^/]+))/uploads/([0-9a-f]{16,64})/([^/]+)$`)

// gitlabUpload: an upload link's parts under the instance's relative root (nil when it isn't one).
func gitlabUpload(prefix string, u *url.URL) []string {
	if !strings.HasPrefix(u.Path, prefix+"/") {
		return nil
	}
	rest := strings.TrimPrefix(u.Path, prefix)
	if strings.HasPrefix(rest, "/api/") {
		return nil
	}
	return gitlabUploadPath.FindStringSubmatch(rest)
}

// gitlabUploadAPI: the API's route for a GitLab upload link (/-/project/<id>/uploads/… or
// /<project path>/uploads/…), which takes the token; nil for anything else.
func gitlabUploadAPI(m prMediaAuth, u *url.URL) *url.URL {
	if m.kind != "gitlab" {
		return nil
	}
	b, err := url.Parse(m.scope)
	if err != nil {
		return nil
	}
	prefix := strings.TrimRight(b.Path, "/")
	g := gitlabUpload(prefix, u)
	if g == nil {
		return nil
	}
	id := g[1]
	if id == "" {
		if !strings.EqualFold(g[2], m.project) {
			return nil
		}
		id = m.project
	}
	api := *u
	api.RawQuery = ""
	api.Path = prefix + "/api/v4/projects/" + id + "/uploads/" + g[3] + "/" + g[4]
	api.RawPath = prefix + "/api/v4/projects/" + url.PathEscape(id) + "/uploads/" + g[3] + "/" + url.PathEscape(g[4])
	return &api
}

// origin: mediaOrigin for this request; on GitLab the token goes only to its own project's
// uploads (another project's is fetched as anyone would).
func (m prMediaAuth) origin(u *url.URL) (bool, bool) {
	auth, ok := mediaOrigin(m.kind, m.scope, u)
	if auth && m.kind == "gitlab" {
		b, _ := url.Parse(m.scope)
		if g := gitlabUpload(strings.TrimRight(b.Path, "/"), u); g[1] == "" && !strings.EqualFold(g[2], m.project) {
			auth = false
		}
	}
	return auth, ok
}

var errMediaOrigin = errors.New("media refused")

// ErrMediaOrigin: PullMedia refused a URL outside the host's attachment origins.
var ErrMediaOrigin = errMediaOrigin

// mediaOrigin: a URL a request's media may come from, and whether it needs the token there.
// GitHub (scope: owner/name): its attachments (github.com/user-attachments, and the
// repository's own assets), and the signed and proxied image hosts (signed URLs: no token);
// GitLab (scope: the instance's base URL): the instance's uploads.
func mediaOrigin(kind, scope string, u *url.URL) (bool, bool) {
	if u.Scheme != "https" || u.User != nil || path.Clean(u.Path) != u.Path || strings.Contains(strings.ToLower(u.EscapedPath()), "%2f") {
		return false, false
	}
	h := strings.ToLower(u.Hostname())
	switch kind {
	case "github":
		if u.Port() != "" && u.Port() != "443" {
			return false, false
		}
		switch h {
		case "github.com":
			ok := strings.HasPrefix(u.Path, "/user-attachments/assets/") ||
				(scope != "/" && strings.HasPrefix(strings.ToLower(u.Path), "/"+strings.ToLower(scope)+"/assets/"))
			return ok, ok
		case "private-user-images.githubusercontent.com", "user-images.githubusercontent.com", "camo.githubusercontent.com":
			return false, true
		}
	case "gitlab":
		b, err := url.Parse(scope)
		if err != nil || !strings.EqualFold(b.Hostname(), h) || u.Port() != b.Port() {
			return false, false
		}
		ok := gitlabUpload(strings.TrimRight(b.Path, "/"), u) != nil
		return ok, ok
	}
	return false, false
}

// UseMediaTransportForTests: where a request's media fetches go (tests in other packages).
func (e *Engine) UseMediaTransportForTests(rt http.RoundTripper) { e.mediaRT = rt }

// githubAssetStore: where github.com/user-attachments/assets/… redirects to (a signed S3 URL:
// a redirect target only, never sent the token).
func githubAssetStore(kind string, u *url.URL) bool {
	return kind == "github" && u.Scheme == "https" && u.User == nil && (u.Port() == "" || u.Port() == "443") &&
		strings.EqualFold(u.Hostname(), "github-production-user-asset-6210df.s3.amazonaws.com")
}

var mediaTransport = func() http.RoundTripper {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = 60 * time.Second
	return t
}()

// mediaClient follows redirects only to another allowed media origin, and sends the token on
// none of them (Go drops Authorization off the first host; a GitLab token header is dropped here).
func mediaClient(kind, scope string, rt http.RoundTripper) *http.Client {
	if rt == nil {
		rt = mediaTransport
	}
	return &http.Client{
		Transport: rt, // (no Client.Timeout: it would cut a long video; the request's context ends it)
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > 3 {
				return errors.New("too many redirects")
			}
			if _, ok := mediaOrigin(kind, scope, req.URL); !ok && !githubAssetStore(kind, req.URL) {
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
		if len(head) >= 12 {
			switch string(head[8:12]) {
			case "avif", "avis":
				return "image/avif"
			case "heic", "heix", "heim", "heis", "hevc", "hevx", "mif1", "msf1":
				return "image/heic"
			}
			if string(head[8:10]) == "qt" {
				return "video/quicktime"
			}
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

// mediaRef turns a description's media URL into the proxy's ("" drops it). A signed URL goes
// in without its signature, so the description stays the same from one read to the next;
// rec keeps the signed one for PullMedia.
func mediaRef(kind, scope string, proxied func(string) string, rec *signedRecorder) func(string) string {
	return func(abs string) string {
		u, err := url.Parse(abs)
		if err != nil {
			return ""
		}
		if _, ok := mediaOrigin(kind, scope, u); !ok {
			return ""
		}
		if stable, ok := stableMediaURL(u); ok && kind == "github" {
			rec.add(stable, abs)
			return proxied(stable)
		}
		return proxied(abs)
	}
}

// stableMediaURL: a GitHub signed media URL without its jwt (new on every read, valid 5 minutes).
func stableMediaURL(u *url.URL) (string, bool) {
	if !strings.EqualFold(u.Hostname(), "private-user-images.githubusercontent.com") {
		return "", false
	}
	q := u.Query()
	q.Del("jwt")
	s := *u
	s.RawQuery = q.Encode()
	return s.String(), true
}

// signedMediaLink: GitHub's link around a signed image (to the same signed URL: dead in 5
// minutes, and new on every read), which the description drops.
func signedMediaLink(abs string) bool {
	u, err := url.Parse(abs)
	if err != nil {
		return false
	}
	_, ok := stableMediaURL(u)
	return ok
}

type signedRecorder struct {
	mu   sync.Mutex
	urls map[string]string
}

func (r *signedRecorder) add(stable, signed string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.urls[stable] = signed
}

// set: the signed URLs, good until the first of them expires (a minute early).
func (r *signedRecorder) set() prSignedSet {
	r.mu.Lock()
	defer r.mu.Unlock()
	until := time.Now().Add(4 * time.Minute)
	for _, s := range r.urls {
		if exp := jwtExpiry(s); !exp.IsZero() && exp.Add(-time.Minute).Before(until) {
			until = exp.Add(-time.Minute)
		}
	}
	return prSignedSet{urls: r.urls, until: until}
}

type prSignedSet struct {
	urls  map[string]string
	until time.Time
}

var (
	prSigned      sync.Map // projectID/repo/n → prSignedSet
	prSignedLocks sync.Map // projectID/repo/n → *sync.Mutex (one re-read at a time)
)

// signedMedia: the newest signed URL for a request's stable one (nil: its description has no
// such media), read again from the host when it's about to expire or force.
func (e *Engine) signedMedia(ctx context.Context, key string, n int, m prMediaAuth, stable string, force bool) (*url.URL, error) {
	lookup := func() (*url.URL, bool) {
		v, ok := prSigned.Load(key)
		if !ok || time.Now().After(v.(prSignedSet).until) {
			return nil, false
		}
		s, ok := v.(prSignedSet).urls[stable]
		if !ok {
			return nil, true
		}
		u, err := url.Parse(s)
		return u, err == nil
	}
	var seen prSignedSet
	if v, ok := prSigned.Load(key); ok {
		seen = v.(prSignedSet)
	}
	if !force {
		if u, ok := lookup(); ok {
			return u, nil
		}
	}
	l, _ := prSignedLocks.LoadOrStore(key, &sync.Mutex{})
	l.(*sync.Mutex).Lock()
	defer l.(*sync.Mutex).Unlock()
	if v, ok := prSigned.Load(key); ok && v.(prSignedSet).until != seen.until { // (another request read it meanwhile)
		if u, ok := lookup(); ok {
			return u, nil
		}
	}
	body, err := githubBodyHTML(ctx, m.scope, m.token, n)
	if err != nil {
		return nil, err
	}
	rec := &signedRecorder{urls: map[string]string{}}
	sanitizeHostHTML(body, nil, mediaRef(m.kind, m.scope, func(string) string { return "x" }, rec))
	prSigned.Store(key, rec.set())
	u, _ := lookup()
	return u, nil
}

// jwtExpiry: a signed URL's jwt's exp (zero when it has none it can read; nothing is verified).
func jwtExpiry(signed string) time.Time {
	u, err := url.Parse(signed)
	if err != nil {
		return time.Time{}
	}
	parts := strings.Split(u.Query().Get("jwt"), ".")
	if len(parts) != 3 {
		return time.Time{}
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}
	}
	var c struct {
		Exp int64 `json:"exp"`
	}
	if json.Unmarshal(raw, &c) != nil || c.Exp == 0 {
		return time.Time{}
	}
	return time.Unix(c.Exp, 0)
}

// HostStatus is the HTTP status a host answered an API call with (0 if it isn't a host's answer).
func HostStatus(err error) int { return statusOf(err) }
