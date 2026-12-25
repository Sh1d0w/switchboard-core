package core

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The preview's reads from GitHub and GitLab (prpreview.go): the request first (its head and
// update time key the cache), then the rest at once.

// githubBodyHTML: just a request's rendered description (repo: owner/name), for its media's
// fresh signatures.
func githubBodyHTML(ctx context.Context, repo, token string, n int) (string, error) {
	h := ghHeaders(token, "token")
	h["Accept"] = "application/vnd.github.html+json"
	var pr struct {
		BodyHTML string `json:"body_html"`
	}
	err := httpJSON(ctx, "GET", fmt.Sprintf("%s/repos/%s/pulls/%d", githubAPI, repo, n), h, nil, &pr)
	return pr.BodyHTML, err
}

func githubPreview(ctx context.Context, cloneURL, token string, n int, cached func(string) *PullPreview, media func(string) string) (*PullPreview, error) {
	owner, repo, ok := githubOwnerRepo(cloneURL)
	if !ok {
		return nil, fmt.Errorf("not a GitHub repository URL: %s", cloneURL)
	}
	h := ghHeaders(token, "token")
	base := fmt.Sprintf("%s/repos/%s/%s", githubAPI, owner, repo)
	var pr struct {
		Number         int    `json:"number"`
		HTMLURL        string `json:"html_url"`
		Title          string `json:"title"`
		State          string `json:"state"`
		Merged         bool   `json:"merged"`
		Draft          bool   `json:"draft"`
		BodyHTML       string `json:"body_html"`
		UpdatedAt      string `json:"updated_at"`
		Mergeable      *bool  `json:"mergeable"`
		MergeableState string `json:"mergeable_state"`
		Additions      int    `json:"additions"`
		Deletions      int    `json:"deletions"`
		ChangedFiles   int    `json:"changed_files"`
		User           struct {
			Login string `json:"login"`
		} `json:"user"`
		Head struct {
			SHA string `json:"sha"`
		} `json:"head"`
	}
	hh := map[string]string{}
	for k, v := range h {
		hh[k] = v
	}
	hh["Accept"] = "application/vnd.github.html+json"
	if err := httpJSON(ctx, "GET", fmt.Sprintf("%s/pulls/%d", base, n), hh, nil, &pr); err != nil {
		return nil, err
	}
	key := pr.Head.SHA + "@" + pr.UpdatedAt
	unsettled := pr.State == "open" && !pr.Merged && pr.MergeableState == "unknown" // (GitHub says "unknown" for every merged request too)
	if c := cached(key); c != nil && !unsettled {
		return c, nil
	}
	out := &PullPreview{Number: n, URL: pr.HTMLURL, Title: pr.Title, State: pr.State, Draft: pr.Draft, HeadSHA: pr.Head.SHA,
		Author: pr.User.Login, Updated: pr.UpdatedAt, Additions: pr.Additions, Deletions: pr.Deletions, ChangedFiles: pr.ChangedFiles,
		updatedKey: key, Fetched: time.Now().UnixMilli(), uncacheable: unsettled}
	if pr.Merged {
		out.State = "merged"
	}
	out.conflicting = pr.MergeableState == "dirty" || (pr.Mergeable != nil && !*pr.Mergeable && pr.MergeableState != "unknown")
	switch {
	case out.State != "open":
	case pr.MergeableState == "blocked":
		out.hostBlock = "the branch's rules block it (a required review or check)"
	case pr.MergeableState == "behind":
		out.hostBlock = "it is behind its base: update the branch"
	case pr.MergeableState == "unknown":
		out.hostBlock = "GitHub is still working out whether it can merge"
	}
	out.Description = sanitizeHostHTML(pr.BodyHTML, nil, media)

	var wg sync.WaitGroup
	run := func(f func()) { wg.Add(1); go func() { defer wg.Done(); f() }() }
	run(func() {
		cs, _, _ := hostPages[struct {
			SHA    string `json:"sha"`
			Commit struct {
				Message string `json:"message"`
				Author  struct {
					Name string `json:"name"`
					Date string `json:"date"`
				} `json:"author"`
				Committer struct {
					Date string `json:"date"`
				} `json:"committer"`
			} `json:"commit"`
			Author *struct {
				Login string `json:"login"`
			} `json:"author"`
		}](ctx, fmt.Sprintf("%s/pulls/%d/commits", base, n), h, 3)
		out.Commits = []PRCommit{}
		for _, c := range cs {
			who := c.Commit.Author.Name
			if c.Author != nil && c.Author.Login != "" {
				who = c.Author.Login
			}
			title, _, _ := strings.Cut(c.Commit.Message, "\n")
			out.Commits = append(out.Commits, PRCommit{SHA: c.SHA, Title: title, Author: who, At: c.Commit.Author.Date, committed: parseTime(c.Commit.Committer.Date)})
		}
	})
	run(func() {
		fs, _, err := hostPages[struct {
			Filename  string `json:"filename"`
			Previous  string `json:"previous_filename"`
			Patch     string `json:"patch"`
			Status    string `json:"status"`
			Additions int    `json:"additions"`
			Deletions int    `json:"deletions"`
		}](ctx, fmt.Sprintf("%s/pulls/%d/files", base, n), h, prFilesMax/100)
		out.Files = []PRFile{}
		for _, f := range fs {
			out.Files = append(out.Files, PRFile{Path: f.Filename, OldPath: f.Previous, Status: f.Status, Additions: f.Additions, Deletions: f.Deletions,
				patch: f.Patch, tooLarge: f.Patch == "" && f.Additions+f.Deletions > 0})
		}
		out.FilesMore = pr.ChangedFiles > len(out.Files)
		out.filesRead(err)
	})
	run(func() { out.Checks = githubChecks(ctx, base, h, pr.Head.SHA) })
	run(func() {
		rs, more, err := hostPages[struct {
			State     string `json:"state"`
			Body      string `json:"body"`
			Submitted string `json:"submitted_at"`
			User      struct {
				Login string `json:"login"`
			} `json:"user"`
		}](ctx, fmt.Sprintf("%s/pulls/%d/reviews", base, n), h, 5)
		if err != nil || more {
			out.ReviewsNote = "reviews couldn't be read"
		}
		out.Reviews = []PRReview{}
		for _, r := range rs {
			if r.State == "PENDING" {
				continue
			}
			out.Reviews = append(out.Reviews, PRReview{Author: r.User.Login, State: strings.ToLower(r.State), At: r.Submitted, Body: r.Body})
		}
	})
	run(func() { out.Threads, out.Unresolved, out.ThreadsNote = githubThreads(ctx, base, h, owner, repo, n) })
	run(func() {
		cs, more, err := hostPages[struct {
			Body    string `json:"body"`
			Created string `json:"created_at"`
			User    *struct {
				Login string `json:"login"`
			} `json:"user"`
		}](ctx, fmt.Sprintf("%s/issues/%d/comments", base, n), h, 5)
		out.Comments = []PRComment{}
		for _, c := range cs {
			who := "ghost"
			if c.User != nil {
				who = c.User.Login
			}
			out.Comments = append(out.Comments, PRComment{Author: who, Body: c.Body, At: c.Created})
		}
		out.commentsRead(more, err)
	})
	wg.Wait()
	return out, nil
}

// githubChecks: the head's check runs and commit statuses, the failing runs with their
// annotations (the logs need actions: read, which the connection doesn't ask for).
func githubChecks(ctx context.Context, base string, h map[string]string, sha string) PRChecks {
	type checkRun struct {
		ID          int64  `json:"id"`
		Name        string `json:"name"`
		Status      string `json:"status"`
		Conclusion  string `json:"conclusion"`
		HTMLURL     string `json:"html_url"`
		StartedAt   string `json:"started_at"`
		CompletedAt string `json:"completed_at"`
		Output      struct {
			Annotations int `json:"annotations_count"`
		} `json:"output"`
	}
	var runs []checkRun
	total := 0
	var runsErr error
	for page := 1; page <= 5; page++ {
		var pg struct {
			Total int        `json:"total_count"`
			Runs  []checkRun `json:"check_runs"`
		}
		if runsErr = httpJSON(ctx, "GET", fmt.Sprintf("%s/commits/%s/check-runs?per_page=100&page=%d", base, url.PathEscape(sha), page), h, nil, &pg); runsErr != nil {
			break
		}
		runs, total = append(runs, pg.Runs...), pg.Total
		if len(runs) >= total || len(pg.Runs) == 0 {
			break
		}
	}
	if runsErr == nil && len(runs) < total { // (a green from part of the runs can't be trusted)
		runsErr = fmt.Errorf("more than %d check runs", len(runs))
	}
	var combined struct {
		Total    int `json:"total_count"`
		Statuses []struct {
			Context   string `json:"context"`
			State     string `json:"state"`
			TargetURL string `json:"target_url"`
		} `json:"statuses"`
	}
	statusErr := httpJSON(ctx, "GET", fmt.Sprintf("%s/commits/%s/status?per_page=100", base, url.PathEscape(sha)), h, nil, &combined)
	out := PRChecks{State: "unknown", Runs: []PRCheck{}}
	if runsErr != nil && statusErr != nil {
		out.Note = "the connection can't read this repository's checks"
		return out
	}
	pending, failing := false, false
	var annotate []func()
	for _, r := range runs {
		c := PRCheck{Name: r.Name, URL: r.HTMLURL}
		if s, e := parseTime(r.StartedAt), parseTime(r.CompletedAt); !s.IsZero() && !e.IsZero() {
			c.Seconds = int(e.Sub(s).Seconds())
		}
		switch {
		case r.Status != "completed":
			c.Status, pending = "pending", true
		case r.Conclusion == "success":
			c.Status = "passing"
		case r.Conclusion == "skipped" || r.Conclusion == "neutral":
			c.Status = "skipped"
		default: // failure, timed_out, cancelled, action_required, stale, startup_failure…
			c.Status, failing = "failing", true
			if r.Output.Annotations > 0 {
				i, id := len(out.Runs), r.ID
				annotate = append(annotate, func() {
					var as []struct {
						Path    string `json:"path"`
						Line    int    `json:"start_line"`
						Level   string `json:"annotation_level"`
						Message string `json:"message"`
					}
					_ = httpJSON(ctx, "GET", fmt.Sprintf("%s/check-runs/%d/annotations?per_page=50", base, id), h, nil, &as)
					for _, a := range as {
						out.Runs[i].Annotations = append(out.Runs[i].Annotations, PRAnnotation{Path: a.Path, Line: a.Line, Level: a.Level, Message: a.Message})
					}
				})
			}
		}
		out.Runs = append(out.Runs, c)
	}
	inParallel(annotate, 4)
	for _, s := range combined.Statuses {
		c := PRCheck{Name: s.Context, URL: s.TargetURL}
		switch s.State {
		case "pending":
			c.Status, pending = "pending", true
		case "success":
			c.Status = "passing"
		default:
			c.Status, failing = "failing", true
		}
		out.Runs = append(out.Runs, c)
	}
	switch {
	case failing:
		out.State = "failing"
	case pending:
		out.State = "pending"
	case total+combined.Total == 0:
		out.State = "none"
	default:
		out.State = "passing"
	}
	if runsErr != nil && out.State != "failing" { // (a green from the statuses alone can't be trusted)
		out.State = "unknown"
		out.Note = "the connection can't read check runs (a fine-grained token needs Checks: read)"
	}
	if statusErr != nil && out.State == "none" { // (green runs still count: only "nothing ran" needs both reads)
		out.State = "unknown"
		out.Note = "the connection can't read commit statuses (it needs Commit statuses: read)"
	}
	return out
}

// githubThreads: the review threads, resolved or not (GraphQL: REST doesn't say). A note
// when they couldn't all be read (the threads gate then fails).
func githubThreads(ctx context.Context, base string, h map[string]string, owner, repo string, n int) ([]PRThread, int, string) {
	threads, unresolved := []PRThread{}, 0
	var after any
	for page := 0; page < 5; page++ {
		q := map[string]any{
			"query":     `query($o:String!,$r:String!,$n:Int!,$c:String){repository(owner:$o,name:$r){pullRequest(number:$n){reviewThreads(first:100,after:$c){pageInfo{hasNextPage endCursor} nodes{isResolved path line comments(first:20){nodes{author{login} body createdAt}}}}}}}`,
			"variables": map[string]any{"o": owner, "r": repo, "n": n, "c": after},
		}
		var res struct {
			Data struct {
				Repository struct {
					PullRequest struct {
						ReviewThreads struct {
							PageInfo struct {
								HasNextPage bool   `json:"hasNextPage"`
								EndCursor   string `json:"endCursor"`
							} `json:"pageInfo"`
							Nodes []struct {
								IsResolved bool   `json:"isResolved"`
								Path       string `json:"path"`
								Line       int    `json:"line"`
								Comments   struct {
									Nodes []struct {
										Author *struct {
											Login string `json:"login"`
										} `json:"author"`
										Body      string `json:"body"`
										CreatedAt string `json:"createdAt"`
									} `json:"nodes"`
								} `json:"comments"`
							} `json:"nodes"`
						} `json:"reviewThreads"`
					} `json:"pullRequest"`
				} `json:"repository"`
			} `json:"data"`
			Errors []struct {
				Message string `json:"message"`
			} `json:"errors"`
		}
		if err := httpJSON(ctx, "POST", githubGraphQL(base), h, q, &res); err != nil || len(res.Errors) > 0 {
			return threads, unresolved, "review threads couldn't be read"
		}
		rt := res.Data.Repository.PullRequest.ReviewThreads
		for _, t := range rt.Nodes {
			th := PRThread{Path: t.Path, Line: t.Line, Resolved: t.IsResolved, Comments: []PRComment{}}
			for _, c := range t.Comments.Nodes {
				who := "ghost"
				if c.Author != nil {
					who = c.Author.Login
				}
				th.Comments = append(th.Comments, PRComment{Author: who, Body: c.Body, At: c.CreatedAt})
			}
			if !t.IsResolved {
				unresolved++
			}
			threads = append(threads, th)
		}
		if !rt.PageInfo.HasNextPage {
			return threads, unresolved, ""
		}
		after = rt.PageInfo.EndCursor
	}
	return threads, unresolved, "more review threads than can be read here"
}

func parseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

// ---------- GitLab ----------

func gitlabPreview(ctx context.Context, baseURL, cloneURL, token string, iid int, cached func(string) *PullPreview, media func(string) string) (*PullPreview, error) {
	path, err := gitlabProjectPath(baseURL, cloneURL)
	if err != nil {
		return nil, err
	}
	proj := strings.TrimRight(baseURL, "/") + "/api/v4/projects/" + url.PathEscape(path)
	api := proj + fmt.Sprintf("/merge_requests/%d", iid)
	h := map[string]string{"PRIVATE-TOKEN": token}
	var mr struct {
		IID             int    `json:"iid"`
		WebURL          string `json:"web_url"`
		Title           string `json:"title"`
		State           string `json:"state"`
		Draft           bool   `json:"draft"`
		WIP             bool   `json:"work_in_progress"`
		DescriptionHTML string `json:"description_html"`
		UpdatedAt       string `json:"updated_at"`
		SHA             string `json:"sha"`
		HasConflicts    bool   `json:"has_conflicts"`
		MergeStatus     string `json:"detailed_merge_status"`
		ChangesCount    string `json:"changes_count"`
		Author          struct {
			Username string `json:"username"`
		} `json:"author"`
		HeadPipeline *gitlabPipeline `json:"head_pipeline"`
	}
	if err := httpJSON(ctx, "GET", api+"?render_html=true", h, nil, &mr); err != nil {
		return nil, err
	}
	key := mr.SHA + "@" + mr.UpdatedAt
	if c := cached(key); c != nil {
		return c, nil
	}
	out := &PullPreview{Number: iid, URL: mr.WebURL, Title: mr.Title, Draft: mr.Draft || mr.WIP, HeadSHA: mr.SHA,
		Author: mr.Author.Username, Updated: mr.UpdatedAt, updatedKey: key, Fetched: time.Now().UnixMilli(), conflicting: mr.HasConflicts}
	switch mr.State {
	case "merged":
		out.State = "merged"
	case "closed", "locked":
		out.State = "closed"
	default:
		out.State = "open"
	}
	out.hostBlock = gitlabBlock(mr.MergeStatus)
	webBase, _ := url.Parse(strings.TrimRight(baseURL, "/") + "/" + path + "/")
	out.Description = sanitizeHostHTML(mr.DescriptionHTML, webBase, media)

	var wg sync.WaitGroup
	run := func(f func()) { wg.Add(1); go func() { defer wg.Done(); f() }() }
	run(func() {
		cs, _, _ := hostPages[struct {
			ID         string `json:"id"`
			Title      string `json:"title"`
			AuthorName string `json:"author_name"`
			Created    string `json:"created_at"`
		}](ctx, api+"/commits", h, 3)
		out.Commits = []PRCommit{}
		for i := len(cs) - 1; i >= 0; i-- { // (newest first on GitLab; oldest first like GitHub's)
			out.Commits = append(out.Commits, PRCommit{SHA: cs[i].ID, Title: cs[i].Title, Author: cs[i].AuthorName, At: cs[i].Created, committed: parseTime(cs[i].Created)})
		}
	})
	run(func() {
		ds, more, err := hostPages[struct {
			OldPath   string `json:"old_path"`
			NewPath   string `json:"new_path"`
			NewFile   bool   `json:"new_file"`
			Renamed   bool   `json:"renamed_file"`
			Deleted   bool   `json:"deleted_file"`
			Collapsed bool   `json:"collapsed"`
			TooLarge  bool   `json:"too_large"`
			Diff      string `json:"diff"`
		}](ctx, api+"/diffs", h, prFilesMax/100)
		out.Files = []PRFile{}
		for _, d := range ds {
			f := PRFile{Path: d.NewPath, Status: "modified", patch: d.Diff, tooLarge: d.Diff == "" && (d.Collapsed || d.TooLarge)}
			switch {
			case d.NewFile:
				f.Status = "added"
			case d.Deleted:
				f.Status = "removed"
			case d.Renamed:
				f.Status, f.OldPath = "renamed", d.OldPath
			}
			for _, l := range strings.Split(d.Diff, "\n") {
				switch {
				case strings.HasPrefix(l, "+++"), strings.HasPrefix(l, "---"):
				case strings.HasPrefix(l, "+"):
					f.Additions++
				case strings.HasPrefix(l, "-"):
					f.Deletions++
				}
			}
			out.Additions += f.Additions
			out.Deletions += f.Deletions
			out.Files = append(out.Files, f)
		}
		out.ChangedFiles = len(out.Files)
		if n, err := strconv.Atoi(strings.TrimSuffix(mr.ChangesCount, "+")); err == nil && n > out.ChangedFiles { // (the diffs list stops at 300)
			out.ChangedFiles = n
		}
		out.FilesMore = more || strings.HasSuffix(mr.ChangesCount, "+")
		out.filesRead(err)
	})
	run(func() { out.Checks = gitlabChecks(ctx, proj, h, mr.HeadPipeline, mr.SHA) })
	run(func() {
		var ap struct {
			ApprovedBy []struct {
				User struct {
					Username string `json:"username"`
				} `json:"user"`
			} `json:"approved_by"`
		}
		_ = httpJSON(ctx, "GET", api+"/approvals", h, nil, &ap)
		out.Reviews = []PRReview{}
		for _, a := range ap.ApprovedBy {
			out.Reviews = append(out.Reviews, PRReview{Author: a.User.Username, State: "approved"})
		}
	})
	run(func() {
		ds, more, err := hostPages[struct {
			Notes []struct {
				Body       string `json:"body"`
				Created    string `json:"created_at"`
				System     bool   `json:"system"`
				Resolvable bool   `json:"resolvable"`
				Resolved   bool   `json:"resolved"`
				Author     struct {
					Username string `json:"username"`
				} `json:"author"`
				Position *struct {
					NewPath string `json:"new_path"`
					NewLine int    `json:"new_line"`
				} `json:"position"`
			} `json:"notes"`
		}](ctx, api+"/discussions", h, 5)
		out.Threads, out.Comments = []PRThread{}, []PRComment{}
		out.commentsRead(more, err)
		if err != nil || more {
			out.ThreadsNote = "discussions couldn't be read"
			return
		}
		for _, d := range ds {
			if len(d.Notes) == 0 || d.Notes[0].System {
				continue
			}
			if !d.Notes[0].Resolvable {
				for _, nt := range d.Notes {
					out.Comments = append(out.Comments, PRComment{Author: nt.Author.Username, Body: nt.Body, At: nt.Created})
				}
				continue
			}
			th := PRThread{Resolved: d.Notes[0].Resolved, Comments: []PRComment{}}
			if p := d.Notes[0].Position; p != nil {
				th.Path, th.Line = p.NewPath, p.NewLine
			}
			for _, nt := range d.Notes {
				th.Comments = append(th.Comments, PRComment{Author: nt.Author.Username, Body: nt.Body, At: nt.Created})
			}
			if !th.Resolved {
				out.Unresolved++
			}
			out.Threads = append(out.Threads, th)
		}
	})
	wg.Wait()
	if out.Checks.State == "none" && (mr.MergeStatus == "ci_must_pass" || mr.MergeStatus == "ci_still_running") {
		out.hostBlock = "the project requires a pipeline that passed"
	}
	return out, nil
}

// gitlabChecks: the head pipeline's jobs, with the end of each failed job's log.
type gitlabPipeline struct {
	ID     int64  `json:"id"`
	Status string `json:"status"`
	SHA    string `json:"sha"`
	Ref    string `json:"ref"`
}

var gitlabMergedResultRef = lazyRegexp(`^refs/merge-requests/\d+/(merge|train)$`)

func gitlabChecks(ctx context.Context, proj string, h map[string]string, pl *gitlabPipeline, head string) PRChecks {
	out := PRChecks{State: "none", Runs: []PRCheck{}}
	if pl == nil {
		return out
	}
	// a merged-results pipeline runs on a merge commit, not the head; any other one of
	// another commit is the last push's (this one's hasn't started)
	if pl.SHA != "" && pl.SHA != head && !gitlabMergedResultRef.MatchString(pl.Ref) {
		out.State, out.Note = "pending", "no pipeline has started on the head commit yet"
		return out
	}
	switch pl.Status {
	case "success":
		out.State = "passing"
	case "failed", "canceled":
		out.State = "failing"
	case "skipped":
		out.State = "none"
	case "manual":
		out.State, out.Note = "pending", "the pipeline waits for a manual job"
	default:
		out.State = "pending"
	}
	jobs, _, err := hostPages[struct {
		ID       int64   `json:"id"`
		Name     string  `json:"name"`
		Status   string  `json:"status"`
		Duration float64 `json:"duration"`
		WebURL   string  `json:"web_url"`
		Allow    bool    `json:"allow_failure"`
	}](ctx, fmt.Sprintf("%s/pipelines/%d/jobs", proj, pl.ID), h, 3)
	if err != nil {
		switch {
		case out.Note != "":
		case out.State == "pending":
			out.Note = "the pipeline is still running (its jobs are not available on this instance)"
		default:
			out.Note = "the pipeline's jobs are not available on this instance"
		}
		return out
	}
	var traces []func()
	for _, j := range jobs {
		c := PRCheck{Name: j.Name, URL: j.WebURL, Seconds: int(j.Duration)}
		switch j.Status {
		case "success":
			c.Status = "passing"
		case "failed":
			c.Status = "failing"
			if j.Allow {
				c.Status = "skipped"
				break
			}
			i, id := len(out.Runs), j.ID
			traces = append(traces, func() {
				if tail, err := httpText(ctx, fmt.Sprintf("%s/jobs/%d/trace", proj, id), h, 4<<20); err == nil {
					out.Runs[i].LogTail = lastLines(stripANSI(tail), prLogTailLines)
				}
			})
		case "skipped", "manual", "canceled":
			c.Status = "skipped"
		default:
			c.Status = "pending"
		}
		out.Runs = append(out.Runs, c)
	}
	inParallel(traces, 4)
	return out
}

// gitlabBlock: what GitLab's detailed_merge_status says blocks a merge that no other gate
// covers ("" when nothing does).
func gitlabBlock(s string) string {
	switch s {
	case "", "mergeable", "ci_must_pass", "ci_still_running", "discussions_not_resolved", "draft_status", "conflict", "not_open":
		return ""
	case "not_approved":
		return "it needs an approval"
	case "need_rebase":
		return "it needs a rebase onto its base"
	case "checking", "unchecked", "preparing", "approvals_syncing":
		return "GitLab is still working out whether it can merge"
	}
	return "GitLab says " + strings.ReplaceAll(s, "_", " ")
}

// hostPages reads a list a page of 100 at a time, at most max pages; more: there were more.
func hostPages[T any](ctx context.Context, u string, h map[string]string, max int) ([]T, bool, error) {
	sep := "?"
	if strings.Contains(u, "?") {
		sep = "&"
	}
	var all []T
	for page := 1; page <= max; page++ {
		var pg []T
		if err := httpJSON(ctx, "GET", fmt.Sprintf("%s%sper_page=100&page=%d", u, sep, page), h, nil, &pg); err != nil {
			return all, false, err
		}
		all = append(all, pg...)
		if len(pg) < 100 {
			return all, false, nil
		}
	}
	return all, true, nil
}

// inParallel runs fs, at most n at a time.
func inParallel(fs []func(), n int) {
	var wg sync.WaitGroup
	sem := make(chan struct{}, n)
	for _, f := range fs {
		wg.Add(1)
		sem <- struct{}{}
		go func() { defer func() { <-sem; wg.Done() }(); f() }()
	}
	wg.Wait()
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

var ansiEscape = lazyRegexp(`\x1b\[[0-9;?]*[A-Za-z]|\x1b\][^\x07]*\x07|section_(start|end):\d+:[A-Za-z0-9_.-]+\r?`)

func stripANSI(s string) string {
	return strings.ReplaceAll(ansiEscape.ReplaceAllString(s, ""), "\r", "")
}

// httpText reads a text body (a job's log), keeping its last max bytes.
func httpText(ctx context.Context, u string, headers map[string]string, max int64) (string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return "", err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := gitHostClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return "", &httpError{Status: resp.StatusCode, Msg: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	var keep []byte
	buf := make([]byte, 64<<10)
	for {
		k, err := resp.Body.Read(buf)
		keep = append(keep, buf[:k]...)
		if int64(len(keep)) > 2*max {
			keep = append(keep[:0], keep[int64(len(keep))-max:]...)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
	}
	if int64(len(keep)) > max {
		keep = keep[int64(len(keep))-max:]
	}
	return string(keep), nil
}
