package core

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// The preview's reads from GitHub and GitLab (prpreview.go): the request first (its head and
// update time key the cache), then the rest at once.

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
	if c := cached(key); c != nil && pr.MergeableState != "unknown" {
		return c, nil
	}
	out := &PullPreview{Number: n, URL: pr.HTMLURL, Title: pr.Title, State: pr.State, Draft: pr.Draft, HeadSHA: pr.Head.SHA,
		Author: pr.User.Login, Updated: pr.UpdatedAt, Additions: pr.Additions, Deletions: pr.Deletions, ChangedFiles: pr.ChangedFiles,
		updatedKey: key, Fetched: time.Now().UnixMilli()}
	if pr.Merged {
		out.State = "merged"
	}
	out.conflicting = pr.MergeableState == "dirty" || (pr.Mergeable != nil && !*pr.Mergeable && pr.MergeableState != "unknown")
	out.Description = sanitizeHostHTML(pr.BodyHTML, nil, media)

	var wg sync.WaitGroup
	run := func(f func()) { wg.Add(1); go func() { defer wg.Done(); f() }() }
	run(func() {
		var cs []struct {
			SHA    string `json:"sha"`
			Commit struct {
				Message string `json:"message"`
				Author  struct {
					Name string `json:"name"`
					Date string `json:"date"`
				} `json:"author"`
			} `json:"commit"`
			Author *struct {
				Login string `json:"login"`
			} `json:"author"`
		}
		_ = httpJSON(ctx, "GET", fmt.Sprintf("%s/pulls/%d/commits?per_page=100", base, n), h, nil, &cs)
		out.Commits = []PRCommit{}
		for _, c := range cs {
			who := c.Commit.Author.Name
			if c.Author != nil && c.Author.Login != "" {
				who = c.Author.Login
			}
			title, _, _ := strings.Cut(c.Commit.Message, "\n")
			out.Commits = append(out.Commits, PRCommit{SHA: c.SHA, Title: title, Author: who, At: c.Commit.Author.Date})
		}
	})
	run(func() {
		out.Files = []PRFile{}
		for page := 1; page <= prFilesMax/100; page++ {
			var fs []struct {
				Filename  string `json:"filename"`
				Status    string `json:"status"`
				Additions int    `json:"additions"`
				Deletions int    `json:"deletions"`
			}
			if httpJSON(ctx, "GET", fmt.Sprintf("%s/pulls/%d/files?per_page=100&page=%d", base, n, page), h, nil, &fs) != nil {
				break
			}
			for _, f := range fs {
				out.Files = append(out.Files, PRFile{Path: f.Filename, Status: f.Status, Additions: f.Additions, Deletions: f.Deletions})
			}
			if len(fs) < 100 {
				break
			}
		}
		out.FilesMore = pr.ChangedFiles > len(out.Files)
	})
	run(func() { out.Checks = githubChecks(ctx, base, h, pr.Head.SHA) })
	run(func() {
		var rs []struct {
			State     string `json:"state"`
			Body      string `json:"body"`
			Submitted string `json:"submitted_at"`
			User      struct {
				Login string `json:"login"`
			} `json:"user"`
		}
		_ = httpJSON(ctx, "GET", fmt.Sprintf("%s/pulls/%d/reviews?per_page=100", base, n), h, nil, &rs)
		out.Reviews = []PRReview{}
		for _, r := range rs {
			if r.State == "PENDING" {
				continue
			}
			out.Reviews = append(out.Reviews, PRReview{Author: r.User.Login, State: strings.ToLower(r.State), At: r.Submitted, Body: r.Body})
		}
	})
	run(func() { out.Threads, out.Unresolved, out.ThreadsNote = githubThreads(ctx, base, h, owner, repo, n) })
	wg.Wait()
	return out, nil
}

// githubChecks: the head's check runs and commit statuses, the failing runs with their
// annotations (the logs need actions: read, which the connection doesn't ask for).
func githubChecks(ctx context.Context, base string, h map[string]string, sha string) PRChecks {
	var runs struct {
		Total int `json:"total_count"`
		Runs  []struct {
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
		} `json:"check_runs"`
	}
	var combined struct {
		Total    int `json:"total_count"`
		Statuses []struct {
			Context   string `json:"context"`
			State     string `json:"state"`
			TargetURL string `json:"target_url"`
		} `json:"statuses"`
	}
	runsErr := httpJSON(ctx, "GET", fmt.Sprintf("%s/commits/%s/check-runs?per_page=100", base, url.PathEscape(sha)), h, nil, &runs)
	statusErr := httpJSON(ctx, "GET", fmt.Sprintf("%s/commits/%s/status", base, url.PathEscape(sha)), h, nil, &combined)
	out := PRChecks{State: "unknown", Runs: []PRCheck{}}
	if runsErr != nil && statusErr != nil {
		out.Note = "the connection can't read this repository's checks"
		return out
	}
	pending, failing := false, false
	for _, r := range runs.Runs {
		c := PRCheck{Name: r.Name, URL: r.HTMLURL}
		if s, e := parseTime(r.StartedAt), parseTime(r.CompletedAt); !s.IsZero() && !e.IsZero() {
			c.Seconds = int(e.Sub(s).Seconds())
		}
		switch {
		case r.Status != "completed":
			c.Status, pending = "pending", true
		case r.Conclusion == "failure" || r.Conclusion == "timed_out" || r.Conclusion == "cancelled" || r.Conclusion == "action_required":
			c.Status, failing = "failing", true
			if r.Output.Annotations > 0 {
				var as []struct {
					Path    string `json:"path"`
					Line    int    `json:"start_line"`
					Level   string `json:"annotation_level"`
					Message string `json:"message"`
				}
				_ = httpJSON(ctx, "GET", fmt.Sprintf("%s/check-runs/%d/annotations?per_page=50", base, r.ID), h, nil, &as)
				for _, a := range as {
					c.Annotations = append(c.Annotations, PRAnnotation{Path: a.Path, Line: a.Line, Level: a.Level, Message: a.Message})
				}
			}
		case r.Conclusion == "skipped" || r.Conclusion == "neutral":
			c.Status = "skipped"
		default:
			c.Status = "passing"
		}
		out.Runs = append(out.Runs, c)
	}
	for _, s := range combined.Statuses {
		c := PRCheck{Name: s.Context, URL: s.TargetURL}
		switch s.State {
		case "pending":
			c.Status, pending = "pending", true
		case "failure", "error":
			c.Status, failing = "failing", true
		default:
			c.Status = "passing"
		}
		out.Runs = append(out.Runs, c)
	}
	switch {
	case failing:
		out.State = "failing"
	case pending:
		out.State = "pending"
	case runs.Total+combined.Total == 0:
		out.State = "none"
	default:
		out.State = "passing"
	}
	if runsErr != nil && out.State != "failing" { // (a green from the statuses alone can't be trusted)
		out.State = "unknown"
		out.Note = "the connection can't read check runs (a fine-grained token needs Checks: read)"
	}
	return out
}

// githubThreads: the review threads, resolved or not (GraphQL: REST doesn't say).
func githubThreads(ctx context.Context, base string, h map[string]string, owner, repo string, n int) ([]PRThread, int, string) {
	q := map[string]any{
		"query":     `query($o:String!,$r:String!,$n:Int!){repository(owner:$o,name:$r){pullRequest(number:$n){reviewThreads(first:100){nodes{isResolved path line comments(first:20){nodes{author{login} body createdAt}}}}}}}`,
		"variables": map[string]any{"o": owner, "r": repo, "n": n},
	}
	var res struct {
		Data struct {
			Repository struct {
				PullRequest struct {
					ReviewThreads struct {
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
	threads := []PRThread{}
	if err := httpJSON(ctx, "POST", githubGraphQL(base), h, q, &res); err != nil || len(res.Errors) > 0 {
		return threads, 0, "review threads couldn't be read"
	}
	unresolved := 0
	for _, t := range res.Data.Repository.PullRequest.ReviewThreads.Nodes {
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
	return threads, unresolved, ""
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
		ChangesCount    string `json:"changes_count"`
		Author          struct {
			Username string `json:"username"`
		} `json:"author"`
		HeadPipeline *struct {
			ID     int64  `json:"id"`
			Status string `json:"status"`
		} `json:"head_pipeline"`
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
	webBase, _ := url.Parse(strings.TrimRight(baseURL, "/") + "/" + path + "/")
	out.Description = sanitizeHostHTML(mr.DescriptionHTML, webBase, media)

	var wg sync.WaitGroup
	run := func(f func()) { wg.Add(1); go func() { defer wg.Done(); f() }() }
	run(func() {
		var cs []struct {
			ID         string `json:"id"`
			Title      string `json:"title"`
			AuthorName string `json:"author_name"`
			Created    string `json:"created_at"`
		}
		_ = httpJSON(ctx, "GET", api+"/commits?per_page=100", h, nil, &cs)
		out.Commits = []PRCommit{}
		for i := len(cs) - 1; i >= 0; i-- { // (newest first on GitLab; oldest first like GitHub's)
			out.Commits = append(out.Commits, PRCommit{SHA: cs[i].ID, Title: cs[i].Title, Author: cs[i].AuthorName, At: cs[i].Created})
		}
	})
	run(func() {
		var ds []struct {
			NewPath     string `json:"new_path"`
			NewFile     bool   `json:"new_file"`
			Renamed     bool   `json:"renamed_file"`
			Deleted     bool   `json:"deleted_file"`
			Diff        string `json:"diff"`
			TooLarge    bool   `json:"too_large"`
			Collapsed   bool   `json:"collapsed"`
			GeneratedFi bool   `json:"generated_file"`
		}
		_ = httpJSON(ctx, "GET", api+fmt.Sprintf("/diffs?per_page=%d", prFilesMax), h, nil, &ds)
		out.Files = []PRFile{}
		for _, d := range ds {
			f := PRFile{Path: d.NewPath, Status: "modified"}
			switch {
			case d.NewFile:
				f.Status = "added"
			case d.Deleted:
				f.Status = "removed"
			case d.Renamed:
				f.Status = "renamed"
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
		out.FilesMore = strings.HasSuffix(mr.ChangesCount, "+")
	})
	run(func() { out.Checks = gitlabChecks(ctx, proj, h, mr.HeadPipeline) })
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
		var ds []struct {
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
		}
		out.Threads = []PRThread{}
		if err := httpJSON(ctx, "GET", api+"/discussions?per_page=100", h, nil, &ds); err != nil {
			out.ThreadsNote = "discussions couldn't be read"
			return
		}
		for _, d := range ds {
			if len(d.Notes) == 0 || d.Notes[0].System || !d.Notes[0].Resolvable {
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
	return out, nil
}

// gitlabChecks: the head pipeline's jobs, with the end of each failed job's log.
func gitlabChecks(ctx context.Context, proj string, h map[string]string, pl *struct {
	ID     int64  `json:"id"`
	Status string `json:"status"`
}) PRChecks {
	out := PRChecks{State: "none", Runs: []PRCheck{}}
	if pl == nil {
		return out
	}
	switch pl.Status {
	case "success":
		out.State = "passing"
	case "failed", "canceled":
		out.State = "failing"
	case "skipped", "manual":
		out.State = "none"
	default:
		out.State = "pending"
	}
	var jobs []struct {
		ID       int64   `json:"id"`
		Name     string  `json:"name"`
		Status   string  `json:"status"`
		Duration float64 `json:"duration"`
		WebURL   string  `json:"web_url"`
		Allow    bool    `json:"allow_failure"`
	}
	if err := httpJSON(ctx, "GET", fmt.Sprintf("%s/pipelines/%d/jobs?per_page=100", proj, pl.ID), h, nil, &jobs); err != nil {
		out.Note = "the pipeline's jobs are not available on this instance"
		return out
	}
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
			if tail, err := httpText(ctx, fmt.Sprintf("%s/jobs/%d/trace", proj, j.ID), h, 4<<20); err == nil {
				c.LogTail = lastLines(stripANSI(tail), prLogTailLines)
			}
		case "skipped", "manual", "canceled":
			c.Status = "skipped"
		default:
			c.Status = "pending"
		}
		out.Runs = append(out.Runs, c)
	}
	return out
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
	if resp.ContentLength > max {
		_, _ = io.CopyN(io.Discard, resp.Body, resp.ContentLength-max)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, max))
	return string(b), err
}
