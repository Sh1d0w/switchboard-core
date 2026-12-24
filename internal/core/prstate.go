package core

// set_pull_request_state: a request's state between draft, ready for review, closed and open.
// Back to draft only takes it out of reviewers' way, so any chat may. A started agent marks its
// own request ready for review once its work is verified (the user's rule: a draft from the
// first commit, ready when tested): Switchboard checks the run ledger and pushes the agent's
// latest commits first, so what goes to review is what was checked. Anything else (ready for
// another request, close, reopen) is the user's call, so it needs their say-so for this turn:
// their own message, or the pull request permission they gave with it (passed on to an agent
// by its coordinator).

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

var setPRStateDef = ToolDef{"set_pull_request_state", "Change a pull request's (GitHub) or merge request's (GitLab) state on one of your repositories: " +
	"\"ready\" (out of draft, ready for review), \"draft\" (back to draft), \"closed\" (close it without merging) or \"open\" (reopen it). " +
	"Back to draft is always allowed. A started agent marks its own request ready once its work is verified: Switchboard pushes your latest " +
	"commits, and refuses while your checks haven't passed since your last file change, a UI change wasn't shown, or a tester or reviewer the project sets hasn't passed it (a change to " +
	"documentation alone needs none of these). Anything else (ready for " +
	"another request, closed, open) is the user's call: it works only when the user asked for it in this turn (their own message, or the pull " +
	"request permission they gave with it, passed on to you); otherwise ask the user first — their Yes to an ask_user question with " +
	"pull_request {number, action: \"ready\"} lets you mark that one request ready, once.",
	obj(map[string]any{"repo": str(prNumberRepoDoc),
		"number": map[string]any{"type": "integer", "description": "Pull request / merge request number"},
		"state":  map[string]any{"type": "string", "enum": []string{"ready", "draft", "closed", "open"}}}, "number", "state")}

func init() { allTools = append(allTools, setPRStateDef) }

// prTurnAllowed: the user's say-so for this turn, for any request (their own message, or
// the pull request permission they gave with it, passed on to an agent by its coordinator).
func (e *Engine) prTurnAllowed(t *store.Thread) bool {
	g := e.automationGrant(t, e.st.Grant(t.ID))
	return g.PR || (g.User && t.Kind != "sub") // (an agent hears the user through its coordinator: the grant it passes on)
}

// prStateAllowed: back to draft always; the rest with the user's say-so for this turn, and
// ready for review also with their Yes to a question about this request.
func (e *Engine) prStateAllowed(t *store.Thread, repo string, num int, state string) error {
	if state == "draft" {
		return nil
	}
	if e.prTurnAllowed(t) {
		return nil
	}
	if state == "ready" && e.st.UseAskGrant(t.ID, repo, num, "ready") {
		return nil
	}
	what := map[string]string{"ready": "mark it ready for review", "closed": "close it", "open": "reopen it"}[state]
	err := fmt.Errorf("only the user can have you %s: ask them (ask_user, or your coordinator), and do it when they say so "+
		"(their message, or the pull request permission they give with it)", what)
	if state == "ready" {
		err = fmt.Errorf("%w.%s", err, askPRHint(repo, num, "ready"))
	}
	return err
}

// ownRequest: the request is a started agent's own open one in that repository.
func (e *Engine) ownRequest(t *store.Thread, repo string, num int) bool {
	if !e.prsOwnWork(t) {
		return false
	}
	pr := e.openPRFor(t, repo)
	return pr != nil && pr.Number == num
}

// readyGate: an agent's own request goes to review only when its work is committed, its checks
// ran after its last file change and passed (when it changed more than documentation), and a change to the user interface was shown. There's no way round
// it: unverified work stays a draft, and the report says why. (Not verifyGate: that one asks
// once per change, and a refused ready mustn't use up the report's question.)
func (e *Engine) readyGate(t *store.Thread, a map[string]any) error {
	const stay = " If you can't, leave it a draft and say why in your report."
	files, listed := a["changed_files"].([]any)
	if !listed { // (the runner lists them with every ready: without the list nothing was checked)
		return errors.New("Switchboard couldn't read your workspace's changes, so it can't check this work is verified: call it again with state \"ready\"")
	}
	if dirty, _ := a["uncommitted_files"].([]any); len(dirty) > 0 {
		var names []string
		for _, f := range dirty {
			if s, ok := f.(string); ok {
				names = append(names, s)
			}
		}
		return fmt.Errorf("not yet: uncommitted changes in %s. Commit them (or delete files that shouldn't be kept), run your checks, "+
			"then mark it ready.%s", fileList(names), stay)
	}
	code := false // (documentation alone has nothing to run: verifyGate's rule too)
	for _, f := range files {
		if s, ok := f.(string); ok && changesCode(s) {
			code = true
		}
	}
	led := e.ledgerOf(t)
	if unread, _ := a["branch_unread"].([]any); len(unread) > 0 && led.FirstChangeID > 0 {
		code = true // (the list may leave files out: go by its steps)
	}
	if code && led.FirstChangeID > 0 && led.ReviewID <= led.FirstChangeID {
		return errors.New("not yet: " + reviewAsk + ". Then mark it ready." + stay)
	}
	why := ""
	if code {
		why = led.unverified()
		if v, _ := e.readyBuildAsked.Load(t.ID); why == "" && led.builtOnly() && v != led.ChangeID { // (once a change: the names may miss a test run)
			e.readyBuildAsked.Store(t.ID, led.ChangeID)
			why = "build"
		}
	}
	switch why {
	case "":
	case "build":
		return fmt.Errorf("not yet: everything you ran after your last file change only builds or lints it (%s): %s Then mark it ready.%s",
			lastCmds(led.Runs), builtOnlyAsk, stay)
	case "nothing":
		return errors.New("not yet: you changed files after your last run of anything. Run your checks on this change (the build, " +
			"the tests, the app), look at the result, then mark it ready." + stay)
	default:
		return fmt.Errorf("not yet: your last run of %s after your last file change hasn't passed. Fix it and run it again "+
			"(a narrower check is fine), then mark it ready.%s", why, stay)
	}
	if ui, web, _ := e.showable(t, uiChanges(a)); len(ui) > 0 && !e.shownSince(t, max(led.Since, led.UIChangeID)).any() {
		return fmt.Errorf("not yet: your change touches the user interface (%s) and you haven't shown it as it is now. %s "+
			"Put the screenshots or video in the description too (upload_media, then update_pull_request), then mark it ready.%s", fileList(ui), showHow(web), stay)
	}
	_, err := e.stageGate(t, a, "mark it ready")
	return err
}

func (e *Engine) setPRState(ctx context.Context, t *store.Thread, a map[string]any) (string, error) {
	s := func(k string) string { v, _ := a[k].(string); return strings.TrimSpace(v) }
	num := intArg(a["number"])
	state := s("state")
	if num <= 0 {
		return "", fmt.Errorf("number is required")
	}
	switch state {
	case "ready", "draft", "closed", "open":
	default:
		return "", fmt.Errorf("state must be ready, draft, closed or open")
	}
	_, r, err := e.issueRepoFor(t, s("repo"))
	if err != nil {
		return "", err
	}
	// (the repository is resolved first: a permission for one request is tied to its own)
	if state == "ready" && e.ownRequest(t, r.Name, num) {
		if err := e.readyGate(t, a); err != nil {
			return "", err
		}
		if _, err := e.Push(ctx, t, r.Name, ""); err != nil {
			return "", fmt.Errorf("couldn't push your latest commits to the request, so it stays a draft: %w", err)
		}
	} else if err := e.prStateAllowed(t, r.Name, num, state); err != nil {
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
		return githubSetPRState(ctx, fmt.Sprintf("%s/repos/%s/%s", githubAPI, owner, repo), ghHeaders(token, "token"), num, state)
	case "gitlab":
		p, err := gitlabProjectPath(c.BaseURL, r.URL)
		if err != nil {
			return "", err
		}
		base := strings.TrimRight(c.BaseURL, "/") + "/api/v4/projects/" + url.PathEscape(p)
		return gitlabSetMRState(ctx, base, map[string]string{"PRIVATE-TOKEN": token}, num, state)
	}
	return "", fmt.Errorf("unsupported connection %q", c.Kind)
}

func intArg(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case string:
		var n int
		_, _ = fmt.Sscan(strings.TrimSpace(x), &n)
		return n
	}
	return 0
}

// githubSetPRState: draft and ready only through GraphQL (REST can't change it); close and
// reopen through REST.
func githubSetPRState(ctx context.Context, base string, h map[string]string, num int, state string) (string, error) {
	var pr struct {
		NodeID  string `json:"node_id"`
		State   string `json:"state"`
		Draft   bool   `json:"draft"`
		Merged  bool   `json:"merged"`
		HTMLURL string `json:"html_url"`
	}
	if err := httpJSON(ctx, "GET", fmt.Sprintf("%s/pulls/%d", base, num), h, nil, &pr); err != nil {
		return "", err
	}
	if pr.Merged {
		return "", fmt.Errorf("PR #%d is merged: its state can't change", num)
	}
	switch state {
	case "closed", "open":
		if pr.State == state {
			return fmt.Sprintf("PR #%d is %s already: %s", num, state, pr.HTMLURL), nil
		}
		if err := httpJSON(ctx, "PATCH", fmt.Sprintf("%s/pulls/%d", base, num), h, map[string]any{"state": state}, nil); err != nil {
			return "", err
		}
		return fmt.Sprintf("PR #%d is now %s: %s", num, map[string]string{"closed": "closed", "open": "open again"}[state], pr.HTMLURL), nil
	}
	if pr.State != "open" {
		return "", fmt.Errorf("PR #%d is closed: reopen it first", num)
	}
	if pr.Draft == (state == "draft") {
		return fmt.Sprintf("PR #%d is %s already: %s", num, map[bool]string{true: "a draft", false: "ready for review"}[pr.Draft], pr.HTMLURL), nil
	}
	mutation := "markPullRequestReadyForReview"
	if state == "draft" {
		mutation = "convertPullRequestToDraft"
	}
	var out struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	q := map[string]any{"query": "mutation($id: ID!) { " + mutation + "(input: {pullRequestId: $id}) { pullRequest { isDraft } } }",
		"variables": map[string]any{"id": pr.NodeID}}
	if err := httpJSON(ctx, "POST", githubGraphQL(base), h, q, &out); err != nil {
		return "", err
	}
	if len(out.Errors) > 0 {
		return "", fmt.Errorf("GitHub refused: %s", out.Errors[0].Message)
	}
	if state == "draft" {
		return fmt.Sprintf("PR #%d is a draft again: %s", num, pr.HTMLURL), nil
	}
	return fmt.Sprintf("PR #%d is ready for review: %s", num, pr.HTMLURL), nil
}

// githubGraphQL is the GraphQL endpoint of the API a repository's REST base is on.
func githubGraphQL(repoBase string) string {
	if i := strings.Index(repoBase, "/repos/"); i >= 0 {
		return repoBase[:i] + "/graphql"
	}
	return githubAPI + "/graphql"
}

// A GitLab merge request is a draft by its title's prefix.
var gitlabDraftPrefix = lazyRegexp(`(?i)^\s*(\[draft\]|\(draft\)|draft:|draft\s+-|wip:|\[wip\])\s*`)

func gitlabSetMRState(ctx context.Context, base string, h map[string]string, num int, state string) (string, error) {
	var mr struct {
		Title  string `json:"title"`
		State  string `json:"state"` // opened, closed, merged, locked
		Draft  bool   `json:"draft"`
		WIP    bool   `json:"work_in_progress"`
		WebURL string `json:"web_url"`
	}
	u := fmt.Sprintf("%s/merge_requests/%d", base, num)
	if err := httpJSON(ctx, "GET", u, h, nil, &mr); err != nil {
		return "", err
	}
	if mr.State == "merged" {
		return "", fmt.Errorf("MR !%d is merged: its state can't change", num)
	}
	in := map[string]any{}
	switch state {
	case "closed":
		if mr.State == "closed" {
			return fmt.Sprintf("MR !%d is closed already: %s", num, mr.WebURL), nil
		}
		in["state_event"] = "close"
	case "open":
		if mr.State == "opened" {
			return fmt.Sprintf("MR !%d is open already: %s", num, mr.WebURL), nil
		}
		in["state_event"] = "reopen"
	default:
		if mr.State != "opened" {
			return "", fmt.Errorf("MR !%d is closed: reopen it first", num)
		}
		draft := mr.Draft || mr.WIP || gitlabDraftPrefix.MatchString(mr.Title)
		if draft == (state == "draft") {
			return fmt.Sprintf("MR !%d is %s already: %s", num, map[bool]string{true: "a draft", false: "ready"}[draft], mr.WebURL), nil
		}
		title := gitlabDraftPrefix.ReplaceAllString(mr.Title, "")
		if state == "draft" {
			title = "Draft: " + title
		}
		in["title"] = title
	}
	if err := httpJSON(ctx, "PUT", u, h, in, nil); err != nil {
		return "", err
	}
	return fmt.Sprintf("MR !%d is now %s: %s", num, map[string]string{"ready": "ready", "draft": "a draft", "closed": "closed", "open": "open again"}[state], mr.WebURL), nil
}
