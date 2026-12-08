package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Code review on a chat's diff: the user comments on lines in the Changes panel, collects
// comments into a review (or sends one at once), and the review reaches the chat's agent as
// one message in the user's own words. The agent answers each comment with review_reply;
// the user can resolve, reopen and reply in a comment's thread. Comments follow their code
// when the branch moves, or become outdated when it's gone.

const (
	maxReviewBody     = 16 << 10 // a comment, reply or a review's overall message
	maxReviewComments = 50       // per review, and drafts per chat
	maxReviewPath     = 512
	maxReviewSnippet  = 8 << 10
	maxReviewSpan     = 500 // lines one comment covers
	maxReviewLine     = 10_000_000
	maxAgentReplies   = 20 // the agent's replies on one comment
	maxUserReplies    = 50
)

// ReviewInput is a new comment, as the app sends it.
type ReviewInput struct {
	Repo      string `json:"repo"`
	Path      string `json:"path"`
	Side      string `json:"side"` // new | old
	LineStart int    `json:"line_start"`
	LineEnd   int    `json:"line_end"`
	Commit    string `json:"commit"`
	Snippet   string `json:"snippet"`
	Body      string `json:"body"`
}

// checkReviewText bounds a body the user wrote.
func checkReviewText(what, s string, required bool) error {
	if required && strings.TrimSpace(s) == "" {
		return fmt.Errorf("the %s is empty", what)
	}
	if len(s) > maxReviewBody {
		return fmt.Errorf("the %s is too long (max %d KB)", what, maxReviewBody>>10)
	}
	if !utf8.ValidString(s) {
		return fmt.Errorf("the %s isn't valid text", what)
	}
	return nil
}

func (e *Engine) checkReviewInput(p *store.Project, in ReviewInput) error {
	known := false
	for _, r := range ProjectRepos(p) {
		known = known || r.Name == in.Repo
	}
	if !known {
		return fmt.Errorf("no repository %q in this project", in.Repo)
	}
	if in.Path == "" || len(in.Path) > maxReviewPath || !utf8.ValidString(in.Path) || strings.ContainsFunc(in.Path, isControl) ||
		strings.HasPrefix(in.Path, "/") {
		return fmt.Errorf("invalid file path (at most %d characters)", maxReviewPath)
	}
	if in.Side != "new" && in.Side != "old" {
		return fmt.Errorf("side is new or old")
	}
	if in.LineStart < 1 || in.LineEnd < in.LineStart || in.LineEnd > maxReviewLine {
		return fmt.Errorf("invalid line range %d-%d", in.LineStart, in.LineEnd)
	}
	if in.LineEnd-in.LineStart >= maxReviewSpan {
		return fmt.Errorf("a comment covers at most %d lines", maxReviewSpan)
	}
	if !shaRe.MatchString(in.Commit) {
		return fmt.Errorf("invalid commit")
	}
	if len(in.Snippet) > maxReviewSnippet || !utf8.ValidString(in.Snippet) {
		return fmt.Errorf("the code excerpt is too long (max %d KB)", maxReviewSnippet>>10)
	}
	// (the code is what follows the comment when the branch moves; only one blank line has none)
	if in.Snippet == "" && in.LineEnd != in.LineStart {
		return fmt.Errorf("the code the comment is on is missing")
	}
	return checkReviewText("comment", in.Body, true)
}

func isControl(r rune) bool { return r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) }

func (in ReviewInput) comment(threadID, state string) *store.ReviewComment {
	return &store.ReviewComment{ThreadID: threadID, Repo: in.Repo, Path: in.Path, Side: in.Side, LineStart: in.LineStart,
		LineEnd: in.LineEnd, Commit: in.Commit, Snippet: in.Snippet, Body: in.Body, State: state}
}

// reviewThread is the chat, its project, and a check that it can be reviewed: it has a
// branch of its own (a coordinator without a checkout has nothing to review).
func (e *Engine) reviewThread(threadID string) (*store.Thread, *store.Project, error) {
	t, err := e.st.Thread(threadID)
	if err != nil {
		return nil, nil, err
	}
	if t.Branch == "" || leanChat(t) {
		return nil, nil, fmt.Errorf("this chat has no branch to review")
	}
	p, err := e.st.Project(t.ProjectID)
	if err != nil {
		return nil, nil, err
	}
	return t, p, nil
}

func (e *Engine) reviewChanged(threadID string, what map[string]string) {
	if t, err := e.st.Thread(threadID); err == nil {
		e.Emit(t.ProjectID, t.ID, "review_changed", what, true)
	}
}

// ReviewComments lists a chat's review comments (drafts too), each with its replies.
func (e *Engine) ReviewComments(threadID string) ([]store.ReviewComment, error) {
	if _, err := e.st.Thread(threadID); err != nil {
		return nil, err
	}
	cs, err := e.st.ReviewComments(threadID)
	if cs == nil {
		cs = []store.ReviewComment{}
	}
	return cs, err
}

// AddReviewDraft saves a comment for the review being written.
func (e *Engine) AddReviewDraft(threadID string, in ReviewInput) (*store.ReviewComment, error) {
	t, p, err := e.reviewThread(threadID)
	if err != nil {
		return nil, err
	}
	if err := e.checkReviewInput(p, in); err != nil {
		return nil, err
	}
	if n, err := e.st.CountReviewDrafts(t.ID); err != nil {
		return nil, err
	} else if n >= maxReviewComments {
		return nil, fmt.Errorf("a review has at most %d comments: send this one first", maxReviewComments)
	}
	c := in.comment(t.ID, store.ReviewDraft)
	if err := e.st.PutReviewComments([]*store.ReviewComment{c}); err != nil {
		return nil, err
	}
	e.reviewChanged(t.ID, map[string]string{"comment": c.ID})
	return c, nil
}

// reviewComment is one of the chat's comments (a comment id from another chat is unknown).
func (e *Engine) reviewComment(threadID, id string) (*store.ReviewComment, error) {
	c, err := e.st.ReviewComment(id)
	if err != nil {
		return nil, err
	}
	if c.ThreadID != threadID {
		return nil, store.ErrNotFound
	}
	return c, nil
}

// EditReviewDraft changes an unsent comment's text.
func (e *Engine) EditReviewDraft(threadID, id, body string) error {
	if _, err := e.reviewComment(threadID, id); err != nil {
		return err
	}
	if err := checkReviewText("comment", body, true); err != nil {
		return err
	}
	if err := e.st.SetReviewDraftBody(id, body); err != nil {
		return err
	}
	e.reviewChanged(threadID, map[string]string{"comment": id})
	return nil
}

// DeleteReviewDraft deletes an unsent comment; DiscardReview all of them.
func (e *Engine) DeleteReviewDraft(threadID, id string) error {
	c, err := e.reviewComment(threadID, id)
	if err != nil {
		return err
	}
	if c.State != store.ReviewDraft {
		return fmt.Errorf("only a comment not sent yet can be deleted")
	}
	if err := e.st.DeleteReviewDraft(id); err != nil {
		return err
	}
	e.reviewChanged(threadID, map[string]string{"comment": id, "deleted": "1"})
	return nil
}

func (e *Engine) DiscardReview(threadID string) (int, error) {
	if _, err := e.st.Thread(threadID); err != nil {
		return 0, err
	}
	n, err := e.st.DeleteReviewDrafts(threadID)
	if err == nil && n > 0 {
		e.reviewChanged(threadID, map[string]string{"discarded": strconv.Itoa(n)})
	}
	return n, err
}

// SetReviewState resolves or reopens a sent comment (the agent isn't told).
func (e *Engine) SetReviewState(threadID, id, state string) error {
	if state != store.ReviewResolved && state != store.ReviewOpen {
		return fmt.Errorf("state is resolved or open")
	}
	c, err := e.reviewComment(threadID, id)
	if err != nil {
		return err
	}
	if c.State == store.ReviewDraft {
		return fmt.Errorf("that comment hasn't been sent yet")
	}
	if err := e.st.SetReviewState(id, state); err != nil {
		return err
	}
	e.reviewChanged(threadID, map[string]string{"comment": id, "state": state})
	return nil
}

// SendReview sends the chat's agent a review: the comments given (sent at once) and, with
// drafts, every comment saved for the review. It is one message in the user's own words,
// with the permission the user gave it.
func (e *Engine) SendReview(threadID, body string, grant store.Grant, inline []ReviewInput, drafts bool) (string, []store.ReviewComment, error) {
	t, p, err := e.reviewThread(threadID)
	if err != nil {
		return "", nil, err
	}
	if err := checkReviewText("review message", body, false); err != nil {
		return "", nil, err
	}
	for _, in := range inline {
		if err := e.checkReviewInput(p, in); err != nil {
			return "", nil, err
		}
	}
	n := len(inline)
	if drafts {
		d, err := e.st.CountReviewDrafts(t.ID)
		if err != nil {
			return "", nil, err
		}
		n += d
	}
	if n == 0 {
		return "", nil, fmt.Errorf("a review needs at least one comment")
	}
	if n > maxReviewComments {
		return "", nil, fmt.Errorf("a review has at most %d comments", maxReviewComments)
	}
	reviewID := store.NewID("rv_")
	var sent []string
	if drafts {
		if sent, err = e.st.SendReviewDrafts(t.ID, reviewID); err != nil {
			return "", nil, err
		}
	}
	news := make([]*store.ReviewComment, len(inline))
	for i, in := range inline {
		news[i] = in.comment(t.ID, store.ReviewOpen)
		news[i].ReviewID = reviewID
	}
	if err := e.st.PutReviewComments(news); err != nil {
		_ = e.st.UnsendReview(t.ID, reviewID, sent)
		return "", nil, err
	}
	all, err := e.st.ReviewComments(t.ID)
	if err != nil {
		return "", nil, err
	}
	var cs []store.ReviewComment
	for _, c := range all {
		if c.ReviewID == reviewID {
			cs = append(cs, c)
		}
	}
	if len(cs) == 0 { // the drafts went meanwhile (discarded elsewhere)
		_ = e.st.UnsendReview(t.ID, reviewID, sent)
		return "", nil, fmt.Errorf("a review needs at least one comment")
	}
	card := make([]map[string]any, len(cs))
	for i, c := range cs {
		card[i] = map[string]any{"id": c.ID, "repo": c.Repo, "path": c.Path, "side": c.Side, "line_start": c.LineStart,
			"line_end": c.LineEnd, "body": c.Body, "snippet": excerpt(c.Snippet, 4)}
	}
	payload := map[string]any{"text": body, "grant": grant, "review": map[string]any{"id": reviewID, "comments": card}}
	if err := e.deliverUser(t, formatReview(t, body, cs), grant, payload); err != nil {
		_ = e.st.UnsendReview(t.ID, reviewID, sent)
		return "", nil, err
	}
	e.relaySummary(t, reviewSummary(e.agentLabel(t.ID), len(cs), reviewFiles(cs)))
	return reviewID, cs, nil
}

// ReplyToReviewComment adds the user's reply to a comment's thread and sends it to the
// agent, which answers on the comment again.
func (e *Engine) ReplyToReviewComment(threadID, id, body string, grant store.Grant) (*store.ReviewReply, error) {
	t, _, err := e.reviewThread(threadID)
	if err != nil {
		return nil, err
	}
	c, err := e.reviewComment(t.ID, id)
	if err != nil {
		return nil, err
	}
	if err := checkReviewText("reply", body, true); err != nil {
		return nil, err
	}
	r := &store.ReviewReply{CommentID: c.ID, Author: "user", Body: body}
	if err := e.st.AddReviewReply(r, store.ReviewOpen, maxUserReplies); err != nil {
		return nil, err
	}
	payload := map[string]any{"text": body, "grant": grant, "reply_to": map[string]any{"comment": c.ID, "repo": c.Repo, "path": c.Path,
		"side": c.Side, "line_start": c.LineStart, "line_end": c.LineEnd}}
	if err := e.deliverUser(t, formatReviewReply(c, body), grant, payload); err != nil {
		return nil, err
	}
	e.relaySummary(t, fmt.Sprintf("[Switchboard] The user replied on a review comment in the chat of your agent %s (on %s). That agent has the reply and is handling it; nothing to do unless it affects other work.",
		e.agentLabel(t.ID), cleanPath(c.Path)))
	return r, nil
}

// deliverUser sends the user's words to a chat the way PostUserMessage does: shown in the
// transcript (payload), queued as the user's own mail with their permission, and the chat
// woken. text is what the agent reads.
func (e *Engine) deliverUser(t *store.Thread, text string, grant store.Grant, payload map[string]any) error {
	if err := e.putUserMail(t, payload, &store.Mail{ThreadID: t.ID, FromThread: "user", Kind: "user", Body: text, Grant: grant}); err != nil {
		return err
	}
	e.wakeForUser(t)
	return nil
}

// relaySummary tells the project's coordinator, in one line with its next turn, what the user
// did in a helper's chat (for things whose detail is the helper's: a review).
func (e *Engine) relaySummary(t *store.Thread, summary string) {
	e.relayMail(t, store.NoteMail, summary)
}

func reviewSummary(helper string, n int, files []string) string {
	what, them := "1 review comment", "it"
	if n != 1 {
		what, them = fmt.Sprintf("%d review comments", n), "them"
	}
	return fmt.Sprintf("[Switchboard] The user sent %s to your agent %s on %s. That agent has %s and is addressing %s; nothing to do unless it affects other work.",
		what, helper, strings.Join(files, ", "), them, them)
}

// reviewFiles names the files a review is on (a few; then how many more).
func reviewFiles(cs []store.ReviewComment) []string {
	var files []string
	for _, c := range cs {
		if p := cleanPath(c.Path); !slices.Contains(files, p) {
			files = append(files, p)
		}
	}
	if len(files) > 5 {
		files = append(files[:5], fmt.Sprintf("%d more files", len(files)-5))
	}
	return files
}

// cleanPath is a path as it is quoted to agents: one line, no backticks, bounded.
func cleanPath(p string) string {
	p = strings.Map(func(r rune) rune {
		if isControl(r) || r == '`' {
			return '_'
		}
		return r
	}, p)
	if len(p) > 200 {
		p = "…" + strings.ToValidUTF8(p[len(p)-200:], "")
	}
	return "`" + p + "`"
}

func lineRef(c *store.ReviewComment) string {
	ref := fmt.Sprintf("line %d", c.LineStart)
	if c.LineEnd > c.LineStart {
		ref = fmt.Sprintf("lines %d-%d", c.LineStart, c.LineEnd)
	}
	if c.Side == "old" {
		ref += " of the base (removed by your changes)"
	}
	return ref
}

// excerpt is the first lines of a snippet, each cut short, without control characters.
func excerpt(snippet string, maxLines int) string {
	lines := strings.Split(strings.TrimRight(snippet, "\n"), "\n")
	more := len(lines) - maxLines
	if more > 0 {
		lines = lines[:maxLines]
	}
	for i, l := range lines {
		l = strings.Map(func(r rune) rune {
			if isControl(r) && r != '\t' {
				return -1
			}
			return r
		}, l)
		if utf8.RuneCountInString(l) > 160 {
			l = string([]rune(l)[:160]) + "…"
		}
		lines[i] = l
	}
	if more > 0 {
		lines = append(lines, fmt.Sprintf("… (%d more lines)", more))
	}
	return strings.Join(lines, "\n")
}

var backticksRe = regexp.MustCompile("`+")

// fence quotes code in a Markdown block no backticks inside it can close.
func fence(code, lang string) string {
	n := 3
	for _, run := range backticksRe.FindAllString(code, -1) {
		n = max(n, len(run)+1)
	}
	f := strings.Repeat("`", n)
	return f + lang + "\n" + code + "\n" + f
}

var fenceLangs = map[string]string{".go": "go", ".ts": "ts", ".tsx": "tsx", ".js": "js", ".jsx": "jsx", ".py": "python", ".rs": "rust",
	".java": "java", ".kt": "kotlin", ".c": "c", ".h": "c", ".cpp": "cpp", ".hpp": "cpp", ".cs": "csharp", ".rb": "ruby", ".php": "php",
	".swift": "swift", ".sh": "sh", ".qml": "qml", ".md": "markdown", ".json": "json", ".yaml": "yaml", ".yml": "yaml", ".toml": "toml",
	".sql": "sql", ".html": "html", ".css": "css", ".scss": "scss", ".vue": "vue", ".svelte": "svelte", ".dart": "dart"}

const reviewInstructions = "Address each comment and commit, and reply per comment with what you did; ask if something is unclear.\n" +
	"Commit the changes as new commits on your branch (don't rewrite commits already published: no `--amend` or rebase of them). " +
	"Then reply with `switchboard_review_reply(comment_id, text, resolved)` once per comment: what you changed and in which commit (or your answer or question), " +
	"with resolved true once the comment is fully addressed. The user sees each reply on the comment, in the diff."

// formatReview is the review as the agent reads it.
func formatReview(t *store.Thread, body string, cs []store.ReviewComment) string {
	var b strings.Builder
	what := "1 comment"
	if len(cs) != 1 {
		what = fmt.Sprintf("%d comments", len(cs))
	}
	fmt.Fprintf(&b, "Code review: I reviewed the changes on your branch %s and left %s.\n", t.Branch, what)
	if s := strings.TrimSpace(body); s != "" {
		b.WriteString("\n" + s + "\n")
	}
	for i, c := range cs {
		fmt.Fprintf(&b, "\n### %d. %s, %s (comment %s)\n", i+1, cleanPath(c.Path), lineRef(&c), c.ID)
		if c.Outdated {
			b.WriteString("(Written on an earlier version: this code has changed since. Check whether it still applies.)\n")
		}
		if strings.TrimSpace(c.Snippet) != "" {
			b.WriteString(fence(excerpt(c.Snippet, 12), fenceLangs[strings.ToLower(path.Ext(c.Path))]) + "\n")
		}
		b.WriteString(strings.TrimSpace(c.Body) + "\n")
	}
	b.WriteString("\n" + reviewInstructions)
	return b.String()
}

// formatReviewReply is the user's reply in a comment's thread as the agent reads it.
func formatReviewReply(c *store.ReviewComment, body string) string {
	quote := excerpt(strings.TrimSpace(c.Body), 6)
	quote = "> " + strings.ReplaceAll(quote, "\n", "\n> ")
	return fmt.Sprintf("Reply on my review comment %s (%s, %s), which said:\n%s\n\n%s\n\nAnswer on that comment with `switchboard_review_reply` (resolved true once it's addressed).",
		c.ID, cleanPath(c.Path), lineRef(c), quote, strings.TrimSpace(body))
}

// ---------- the agent's side ----------

var reviewReplyTool = ToolDef{"review_reply", "Answer one of the user's code review comments on your changes. The user sees your reply on the comment, in the diff and in the chat. Use it for every review comment you get: say what you changed (and commit it first) or answer the question; set resolved to true once the comment is fully addressed, false to ask something or explain why not.",
	obj(map[string]any{"comment_id": str("The comment's id (rc_…), from the review message"), "text": str("Your reply (markdown): what you did, or your question"),
		"resolved": map[string]any{"type": "boolean", "description": "true once the comment is fully addressed"}}, "comment_id", "text")}

func init() { allTools = append(allTools, reviewReplyTool) }

// reviewReply is the review_reply tool: the agent answers a comment on its own chat.
func (e *Engine) reviewReply(t *store.Thread, raw json.RawMessage) (string, error) {
	var a struct {
		CommentID string `json:"comment_id"`
		Text      string `json:"text"`
		Resolved  any    `json:"resolved"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", fmt.Errorf("bad arguments: %v", err)
	}
	resolved := false
	switch v := a.Resolved.(type) {
	case bool:
		resolved = v
	case string:
		resolved, _ = strconv.ParseBool(strings.TrimSpace(v))
	}
	c, err := e.reviewComment(t.ID, strings.TrimSpace(a.CommentID))
	if err != nil {
		return "", fmt.Errorf("no review comment %q on your changes", a.CommentID)
	}
	if c.State == store.ReviewDraft {
		return "", fmt.Errorf("no review comment %q on your changes", a.CommentID)
	}
	if err := checkReviewText("reply", a.Text, true); err != nil {
		return "", err
	}
	state := store.ReviewReplied
	if resolved {
		state = store.ReviewResolved
	}
	r := &store.ReviewReply{CommentID: c.ID, Author: "agent", Body: a.Text}
	if err := e.st.AddReviewReply(r, state, maxAgentReplies); err != nil {
		if errors.Is(err, store.ErrTooManyReplies) {
			return "", fmt.Errorf("you already replied %d times on comment %s; say anything more in the chat", maxAgentReplies, c.ID)
		}
		return "", err
	}
	e.Emit(t.ProjectID, t.ID, "review_reply", map[string]any{"comment": c.ID, "reply": r.ID, "repo": c.Repo, "path": c.Path, "side": c.Side,
		"line_start": c.LineStart, "line_end": c.LineEnd, "text": a.Text, "resolved": resolved, "about": excerpt(c.Body, 2)}, false)
	if resolved {
		return fmt.Sprintf("Replied on %s %s and marked it resolved.", cleanPath(c.Path), lineRef(c)), nil
	}
	return fmt.Sprintf("Replied on %s %s; it stays open for the user.", cleanPath(c.Path), lineRef(c)), nil
}

// ---------- following the code ----------

// patchSides reads a file's unified diff (from its first hunk) into the lines each side
// shows: line number -> text, for the old file and the new one.
func patchSides(patch string) (old, new map[int]string) {
	old, new = map[int]string{}, map[int]string{}
	o, n := 0, 0
	for _, l := range strings.Split(patch, "\n") {
		if strings.HasPrefix(l, "@@") {
			o, n = hunkStart(l)
			continue
		}
		if o == 0 && n == 0 || l == "" {
			continue
		}
		switch l[0] {
		case ' ':
			old[o], new[n] = l[1:], l[1:]
			o++
			n++
		case '-':
			old[o] = l[1:]
			o++
		case '+':
			new[n] = l[1:]
			n++
		}
	}
	return old, new
}

var hunkRe = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

// hunkStart is where a hunk's lines start in the old and new file (a hunk of an empty side
// starts at 0; its lines, if any, count from 1).
func hunkStart(h string) (int, int) {
	m := hunkRe.FindStringSubmatch(h)
	if m == nil {
		return 0, 0
	}
	o, _ := strconv.Atoi(m[1])
	n, _ := strconv.Atoi(m[3])
	return max(o, 1), max(n, 1)
}

// lineHunk is one changed range of git diff -U0 from a comment's commit to the tip: old
// lines [Old, Old+OldN) became new lines [New, New+NewN). OldN 0: lines inserted after Old.
type lineHunk struct{ Old, OldN, New, NewN int }

// parseLineMap reads git diff -U0 into path -> hunks. A file is named by its old path (the
// one a comment made at the old commit uses). A hunk's lines are counted from its header, so
// a removed "-- x" or an added "++ x" is never taken for a file header; git ends a header's
// name with a tab when it has a space, which isn't part of it.
func parseLineMap(lines []string) map[string][]lineHunk {
	out := map[string][]lineHunk{}
	path := ""
	oldLeft, newLeft := 0, 0 // the current hunk's lines still to come
	unquote := func(s string) string {
		if strings.HasPrefix(s, `"`) {
			if u, err := strconv.Unquote(s); err == nil {
				return u
			}
		}
		return strings.TrimSuffix(s, "\t")
	}
	for _, l := range lines {
		if oldLeft > 0 || newLeft > 0 {
			switch {
			case oldLeft > 0 && strings.HasPrefix(l, "-"):
				oldLeft--
				continue
			case newLeft > 0 && strings.HasPrefix(l, "+"):
				newLeft--
				continue
			case strings.HasPrefix(l, `\`): // "\ No newline at end of file"
				continue
			}
			oldLeft, newLeft = 0, 0 // (fewer lines than the header said: cut short)
		}
		switch {
		case strings.HasPrefix(l, `\`):
		case strings.HasPrefix(l, "diff --git "):
			path = ""
		case strings.HasPrefix(l, "--- "):
			p := unquote(strings.TrimPrefix(l, "--- "))
			path = ""
			if p != "/dev/null" {
				path = strings.TrimPrefix(p, "a/")
			}
		case strings.HasPrefix(l, "+++ "):
			if path == "" { // (a file new at the tip: no comment at the old commit is on it)
				path = strings.TrimPrefix(unquote(strings.TrimPrefix(l, "+++ ")), "b/")
			}
		case strings.HasPrefix(l, "@@"):
			m := hunkRe.FindStringSubmatch(l)
			if m == nil {
				continue
			}
			n := func(i int, def int) int {
				if m[i] == "" {
					return def
				}
				v, _ := strconv.Atoi(m[i])
				return v
			}
			h := lineHunk{Old: n(1, 0), OldN: n(2, 1), New: n(3, 0), NewN: n(4, 1)}
			oldLeft, newLeft = h.OldN, h.NewN
			if path != "" {
				out[path] = append(out[path], h)
			}
		}
	}
	return out
}

// mapLines follows lines [start, end] at a comment's commit to the tip through the changed
// ranges between them: shifted by what was inserted or removed above them, or ok false when
// a change touches them (or lands between them).
func mapLines(hunks []lineHunk, start, end int) (int, int, bool) {
	delta := 0
	for _, h := range hunks {
		if h.OldN == 0 { // inserted after old line h.Old
			if h.Old < start {
				delta += h.NewN
				continue
			}
			if h.Old >= end {
				break
			}
			return 0, 0, false
		}
		last := h.Old + h.OldN - 1
		if last < start {
			delta += h.NewN - h.OldN
			continue
		}
		if h.Old > end {
			break
		}
		return 0, 0, false
	}
	return start + delta, end + delta, true
}

// snippetAt says whether a comment's code is at lines start.. of a side of the current diff.
func snippetAt(lines map[int]string, snippet string, start, end int) bool {
	want := strings.Split(snippet, "\n")
	want = want[:min(len(want), end-start+1)] // (an excerpt may be cut short)
	for i, w := range want {
		got, ok := lines[start+i]
		if !ok || strings.TrimRight(got, " \t\r") != strings.TrimRight(w, " \t\r") {
			return false
		}
	}
	return true
}

// reanchorResult is what became of one comment: moved (to Start-End at the tip), outdated, or
// undecided (kept as it is: the diff was cut short before its file).
type reanchorResult int

const (
	reanchorKeep reanchorResult = iota
	reanchorMove
	reanchorOutdated
)

// reanchor follows a comment to the tip. New-side lines are mapped through how the file
// changed since the comment's commit (git, not a text search, so a "}" never lands on another
// "}"), then the snippet must be there to confirm. Old-side lines (the base) stay put and are
// confirmed in place. Anything unconfirmed is outdated, unless the diff was cut short.
func reanchor(c *store.ReviewComment, sides *[2]map[int]string, maps map[string]map[string][]lineHunk, head string, truncated bool) (int, int, reanchorResult) {
	start, end := c.LineStart, c.LineEnd
	lines := sides[1]
	if c.Side == "old" {
		lines = sides[0]
	} else if c.Commit != head {
		m, ok := maps[c.Commit]
		if !ok {
			if truncated {
				return 0, 0, reanchorKeep
			}
			return 0, 0, reanchorOutdated
		}
		s, e, moved := mapLines(m[c.Path], start, end)
		if !moved {
			return 0, 0, reanchorOutdated
		}
		start, end = s, e
	}
	if snippetAt(lines, c.Snippet, start, end) {
		return start, end, reanchorMove
	}
	if truncated {
		return 0, 0, reanchorKeep
	}
	return 0, 0, reanchorOutdated
}

// reviewCommits are the commits a repo's live comments were made at (for their line maps).
func reviewCommits(cs []store.ReviewComment, repo string) []string {
	var out []string
	for _, c := range cs {
		if c.Repo == repo && !c.Outdated && c.Side == "new" && shaRe.MatchString(c.Commit) && !slices.Contains(out, c.Commit) && len(out) < 50 {
			out = append(out, c.Commit)
		}
	}
	return out
}

// reanchorReviews moves each comment on a chat's diff to where its code is now, and marks
// the ones whose code changed or went outdated, all in one go. Nothing is decided from a
// repo whose diff couldn't be read.
func (e *Engine) reanchorReviews(threadID string, repos []RepoChanges) {
	cs, err := e.st.ReviewComments(threadID)
	if err != nil || len(cs) == 0 {
		return
	}
	var moves []store.ReviewMove
	var outdated []string
	for _, rc := range repos {
		if rc.Error != "" || rc.Head == "" {
			continue
		}
		patches := map[string]string{}
		for _, f := range rc.Files {
			patches[f.Path] = f.Patch
		}
		sides := map[string]*[2]map[int]string{} // each file's patch, parsed once
		for i := range cs {
			c := &cs[i]
			if c.Repo != rc.Repo || c.Outdated {
				continue
			}
			sd := sides[c.Path]
			if sd == nil {
				o, n := patchSides(patches[c.Path]) // ("" when the file isn't changed any more)
				sd = &[2]map[int]string{o, n}
				sides[c.Path] = sd
			}
			s, en, res := reanchor(c, sd, rc.lineMaps, rc.Head, rc.Truncated)
			switch {
			case res == reanchorMove && (s != c.LineStart || en != c.LineEnd || c.Commit != rc.Head):
				moves = append(moves, store.ReviewMove{ID: c.ID, Start: s, End: en, Commit: rc.Head})
			case res == reanchorOutdated:
				outdated = append(outdated, c.ID)
			}
		}
	}
	if len(moves) == 0 && len(outdated) == 0 {
		return
	}
	if err := e.st.ReanchorReviews(moves, outdated); err != nil {
		log.Printf("reanchor reviews %s: %v", threadID, err)
		return
	}
	if t, err := e.st.Thread(threadID); err == nil {
		e.Emit(t.ProjectID, t.ID, "review_changed", map[string]string{"reanchored": "1"}, true)
	}
}
