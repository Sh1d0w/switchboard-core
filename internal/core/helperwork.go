package core

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// How long wait_for_messages may wait, and how long the agent's MCP client waits for any
// Switchboard tool to answer: comfortably longer, or the client gives up on a wait first
// ("Request timed out" after OpenCode's default 60 s).
const (
	defaultWaitSeconds = 90
	maxWaitSeconds     = 240
	mcpRequestTimeout  = 300 * time.Second
)

// topChat is the top-level chat a helper belongs to (its parent's parent… up to one without
// a parent): the chat the user reads. A chat without a parent is its own.
func (e *Engine) topChat(t *store.Thread) *store.Thread {
	cur := t
	for i := 0; cur.ParentID != "" && i < 10; i++ {
		p, err := e.st.Thread(cur.ParentID)
		if err != nil || p.ProjectID != t.ProjectID {
			break
		}
		cur = p
	}
	return cur
}

// showMedia puts a file an agent attached in its own chat and, for a helper, in the
// top-level chat as well, attributed to the helper (from, role, title), so the user sees a
// helper's screenshots where they talk to the coordinator. It says where the file is shown.
// A document has its preview (and the path it was attached from, for the user's comments on
// its pages: previews.go); a video its poster when the runner made one (posterSHA, a picture of
// an early frame the apps show before it plays: its blob stays while the event names it).
func (e *Engine) showMedia(t *store.Thread, blob *store.Blob, caption, attached string, preview *store.Preview, posterSHA string) string {
	media := map[string]any{"sha": blob.SHA, "mime": blob.Mime, "name": blob.Name, "size": blob.Size, "caption": caption}
	if w, h := e.imageSize(blob.SHA); w > 0 { // (room for it before it loads: the transcript doesn't jump)
		media["w"], media["h"] = w, h
	}
	if strings.HasPrefix(blob.Mime, "video/") && store.ValidBlobSHA(posterSHA) {
		if mime, w, h := e.blobImage(posterSHA); mime == "image/jpeg" || mime == "image/png" {
			media["poster"] = map[string]any{"sha": posterSHA, "w": w, "h": h}
		}
	}
	if preview != nil {
		media["preview"] = preview
		if p := mediaPath(attached); p != "" {
			media["path"] = p
		}
	}
	e.Emit(t.ProjectID, t.ID, "media", media, false)
	top := e.topChat(t)
	if top.ID != t.ID {
		media["from"], media["role"], media["title"] = t.ID, t.Role, t.Title
		e.Emit(top.ProjectID, top.ID, "media", media, false)
	}
	if preview != nil {
		e.recheckPreviews(map[string]*store.Preview{blob.SHA: preview})
	}
	said := "Shown to the user: " + blob.Name
	if mime, _, _ := e.blobImage(blob.SHA); mime != "" {
		said += " (image id, for a plan's `screen:` picture: " + blob.SHA + ")"
	}
	if top.ID == t.ID {
		return said
	}
	return said + ". The user can see this in the main chat too, under your name; mention it in your report."
}

// unfinishedTodos is what a chat's todo list still has open: items pending or in progress.
// An item that is the report itself ("Report to the coordinator") is left out: it can't be
// ticked before reporting (tickReportTodos ticks it after).
func (e *Engine) unfinishedTodos(t *store.Thread) []string {
	var open []string
	items := e.todosOf(t)
	for i, it := range items {
		if (it.Status == "pending" || it.Status == "in_progress") && !isReportStep(items, i) {
			open = append(open, clip(it.Content, 80))
		}
	}
	return open
}

// reportLed: a step that starts as the report ("Report back: findings, blockers, verdict",
// "Write report with file:line references"); taken for the report itself only as the list's
// last item with nothing else open, since "Report export: add PDF" mid-list is work.
var reportLed = lazyRegexp(`(?i)^\s*((write|send|give|deliver|submit|post|compose|prepare)\s+(up\s+)?)?(the\s+|a\s+|my\s+|your\s+)?(final\s+)?report\b`)

// isReportStep: items[i] is the report's own step, which the report itself completes.
func isReportStep(items []todoItem, i int) bool {
	if reportTodo.MatchString(items[i].Content) {
		return true
	}
	if i != len(items)-1 || !reportLed.MatchString(items[i].Content) {
		return false
	}
	for _, it := range items[:i] {
		if it.Status == "pending" || it.Status == "in_progress" {
			return false
		}
	}
	return true
}

func (e *Engine) todosOf(t *store.Thread) []todoItem {
	raw, err := e.st.Todos(t.ID)
	if err != nil || len(raw) <= 2 {
		return nil
	}
	var items []todoItem
	if json.Unmarshal(raw, &items) != nil {
		return nil
	}
	return items
}

// reportTodo: a todo that is entirely the report itself ("Report", "Send report to the
// coordinator", "Final report", "Call switchboard_report", "Write review report", "Report
// findings ordered by severity"…). The whole item must be that: "Report export: add PDF
// option" or "Fix bug and report back" are work, and stay open. A reviewer's "Write review
// report" once wasn't taken for it, and its finished report was refused and sent again.
var reportTodo = lazyRegexp(`(?i)^\s*(` +
	// a verb, then a kind of report ("Write review report", "Send the final report")
	`(send|write|give|deliver|submit|call|make|file|final|post|compose|prepare)\s+(up\s+)?(the\s+|a\s+|my\s+|your\s+)?(final\s+)?` +
	`(((code[- ]?)?review|structured|summary|findings|status|verification)\s+)?` +
	// or none ("Report", "Final report"): a bare kind ("Status report") may be work
	`|(the\s+|a\s+|my\s+|your\s+)?(final\s+)?)` +
	`(switchboard_)?report(\s+(back|results?|findings|verdicts?))?` +
	`(\s+(to|for)\s+(the\s+|my\s+)?(parent|coordinator|lead|orchestrator|user|main\s+chat)(\s+(agent|chat))?)?` +
	// only these tails: "Report with a fix and commit" is work
	`(\s+((ordered\s+)?by\s+severity|with\s+(the\s+|a\s+)?verdicts?|with\s+(the\s+)?screenshots?(\s+attached)?|per\s+(pr|pull\s+request)|via\s+switchboard_report))?` +
	`\s*[.!]?\s*$`)

// tickReportTodos marks the report's own todo items completed once the report is delivered.
func (e *Engine) tickReportTodos(t *store.Thread) {
	l := e.lock("todos:" + t.ID)
	l.Lock()
	defer l.Unlock()
	items := e.todosOf(t)
	changed := false
	for i, it := range items {
		if (it.Status == "pending" || it.Status == "in_progress") && isReportStep(items, i) {
			items[i].Status, changed = "completed", true
		}
	}
	if !changed {
		return
	}
	raw, _ := json.Marshal(items)
	if e.st.SetTodos(t.ID, raw) == nil {
		e.Emit(t.ProjectID, t.ID, "todo_update", map[string]any{"items": items}, false)
	}
}

// reportGate refuses a helper's report while its todo list has open items: the user follows
// the helper there, and a finished helper with unticked items looks unfinished. A helper
// that wrote no list may report (its task reminder asks for one).
func (e *Engine) reportGate(t *store.Thread) error {
	open := e.unfinishedTodos(t)
	if len(open) == 0 {
		return nil
	}
	more := ""
	if len(open) > 5 {
		open, more = open[:5], fmt.Sprintf(" and %d more", len(open)-5)
	}
	return fmt.Errorf("Update your todo list first: mark finished items completed and dropped ones cancelled. Still open: %s%s. Then call report again",
		strings.Join(open, "; "), more)
}

// uiFile: a file that draws the user interface, whose change is shown on screen before it's
// reported: QML, web front ends, stylesheets, Android layouts, and Kotlin, Swift or Dart under
// a ui/screen/view/widget directory. testFile: tests and docs, which aren't.
var (
	uiFile   = lazyRegexp(`(?i)\.(qml|ui|tsx|jsx|vue|svelte|css|scss|sass|less|html?)$|/res/layout[^/]*/[^/]+\.xml$|/(ui|screens?|views?|widgets?|compose)/.*\.(kt|swift|dart)$`)
	testFile = lazyRegexp(`(?i)(^|/)(docs?|tests?|__tests__|testdata|fixtures?)/|\.(test|spec|stories)\.[a-z]+$`)
)

// proofGate refuses a helper's report on a change to the user interface that it never showed:
// no picture or video attached (switchboard_attach) or put in a pull request (upload_media)
// since its last change to the user interface, and no reason why not. The rules ask for one and
// small models skip it; the reason, when it can't, goes to its parent with the report
// (proofNote). The runner lists the branch's changed files. A task about behaviour (opening,
// clicking through, a bug's steps: flowTask) shown only in stills is asked once for a video.
func (e *Engine) proofGate(t *store.Thread, led runLedger, a map[string]any) error {
	ui, web, noWeb := e.showable(t, uiChanges(a))
	since := max(led.Since, led.UIChangeID)
	if len(ui) == 0 || proofNote(a) != "" {
		e.proofAsks.Delete(t.ID)
		if len(noWeb) > 0 && proofNote(a) == "" && !e.shownSince(t, since).any() { // (its coordinator knows why)
			a["not_shown"] = proofGaveUp + "this chat has no browser (" + e.noWebWhy(t) + "), so its change to web pages (" + fileList(noWeb) + ") couldn't be shown."
		}
		return nil
	}
	sh := e.shownSince(t, since)
	if sh.any() {
		e.proofAsks.Delete(t.ID)
		if sh.videos == 0 && flowTask(e.userAsk(t)) {
			if v, _ := e.videoAsked.Load(t.ID); v != led.Since { // (once a task)
				e.videoAsked.Store(t.ID, led.Since)
				return fmt.Errorf("Your task is about behaviour (what happens when the user does something), and you showed it only in still pictures. "+
					"Load the record-flows skill, record the flow with switchboard_record (%s), look at its frames, then attach the video too. If a still picture really shows all of it, report again: "+
					"you won't be asked twice. Changed: %s", recordHow(web), fileList(ui))
			}
		}
		return nil
	}
	n := 1
	if v, ok := e.proofAsks.Load(t.ID); ok {
		n = v.(int) + 1
	}
	if n > maxProofAsks { // (asked enough: the report goes, and its coordinator knows it wasn't shown)
		a["not_shown"] = fmt.Sprintf(proofGaveUp+"it didn't show this change on screen after being asked %d times, and gave no reason.", maxProofAsks)
		e.proofAsks.Delete(t.ID) // (its next report with an unshown change is asked again)
		return nil
	}
	e.proofAsks.Store(t.ID, n)
	stale := ""
	if e.shownSince(t, led.Since).any() {
		stale = "What you showed is from before your last change to it: show it as it is now. "
	}
	return fmt.Errorf("%sYour change touches the user interface (%s), and you haven't shown it. %s "+
		"Put it in your pull request too when upload_media works for the repository (then update_pull_request). Then report again. "+
		"If you really can't, call report again with not_shown saying exactly why (the error output, the missing tool): your "+
		"coordinator gets that with your report", stale, fileList(ui), showHow(web))
}

// showHow: how to show a change, for the gates that ask for it (web: the chat has a browser
// for web pages; without one the gates don't ask for them, browser-sidecar plan §12.5).
func showHow(web bool) string {
	run := "Run the app (with no display: xvfb-run, QT_QPA_PLATFORM=offscreen; a web page: /sb/runner/browser.ts, in the chat's browser) and show it: "
	if !web {
		run = "Run the app (with no display: xvfb-run, QT_QPA_PLATFORM=offscreen) and show it: "
	}
	return run + "a screenshot for how it looks (a style, layout, text), a video (switchboard_record, after loading the record-flows skill) for how it behaves (opening and closing, clicking through steps, " +
		"typing, an animation, a bug's steps). Look at each one before you send it (switchboard_attach shows it to you first) and fix what's wrong."
}

// recordHow: what a flow's recording runs.
func recordHow(web bool) string {
	if !web {
		return "a script that starts the app on its virtual screen and does the steps the task names, pausing on each state"
	}
	return "for a web app, a script with /sb/runner/browser.ts in the chat's browser that does the steps the task names, pausing on each state"
}

// webFile: a user-interface file only a browser shows (a web front end's).
var webFile = lazyRegexp(`(?i)\.(tsx|jsx|vue|svelte|css|scss|sass|less|html?)$`)

// webProof: the chat can show a web page (it has a browser, on a machine that runs one).
func (e *Engine) webProof(t *store.Thread) bool {
	// (a machine that hasn't said yet, just connected or this server just started, isn't
	// counted out, as placement doesn't count it out: browserKnownNone)
	return e.browserFor(t) && !e.browserKnownNone(cmp.Or(t.MachineID, store.LocalMachine))
}

// noWebWhy: why a chat without webProof has no browser for web pages.
func (e *Engine) noWebWhy(t *store.Thread) string {
	if !e.browserFor(t) {
		return e.noBrowserWhy(t)
	}
	return clip(e.browserCapabilityFor(cmp.Or(t.MachineID, store.LocalMachine)).Reason, 200)
}

// showable splits a change's user-interface files: the ones the chat can show (a chat
// without a browser can't show a web page: its web files are left out, noWeb), and web
// whether it can show web pages at all.
func (e *Engine) showable(t *store.Thread, ui []string) (show []string, web bool, noWeb []string) {
	if len(ui) == 0 {
		return nil, true, nil
	}
	if web = e.webProof(t); web {
		return ui, true, nil
	}
	for _, f := range ui {
		if webFile.MatchString(f) {
			noWeb = append(noWeb, f)
		} else {
			show = append(show, f)
		}
	}
	return show, false, noWeb
}

// flowTask: the user's request names something that happens over time, which a video shows and
// a still doesn't: a drawer, a dialog or menu opening and closing, an animation, dragging or
// scrolling, a flow, or a bug (its steps, and the fix). Read from the user's own words, not a
// coordinator's task: tasks name verification steps ("navigate to the screen", "click Add",
// "the focus ring") for plain style changes too. A hover or a colour is a look.
var flowRe = lazyRegexp(`(?i)` +
	// a part that appears and goes, named with what it does (a "menu text size" is a look)
	`\b(open|close|show|hide|toggle|expand|collapse|slide|pop)\w*\s+(up\s+|in\s+|out\s+)?(the\s+|a\s+|an\s+|its\s+)?([\w-]+\s+)?(drawer|modal|dialog|menu|pop-?up|popover|dropdown|panel|sidebar|sheet|tooltip|toast|accordion)s?\b|` +
	`\b(drawer|modal|dialog|menu|pop-?up|popover|dropdown|panel|sidebar|sheet|tooltip|toast|accordion)s?\s+(that\s+|which\s+|to\s+)?([\w-]+\s+){0,2}(opens?|closes?|slides?|appears?|shows?|pops?|toggles?|expands?|collapses?|animates?)\b|` +
	`\b(add|build|create|implement|make)\s+(a|an|the)\s+([\w-]+\s+)?(drawer|modal|dialog|pop-?up|popover|dropdown|carousel|wizard|tooltip|toast|accordion|slideshow)s?\b|` +
	// motion and gestures
	`\b(animat\w*|transitions?|slides? (in|out)|carousel|slideshow|wizard|onboarding|drag(s|ged|ging)?|drag[- ]and[- ]drop|swip(e|es|ed|ing)|infinite scroll|scroll(s|ing)? (to|down|up|into|back)|keyboard shortcuts?)\b|` +
	// a bug's steps
	`\b(reproduc\w*|repro|crash\w*|freez\w*|hangs?|stuck|does nothing|do nothing|fails? to \w+|still (says|shows))\b|` +
	`\b(when|after|once|if) (i|the user|users|a user|someone|you click|you tap|you press) \w+|` +
	`\b(doesn[’']?t|does not|never|won[’']?t|isn[’']?t|not) (work|respond|update|change|open|close|show|appear|load|save|submit|scroll)\w*`)

func flowTask(ask string) bool { return flowRe.MatchString(ask) }

// userAsk: what the user asked that led to the helper's current task: their latest message in the
// top chat before the task came (event ids grow across chats), and what they wrote to the helper
// since. Empty when there's none (then no video is asked for).
func (e *Engine) userAsk(t *store.Thread) string {
	since := e.taskStart(t)
	root := t
	for i := 0; i < 8 && root.ParentID != ""; i++ {
		up, err := e.st.Thread(root.ParentID)
		if err != nil || up == nil {
			break
		}
		root = up
	}
	var b strings.Builder
	text := func(ev store.Event) string {
		var p struct{ Text string }
		_ = json.Unmarshal(ev.Payload, &p)
		return p.Text
	}
	if root.ID != t.ID {
		if evs, err := e.st.RecentEvents(root.ID, []string{"user_message"}, 200); err == nil {
			last := ""
			for _, ev := range evs {
				if since == 0 || ev.ID < since {
					last = text(ev)
				}
			}
			b.WriteString(last)
			b.WriteByte('\n')
		}
	}
	if evs, err := e.st.RecentEvents(t.ID, []string{"user_message"}, 200); err == nil {
		for _, ev := range evs {
			if ev.ID >= since {
				b.WriteString(text(ev))
				b.WriteByte('\n')
			}
		}
	}
	return b.String()
}

// reviewGate refuses a helper's report on code it changed and never reviewed: the code-review
// skill (switchboard_skill name "code-review", which has a part for reviewing your own work) loaded
// after its first change in this task. Asked twice a task, then the report goes with a note.
func (e *Engine) reviewGate(t *store.Thread, led runLedger, a map[string]any) error {
	if !changedCode(a) || led.FirstChangeID == 0 || led.ReviewID > led.FirstChangeID {
		return nil
	}
	v, _ := e.reviewAsks.Load(t.ID)
	ask, _ := v.(verifyAsk)
	if ask.since != led.Since {
		ask = verifyAsk{since: led.Since}
	}
	if ask.n >= maxReviewAsks {
		a["not_reviewed"] = fmt.Sprintf("it didn't review its change with the code-review skill after being asked %d times.", maxReviewAsks)
		return nil
	}
	ask.n++
	e.reviewAsks.Store(t.ID, ask)
	if isConsult(t) { // (it never commits: the chat that asked it does, consult.go)
		return errors.New(strings.Replace(reviewAsk, "fix what you find, commit, ", "fix what you find (leaving it uncommitted), ", 1))
	}
	return errors.New(reviewAsk)
}

const reviewAsk = "Review your work before you hand it over: load the code-review skill (switchboard_skill, name \"code-review\") and follow its part " +
	"\"Reviewing your own work\" on your whole diff: fix what you find, commit, run your checks again, and look at your proof again when the change shows on screen. " +
	"Then report, with the review's findings and fixes under Testing"

// maxReviewAsks: reviewGate refuses a report this many times a task, then lets it through with a note.
const maxReviewAsks = 2

// reviewNote is what the parent reads with a report whose agent didn't review its work.
func reviewNote(a map[string]any) string {
	why, _ := a["not_reviewed"].(string)
	if why == "" {
		return ""
	}
	return "\n\nNot reviewed (Switchboard: " + why + ")"
}

// changedCode: the branch's changes (the runner lists them) hold more than documentation.
func changedCode(a map[string]any) bool {
	files, _ := a["changed_files"].([]any)
	for _, f := range files {
		if s, ok := f.(string); ok && changesCode(s) {
			return true
		}
	}
	return false
}

// maxProofAsks: proofGate refuses a report this many times, then lets it through with a note.
const maxProofAsks = 3

// uiChanges: the user-interface files among the branch's changes (the runner lists them).
func uiChanges(a map[string]any) []string {
	var ui []string
	files, _ := a["changed_files"].([]any)
	for _, f := range files {
		if s, ok := f.(string); ok && uiFile.MatchString(s) && !testFile.MatchString(s) && !notCodePath(s) { // (not a coverage report's HTML)
			ui = append(ui, s)
		}
	}
	return ui
}

// fileList: the first five, and how many more.
func fileList(files []string) string {
	if len(files) > 5 {
		return strings.Join(files[:5], ", ") + fmt.Sprintf(" and %d more", len(files)-5)
	}
	return strings.Join(files, ", ")
}

// shown: what a chat showed the user: pictures and videos attached, or put in a pull request.
type shown struct{ pictures, videos int }

func (s shown) any() bool { return s.pictures+s.videos > 0 }

// shownSince: what the chat showed after event `since` (a video artifact it delivered with
// switchboard_video counts as a video: the user watches it in the chat).
func (e *Engine) shownSince(t *store.Thread, since int64) shown {
	var sh shown
	if evs, err := e.st.RecentEvents(t.ID, []string{"media", "artifact"}, 50); err == nil {
		for _, ev := range evs {
			var p struct{ Mime, Kind string }
			if ev.ID > since && json.Unmarshal(ev.Payload, &p) == nil {
				switch {
				case ev.Type == "artifact":
					if p.Kind == "video" {
						sh.videos++
					}
				case strings.HasPrefix(p.Mime, "image/"):
					sh.pictures++
				case strings.HasPrefix(p.Mime, "video/"):
					sh.videos++
				}
			}
		}
	}
	evs, err := e.st.RecentEvents(t.ID, []string{"tool_call"}, 500)
	if err != nil {
		return sh
	}
	for _, ev := range evs {
		var p struct{ Title, Status, Input, Output string }
		if ev.ID <= since || json.Unmarshal(ev.Payload, &p) != nil || p.Status != "completed" || p.Title != "switchboard_upload_media" || !uploaded(p.Output) {
			continue
		}
		var in struct{ Path string }
		if json.Unmarshal([]byte(p.Input), &in) == nil && isVideoName(in.Path) {
			sh.videos++
		} else {
			sh.pictures++
		}
	}
	return sh
}

// uploaded: an upload_media call's output says it went; a refusal or the runner's look before
// sending may still read "completed".
func uploaded(out string) bool { return strings.Contains(out, uploadedText) }

// proofNote is what the parent reads with a report that couldn't show its change.
func proofNote(a map[string]any) string {
	why, _ := a["not_shown"].(string)
	if why = strings.TrimSpace(why); why == "" {
		return ""
	}
	if rest, ok := strings.CutPrefix(why, proofGaveUp); ok {
		return "\n\nNot shown on screen (Switchboard: " + rest + ")"
	}
	return "\n\nNot shown on screen (the agent's reason): " + clip(why, 1500)
}

// proofGaveUp starts proofGate's own not_shown, when it lets a report through unshown.
const proofGaveUp = "\x00switchboard: "
