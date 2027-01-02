package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The memory tidy ("gardener"): a helper under the project's main chat, with fixed
// instructions (prompts/memory-tidy.md), that merges duplicate entries, checks facts against
// the repositories, moves detail into notes, retires history to the archive and keeps
// MEMORY.md short. Every change goes
// through the memory tools, so it's a commit by the helper, and the whole tidy can be
// reverted at once (MemoryRevert).
//
// The user's rules are guarded in code, not only by its instructions: the server refuses any
// tidy write that drops, changes or adds a line of RULES.md (checkRules). A rule
// that looks outdated becomes a question (its ask_user names the rule and a new wording);
// the user's answer is applied by the server (ruleAnswered), and no model runs for it.
//
// It starts on the project's timetable (weekly by default, or monthly; "off" turns every
// automatic start off), on its own when MEMORY.md grows past tidyAutoSize or after
// tidyAutoWrites agent writes (at most once a day), and when the user asks. It runs on the
// project's housekeeping model (default: the project's model), from the project's base. When
// it reports, the main chat gets a memory_tidied line, worked out by the server from the
// memory's history, and the helper is marked done (its container and files freed).

const (
	// MEMORY.md isn't in agents' instructions (its passages are recalled), so its budget is
	// about keeping facts current, not context: past it, what's history goes to the archive
	tidyBudget     = 16000              // bytes MEMORY.md is kept under
	tidyAutoSize   = 24000              // a MEMORY.md this big starts a tidy...
	tidyAutoWrites = 20                 // ...as do this many agent writes since the last one
	tidyGrowth     = 256                // bytes a tidy may grow a small MEMORY.md by (else a tenth)
	tidyDebounce   = 24 * time.Hour     // automatic tidies: at most one a day
	tidyOverBudget = 7 * 24 * time.Hour // after a tidy that left it over budget: no automatic one
	tidyStale      = 12 * time.Hour     // a tidy not finished by then no longer blocks the next
	tidyRetryAfter = 10 * time.Minute   // after an automatic start failed (too many helpers busy)

	tidyScheduleKey = "memory_tidy_schedule:" // + project: off | weekly | monthly ("": weekly)
	tidyModelKey    = "memory_tidy_model:"    // + project: model id ("": the project's default)
	tidyStateKey    = "memory_tidy:"          // + project: tidyState
	tidyRunKey      = "memory_tidy_run:"      // + chat: tidyRun (the chat is a memory tidy)
)

type tidyState struct {
	Since     int64  `json:"since,omitempty"`      // the timetable counts from here (first seen or changed)
	Ran       int64  `json:"ran,omitempty"`        // the last tidy started
	Checked   int64  `json:"checked,omitempty"`    // the timetable last came round (a tidy ran or wasn't needed)
	Writes    int    `json:"writes,omitempty"`     // agents' memory writes since the last tidy started
	Head      string `json:"head,omitempty"`       // memory's commit when the last tidy finished (or a revert)
	Active    string `json:"active,omitempty"`     // the tidy at work
	SizeFloor int64  `json:"size_floor,omitempty"` // MEMORY.md's size then: no size trigger until it grows past it
	Until     int64  `json:"until,omitempty"`      // no automatic tidy before (one left it over budget)
}

type tidyRun struct {
	Base     string `json:"base"`    // memory's commit when it started (or last reported)
	Started  int64  `json:"started"` // real time (not e.now): its questions are counted by their events
	Trigger  string `json:"trigger"`
	Reported bool   `json:"reported,omitempty"`
}

func (e *Engine) now() time.Time {
	if e.clock != nil {
		return e.clock()
	}
	return time.Now()
}

func (e *Engine) tidyState(projectID string) tidyState {
	var s tidyState
	_ = json.Unmarshal([]byte(e.st.Setting(tidyStateKey+projectID)), &s)
	return s
}

// updateTidyState changes a project's tidy state under its lock.
func (e *Engine) updateTidyState(projectID string, f func(*tidyState)) tidyState {
	l := e.lock("tidy:" + projectID)
	l.Lock()
	defer l.Unlock()
	s := e.tidyState(projectID)
	f(&s)
	b, _ := json.Marshal(s)
	_ = e.st.SetSetting(tidyStateKey+projectID, string(b))
	return s
}

func (e *Engine) tidyRunOf(threadID string) *tidyRun {
	raw := e.st.Setting(tidyRunKey + threadID)
	if raw == "" {
		return nil
	}
	var r tidyRun
	if json.Unmarshal([]byte(raw), &r) != nil {
		return nil
	}
	return &r
}

func (e *Engine) setTidyRun(threadID string, r *tidyRun) {
	b, _ := json.Marshal(r)
	_ = e.st.SetSetting(tidyRunKey+threadID, string(b))
}

// tidyInstructions are a memory tidy's role, added to its system prompt (agentcfg.go).
func tidyInstructions() string {
	return strings.ReplaceAll(prompt("memory-tidy"), "{{BUDGET}}", strconv.Itoa(tidyBudget))
}

// isTidy: the chat is a memory tidy.
func (e *Engine) isTidy(t *store.Thread) bool { return t.Kind == "sub" && e.tidyRunOf(t.ID) != nil }

// activeTidy is the project's tidy at work ("" when none).
func (e *Engine) activeTidy(projectID string, s tidyState) string {
	if s.Active == "" || e.now().Sub(time.UnixMilli(s.Ran)) > tidyStale {
		return ""
	}
	t, err := e.st.Thread(s.Active)
	if err != nil || t.DoneBy != "" || t.Status == "error" || t.Status == "stopped" {
		return "" // finished, or failed (it didn't start, was stopped, or its agent failed)
	}
	if n, _ := e.st.PendingMail(t.ID); n == 0 && !working(t) && !e.busy(t.ID) {
		return "" // no turn under way or to come (one that ended unseen: a restart)
	}
	return t.ID
}

func (e *Engine) indexSize(projectID string) int64 {
	if fi, err := os.Stat(filepath.Join(e.memoryDir(projectID), indexFile)); err == nil {
		return fi.Size()
	}
	return 0
}

// ---------- tools ----------

// a memory tidy's tools: memory, one kind of question, and report (nothing else: no helpers,
// messages, artifacts, pushes or skills)
var tidyToolNames = map[string]bool{"memory_read": true, "memory_edit": true, "memory_write": true, "memory_search": true,
	"memory_list": true, "memory_delete": true, "report": true}

// tidyAskTool is a memory tidy's ask_user: only about one of the user's rules, with the
// exact line, so the server can apply the answer itself.
var tidyAskTool = ToolDef{"ask_user", "Ask the user about one of their rules (a line of RULES.md) that looks outdated, contradicted, or overlaps another. " +
	"The user picks Keep, Update (to your wording) or Remove, and Switchboard applies it to memory itself; you won't hear back.",
	obj(map[string]any{
		"rule":      str("The rule's line in RULES.md, copied exactly"),
		"found":     str("What you found that makes it look outdated, with where (one or two sentences)"),
		"update_to": str("Optional: the rule's line as you'd reword it (one line, with today's date); leave out if there's nothing to propose"),
	}, "rule", "found")}

func tidyTools(all []ToolDef) []ToolDef {
	var out []ToolDef
	for _, d := range all {
		if tidyToolNames[d.Name] {
			out = append(out, d)
		}
	}
	return append(out, tidyAskTool)
}

// askAboutRule is a memory tidy's question about a rule: Keep, Update or Remove, with the
// rule's exact line (and the new wording) kept with the question for ruleAnswered.
func (e *Engine) askAboutRule(t *store.Thread, raw json.RawMessage) (string, error) {
	var in struct {
		Rule     string `json:"rule"`
		Found    string `json:"found"`
		UpdateTo string `json:"update_to"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return "", fmt.Errorf("bad arguments: %v", err)
	}
	rule, found, update := strings.TrimSpace(in.Rule), oneLine(in.Found, 600), strings.TrimSpace(in.UpdateTo)
	rules := fileRules(e.readRules(t.ProjectID))
	known := false
	for _, r := range rules { // (its list marker may be left out: the line is the file's)
		if r == rule || strings.TrimSpace(listMarker.ReplaceAllString(r, "")) == strings.TrimSpace(listMarker.ReplaceAllString(rule, "")) {
			rule, known = r, true
			break
		}
	}
	if !known || rule == "" {
		return "", fmt.Errorf("%q isn't a rule in RULES.md: copy the rule's line exactly", cut(rule, 200))
	}
	if found == "" {
		return "", fmt.Errorf("say what you found (found)")
	}
	ask := Ask{Kind: "choice", Rule: rule, Options: []AskOption{{Label: "Keep", Description: "Leave the rule as it is"}}}
	if update != "" {
		if f := toolCallFragment.FindString(update); f != "" { // (update_to lands in RULES.md once the user says Update)
			return "", memFragmentError(f)
		}
		if strings.ContainsAny(update, "\n\r") || len(update) > 400 {
			return "", fmt.Errorf("update_to is one line (at most 400 characters)")
		}
		if !listMarker.MatchString(update) {
			update = "- " + update
		}
		if update == rule {
			return "", fmt.Errorf("update_to is the rule as it is")
		}
		ask.UpdateTo = update
		ask.Options = append(ask.Options, AskOption{Label: "Update", Description: "Change it to: " + strings.TrimSpace(listMarker.ReplaceAllString(update, ""))})
	}
	ask.Options = append(ask.Options, AskOption{Label: "Remove", Description: "Delete the rule from memory"})
	q := fmt.Sprintf("Your rule \"%s\" may be out of date: %s What should happen to it?", strings.TrimSpace(listMarker.ReplaceAllString(rule, "")), found)
	id, asked, err := e.putQuestion(t, q, ask)
	if err != nil {
		return "", err
	}
	if asked {
		return "You already asked the user exactly this (" + id + "): its card still waits for them, and no second card was made. Leave that rule as it is and carry on.", nil
	}
	return "Question sent to the user (" + id + "). Switchboard applies their answer to memory; leave that rule as it is and carry on.", nil
}

// ruleAnswered applies the user's answer to a memory tidy's question about a rule (true:
// it was one): Keep leaves it, Update and Remove change RULES.md as the user (a commit by
// "user"). The tidy isn't woken.
func (e *Engine) ruleAnswered(it *store.InboxItem) (bool, error) {
	var ask Ask
	if it.Kind != "question" || json.Unmarshal(it.Ask, &ask) != nil || ask.Rule == "" {
		return false, nil
	}
	e.Emit(it.ProjectID, it.ThreadID, "answer", map[string]string{"id": it.ID, "question": it.Body, "text": it.Answer}, false)
	var err error
	// the rule's whole line in RULES.md, never text inside another line
	replaceRule := func(to, reason string) error {
		_, err := e.agentMemoryChange(it.ProjectID, "", rulesFile, reason, true, nil, func(cur string) (string, error) {
			return replaceRuleLine(cur, ask.Rule, to)
		})
		return err
	}
	switch it.Answer {
	case "Update":
		if ask.UpdateTo == "" {
			return true, fmt.Errorf("that question had no new wording to update to")
		}
		if f := toolCallFragment.FindString(ask.UpdateTo); f != "" { // (askAboutRule refuses these; a crafted inbox item can't slip one into RULES.md)
			return true, memFragmentError(f)
		}
		err = replaceRule(ask.UpdateTo, "rule updated: your answer to the memory tidy")
	case "Remove":
		err = replaceRule("", "rule removed: your answer to the memory tidy")
	}
	if err != nil {
		err = fmt.Errorf("your answer is saved, but the rule's line changed since the question, so memory wasn't changed: edit RULES.md in the memory view (%v)", err)
		e.Emit(it.ProjectID, it.ThreadID, "error", map[string]string{"message": err.Error()}, false)
	}
	return true, err
}

// replaceRuleLine replaces the line of RULES.md that is rule (trimmed, as fileRules gives
// it) with to, or removes it when to is "" (exact repeats of it go too). It fails when no line
// is exactly the rule: text inside another line is never touched.
func replaceRuleLine(cur, rule, to string) (string, error) {
	var out []string
	found := false
	g := guardLines(cur)
	for i, l := range strings.Split(cur, "\n") {
		if !g[i].fence && g[i].level == 0 && g[i].text == rule {
			if !found && to != "" {
				out = append(out, to)
			}
			found = true
			continue
		}
		out = append(out, l)
	}
	if !found {
		return "", fmt.Errorf("the rule's line isn't in RULES.md")
	}
	return strings.Join(out, "\n"), nil
}

// ---------- settings ----------

// TidySettings is a project's memory tidy, as the app shows it.
type TidySettings struct {
	Schedule string `json:"schedule"` // off | weekly | monthly
	Model    string `json:"model"`    // "": the project's default model
	LastRun  int64  `json:"last_run,omitempty"`
	NextRun  int64  `json:"next_run,omitempty"`
	Running  string `json:"running,omitempty"`
}

func (e *Engine) tidySchedule(projectID string) string {
	if s := e.st.Setting(tidyScheduleKey + projectID); s != "" {
		return s
	}
	return "weekly"
}

// tidyCron is when a project's timetable comes round (server time): Sunday night, or the
// night of the 1st, at a minute between 01:00 and 04:59 the project's id picks, so projects
// don't all start together.
func tidyCron(projectID, schedule string) (*cronSpec, bool) {
	h := fnv.New32a()
	_, _ = h.Write([]byte(projectID))
	n := h.Sum32()
	at := fmt.Sprintf("%d %d", n%60, 1+(n/60)%4)
	spec := map[string]string{"weekly": at + " * * 0", "monthly": at + " 1 * *"}[schedule]
	if spec == "" {
		return nil, false
	}
	c, err := parseCron(spec)
	return c, err == nil
}

func (e *Engine) MemoryTidySettings(projectID string) (TidySettings, error) {
	if _, err := e.st.Project(projectID); err != nil {
		return TidySettings{}, err
	}
	s := e.tidyState(projectID)
	out := TidySettings{Schedule: e.tidySchedule(projectID), Model: e.st.Setting(tidyModelKey + projectID),
		LastRun: s.Ran, Running: e.activeTidy(projectID, s)}
	if c, ok := tidyCron(projectID, out.Schedule); ok {
		from := max(s.Since, s.Ran, s.Checked)
		if from == 0 {
			from = e.now().UnixMilli()
		}
		out.NextRun = c.next(time.UnixMilli(from)).UnixMilli()
	}
	return out, nil
}

// SetMemoryTidySettings sets a project's timetable (off, weekly, monthly) and housekeeping
// model ("" for the project's default); nil leaves one as it is.
func (e *Engine) SetMemoryTidySettings(projectID string, schedule, model *string) error {
	if _, err := e.st.Project(projectID); err != nil {
		return err
	}
	if schedule != nil {
		if _, ok := tidyCron(projectID, *schedule); !ok && *schedule != "off" {
			return fmt.Errorf("the memory tidy runs weekly, monthly or off, not %q", *schedule)
		}
	}
	if model != nil && *model != "" {
		if _, err := e.st.Model(*model); err != nil {
			return fmt.Errorf("unknown model %q", *model)
		}
	}
	if schedule != nil {
		if *schedule != e.tidySchedule(projectID) {
			e.updateTidyState(projectID, func(s *tidyState) { s.Since = e.now().UnixMilli() })
		}
		if err := e.st.SetSetting(tidyScheduleKey+projectID, *schedule); err != nil {
			return err
		}
	}
	if model != nil {
		return e.st.SetSetting(tidyModelKey+projectID, *model)
	}
	return nil
}

// tidyModel is the model a project's tidy runs on: its housekeeping model, or its default
// model ("" when neither can run an agent).
func (e *Engine) tidyModel(p *store.Project) string {
	for _, id := range []string{e.st.Setting(tidyModelKey + p.ID), p.DefaultModel} {
		if id == "" {
			continue
		}
		m, err := e.st.Model(id)
		if err != nil {
			continue
		}
		if _, err := e.st.Provider(m.ProviderID); err != nil || (m.Caps.Tools != nil && !*m.Caps.Tools) {
			continue
		}
		return id
	}
	return ""
}

// ---------- starting ----------

// ErrNoTidyModel: the project has no model a tidy could run on.
var ErrNoTidyModel = errors.New("the project has no model to tidy its memory with: pick a default or housekeeping model in its settings")

// StartMemoryTidy starts a project's memory tidy now. trigger says why (manual, schedule,
// size, writes); only one runs at a time.
func (e *Engine) StartMemoryTidy(projectID, trigger string) (*store.Thread, error) {
	p, err := e.st.Project(projectID)
	if err != nil {
		return nil, err
	}
	model := e.tidyModel(p)
	if model == "" {
		return nil, ErrNoTidyModel
	}
	if trigger != "manual" && e.planAutomationRefused(model) != nil {
		return nil, ErrNoTidyModel
	}
	l := e.lock("tidy-start:" + projectID)
	l.Lock()
	defer l.Unlock()
	if id := e.activeTidy(projectID, e.tidyState(projectID)); id != "" {
		return nil, fmt.Errorf("a memory tidy is already running (%s)", id)
	}
	if err := e.ensureMemory(projectID); err != nil {
		return nil, err
	}
	base, err := git(e.memoryDir(projectID), "rev-parse", "HEAD")
	if err != nil {
		return nil, err
	}
	main, err := e.MainThread(projectID)
	if err != nil {
		return nil, err
	}
	mem, _ := e.MemoryRead(projectID, indexFile)
	why := map[string]string{
		"manual":   "the user asked for it",
		"schedule": "it's the project's regular tidy",
		"size":     "MEMORY.md has grown past " + strconv.Itoa(tidyAutoSize) + " bytes",
		"writes":   "memory was changed " + strconv.Itoa(tidyAutoWrites) + " times since the last tidy",
	}[trigger]
	// the instructions are in its system prompt (tidyInstructions)
	task := fmt.Sprintf("Tidy the project's memory now: %s. Today is %s; MEMORY.md is %d bytes (keep it under %d). "+
		"Follow \"You are this project's memory tidy\" in your instructions: read all memory, merge duplicate facts, check the "+
		"facts against /work (correct them in place: never just drop one, archive what's history), leave every rule in RULES.md as it is "+
		"(ask the user about one that looks outdated), leave the work log alone, change memory only, "+
		"and end with switchboard_report.", why, e.now().Format("2006-01-02"), len(mem), tidyBudget)
	now := e.now()
	// it's a tidy (its tools, its base, its role) before anything can start it
	child, err := e.spawnWith(main, "memory", task, model, store.Grant{}, func(c *store.Thread) {
		e.setTidyRun(c.ID, &tidyRun{Base: base, Started: time.Now().UnixMilli(), Trigger: trigger})
	})
	if err != nil {
		return nil, err
	}
	if ok, _ := e.st.SetTitleIf(child.ID, child.Title, "Memory tidy · "+now.Format("Jan 2")); ok {
		if cur, err := e.st.Thread(child.ID); err == nil {
			child = cur
			e.Emit(cur.ProjectID, cur.ID, "thread", cur, false)
		}
	}
	e.updateTidyState(projectID, func(s *tidyState) {
		s.Ran, s.Writes, s.Active = now.UnixMilli(), 0, child.ID
		if s.Since == 0 {
			s.Since = s.Ran
		}
	})
	e.tidyRetry.Delete(projectID)
	return child, nil
}

// autoAllowed: a tidy that wasn't asked for may start (timetable on, none at work, none in
// the last day, not backing off).
func (e *Engine) autoAllowed(projectID string, s tidyState) bool {
	now := e.now()
	if e.tidySchedule(projectID) == "off" || now.UnixMilli() < s.Until {
		return false
	}
	if v, ok := e.tidyRetry.Load(projectID); ok && now.Before(v.(time.Time)) {
		return false
	}
	return (s.Ran == 0 || now.Sub(time.UnixMilli(s.Ran)) >= tidyDebounce) && e.activeTidy(projectID, s) == ""
}

// autoTidy starts a tidy that wasn't asked for, quietly: nothing happens without a model, or
// when one may not start (autoAllowed).
func (e *Engine) autoTidy(projectID, trigger string) {
	if !e.autoAllowed(projectID, e.tidyState(projectID)) {
		return
	}
	if _, err := e.StartMemoryTidy(projectID, trigger); err != nil {
		e.tidyRetry.Store(projectID, e.now().Add(tidyRetryAfter))
		if !errors.Is(err, ErrNoTidyModel) && !errors.Is(err, store.ErrNotFound) {
			log.Printf("memory tidy of %s (%s): %v", projectID, trigger, err)
		}
	}
}

// memoryWritten counts an agent's memory write (called under the memory lock) and starts a
// tidy when memory has grown or changed a lot. The user's edits and the tidy's own writes
// don't count.
func (e *Engine) memoryWritten(projectID, threadID string) {
	if threadID == "" || e.tidyRunOf(threadID) != nil {
		return
	}
	s := e.updateTidyState(projectID, func(s *tidyState) { s.Writes++ })
	trigger := ""
	if size := e.indexSize(projectID); size > max(tidyAutoSize, s.SizeFloor) {
		trigger = "size"
	} else if s.Writes >= tidyAutoWrites {
		trigger = "writes"
	}
	if trigger != "" && e.autoAllowed(projectID, s) { // (checked again there)
		e.goBG(func() { e.autoTidy(projectID, trigger) })
	}
}

// RunMemoryTidies starts each project's memory tidy when its timetable comes round, until
// ctx ends (its own sweep: independent of the user's scheduled runs).
func (e *Engine) RunMemoryTidies(ctx context.Context) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		e.tidySchedules()
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// tidySchedules starts the tidies whose timetable came round (RunMemoryTidies). One that
// isn't needed (memory unchanged since the last tidy, or empty) is skipped.
func (e *Engine) tidySchedules() {
	ps, err := e.st.Projects()
	if err != nil {
		return
	}
	now := e.now()
	for _, p := range ps {
		c, ok := tidyCron(p.ID, e.tidySchedule(p.ID))
		if !ok {
			continue
		}
		s := e.tidyState(p.ID)
		if s.Since == 0 { // first seen (a new project, or one from before): count from now
			e.updateTidyState(p.ID, func(s *tidyState) {
				if s.Since == 0 {
					s.Since = now.UnixMilli()
				}
			})
			continue
		}
		if due := c.next(time.UnixMilli(max(s.Since, s.Ran, s.Checked))); due.IsZero() || due.After(now) {
			continue
		}
		if !e.memoryNeedsTidy(p.ID, s) {
			e.updateTidyState(p.ID, func(s *tidyState) { s.Checked = now.UnixMilli() })
			continue
		}
		if v, ok := e.tidyRetry.Load(p.ID); ok && now.Before(v.(time.Time)) {
			continue
		}
		if _, err := e.StartMemoryTidy(p.ID, "schedule"); err != nil {
			if errors.Is(err, ErrNoTidyModel) { // nothing to run it on: skipped until next time
				e.updateTidyState(p.ID, func(s *tidyState) { s.Checked = now.UnixMilli() })
				continue
			}
			e.tidyRetry.Store(p.ID, now.Add(tidyRetryAfter))
			log.Printf("memory tidy of %s (schedule): %v", p.ID, err)
		}
	}
}

// memoryNeedsTidy: memory holds entries, and changed since the last tidy (none at work).
func (e *Engine) memoryNeedsTidy(projectID string, s tidyState) bool {
	if e.activeTidy(projectID, s) != "" || (s.Ran > 0 && e.now().Sub(time.UnixMilli(s.Ran)) < tidyDebounce) {
		return false
	}
	files, err := e.MemoryList(projectID)
	if err != nil {
		return false
	}
	mem, _ := e.MemoryRead(projectID, indexFile)
	if len(files) <= 1 && len(entryLines(mem)) == 0 {
		return false
	}
	head, err := git(e.memoryDir(projectID), "rev-parse", "HEAD")
	return err == nil && head != s.Head
}

// ---------- finishing ----------

// TidyResult is what a tidy did, as its memory_tidied line shows it: worked out from the
// memory's history between Before and After, not from what the tidy says.
type TidyResult struct {
	Child        string   `json:"child"`
	Added        int      `json:"added"`   // entry lines in MEMORY.md
	Removed      int      `json:"removed"` // entry lines in MEMORY.md
	NotesAdded   int      `json:"notes_added"`
	NotesRemoved int      `json:"notes_removed"`
	NotesChanged int      `json:"notes_changed"`
	RulesChanged bool     `json:"rules_changed"` // the set of rules isn't what it was (it shouldn't be)
	Questions    int      `json:"questions"`
	Changes      int      `json:"changes"` // memory commits it made
	Commits      []string `json:"commits"` // its commits, newest first (what Revert undoes)
	Before       string   `json:"before"`
	After        string   `json:"after"`
	Diff         string   `json:"diff,omitempty"`    // git diff Before..After, cut short
	Summary      string   `json:"summary,omitempty"` // its report, as it wrote it
}

const tidyDiffMax = 12000

// tidyReportMax is the tidy's report as it rides the memory_tidied line: whole, because the
// tidy's verdict list runs one line per MEMORY.md entry (~4 KB for a full one).
const tidyReportMax = 12000

// tidyChanges works out a TidyResult's counts and diff from the memory's history.
func (e *Engine) tidyChanges(projectID, before, after string, res *TidyResult) {
	d := e.memoryDir(projectID)
	if before == after || !ValidSHA(before) || !ValidSHA(after) {
		return
	}
	was, _ := git(d, "show", before+":"+indexFile)
	now, _ := git(d, "show", after+":"+indexFile)
	kept, added := addedEntries(was, now)
	res.Added, res.Removed = len(added), len(entryLines(was))-len(kept)
	wr, _ := git(d, "show", before+":"+rulesFile)
	nr, _ := git(d, "show", after+":"+rulesFile)
	res.RulesChanged = !sameSet(fileRules(wr), fileRules(nr))
	if out, err := git(d, "diff", "--no-color", "--name-status", "--no-renames", before, after, "--", "notes"); err == nil {
		for _, l := range strings.Split(out, "\n") {
			switch {
			case strings.HasPrefix(l, "A"):
				res.NotesAdded++
			case strings.HasPrefix(l, "D"):
				res.NotesRemoved++
			case strings.HasPrefix(l, "M"):
				res.NotesChanged++
			}
		}
	}
	if diff, err := git(d, "diff", "--no-color", "--no-ext-diff", "-U1", before, after); err == nil {
		if len(diff) > tidyDiffMax {
			diff = diff[:tidyDiffMax] + "\n…"
		}
		res.Diff = diff
	}
}

func sameSet(a, b []string) bool {
	as, bs := map[string]bool{}, map[string]bool{}
	for _, x := range a {
		as[x] = true
	}
	for _, x := range b {
		bs[x] = true
	}
	if len(as) != len(bs) {
		return false
	}
	for x := range as {
		if !bs[x] {
			return false
		}
	}
	return true
}

// tidyReported handles a tidy's report: instead of mail that would start a turn of the
// main chat's agent, the main chat gets a memory_tidied line, and the tidy is marked done.
// false: t isn't a tidy.
func (e *Engine) tidyReported(ctx context.Context, t *store.Thread, report string) bool {
	if !e.isTidy(t) {
		return false
	}
	e.finishTidy(t, report, false)
	e.setStatus(t, "done")
	// by itself, with its workspace's leftovers discarded: a tidy changes memory, never code
	// (whatever its checks left in /work, such as build output, is of no use)
	if _, err := e.MarkDone(ctx, t.ID, t.ID, true); err != nil {
		log.Printf("memory tidy %s: marking it done: %v", t.ID, err)
	}
	return true
}

// tidyTurnEnded finishes a tidy whose turn ended without a report (a model that forgot it).
// stop is the turn's stop reason: one that failed or was cancelled shows what it changed, if
// anything, and stays (to be looked at), without counting as a tidy.
func (e *Engine) tidyTurnEnded(id, stop string) {
	t, err := e.st.Thread(id)
	if err != nil || e.busy(id) || t.DoneBy != "" || doneRequestOf(t) != nil {
		return // (reported: already being marked done)
	}
	if r := e.tidyRunOf(id); t.Kind != "sub" || r == nil || r.Reported {
		return
	}
	if n, _ := e.st.PendingMail(id); n > 0 {
		return // more to do: it starts another turn
	}
	failed := stop != "" && stop != "end_turn"
	e.finishTidy(t, "", failed)
	if failed {
		return
	}
	ctx, cancel := context.WithTimeout(e.bgCtx, 3*time.Minute)
	defer cancel()
	if _, err := e.MarkDone(ctx, id, id, true); err != nil {
		log.Printf("memory tidy %s: marking it done: %v", id, err)
	}
}

// tidyCommits are the memory commits a chat made since base, newest first.
func (e *Engine) tidyCommits(projectID, threadID, base string) []string {
	if !ValidSHA(base) || !validChatID(threadID) {
		return nil
	}
	out, err := git(e.memoryDir(projectID), "log", "--format=%H", "--fixed-strings", "--author=<agent-"+threadID+"@switchboard.local>", base+"..HEAD")
	if err != nil || out == "" {
		return nil
	}
	return strings.Fields(out)
}

var chatIDRe = lazyRegexp(`^[A-Za-z0-9_-]{1,64}$`)

func validChatID(id string) bool { return chatIDRe.MatchString(id) }

// finishTidy tells the main chat what a tidy did since it started (or last reported), and
// notes that it's no longer at work. A repeated report with nothing new, and a failed turn
// that changed nothing, add no line.
func (e *Engine) finishTidy(t *store.Thread, report string, failed bool) {
	r := e.tidyRunOf(t.ID)
	if r == nil {
		return
	}
	head, _ := git(e.memoryDir(t.ProjectID), "rev-parse", "HEAD")
	commits := e.tidyCommits(t.ProjectID, t.ID, r.Base)
	questions := 0 // what it asked the user, counted
	if evs, err := e.st.RecentEvents(t.ID, []string{"question"}, 100); err == nil {
		for _, ev := range evs {
			if ev.TS >= r.Started {
				questions++
			}
		}
	}
	quiet := len(commits) == 0 && questions == 0 && (failed || r.Reported)
	base := r.Base
	r.Base, r.Reported, r.Started = head, r.Reported || !failed, time.Now().UnixMilli() // (events carry real time)
	e.setTidyRun(t.ID, r)
	size := e.indexSize(t.ProjectID)
	e.updateTidyState(t.ProjectID, func(s *tidyState) {
		if s.Active == t.ID {
			s.Active = ""
		}
		if failed { // (a failed tidy doesn't stand for one: the next comes as due)
			return
		}
		s.Head, s.SizeFloor = head, size
		if size > tidyBudget { // it couldn't get under budget: don't start one on its own for a while
			s.Until = e.now().Add(tidyOverBudget).UnixMilli()
		}
	})
	if quiet || t.ParentID == "" {
		return
	}
	res := TidyResult{Child: t.ID, Questions: questions, Changes: len(commits), Commits: commits, Before: base, After: head,
		Summary: clip(strings.TrimSpace(report), tidyReportMax)}
	if res.Commits == nil {
		res.Commits = []string{}
	}
	e.tidyChanges(t.ProjectID, base, head, &res)
	e.Emit(t.ProjectID, t.ParentID, "memory_tidied", res, false)
}

// ---------- revert ----------

// MemoryRevert undoes memory commits (a tidy's) with one new commit, keeping whatever else
// changed memory since. If a later change touched the same lines, nothing is reverted and
// the error says so.
func (e *Engine) MemoryRevert(projectID string, commits []string) (string, error) {
	if len(commits) == 0 {
		return "", fmt.Errorf("nothing to revert")
	}
	if len(commits) > 500 {
		return "", fmt.Errorf("too many commits")
	}
	want := map[string]bool{}
	for _, c := range commits {
		if !ValidSHA(c) {
			return "", fmt.Errorf("%q isn't a commit", cut(c, 50))
		}
		want[c] = true
	}
	if _, err := e.st.Project(projectID); err != nil {
		return "", err
	}
	l := e.lock("memory:" + projectID)
	l.Lock()
	defer l.Unlock()
	if err := e.ensureMemory(projectID); err != nil {
		return "", err
	}
	d := e.memoryDir(projectID)
	if st, err := git(d, "status", "--porcelain"); err != nil || st != "" {
		return "", fmt.Errorf("memory has changes that aren't committed; try again in a moment")
	}
	before, err := git(d, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	for _, c := range commits {
		if _, err := git(d, "merge-base", "--is-ancestor", c, "HEAD"); err != nil {
			return "", fmt.Errorf("%s isn't in this project's memory history", cut(c, 12))
		}
		if _, err := git(d, "rev-parse", "--verify", "-q", c+"^"); err != nil {
			return "", fmt.Errorf("%s started the memory: it can't be reverted", cut(c, 12))
		}
	}
	// newest first by ancestry, whatever order they came in
	order, err := git(d, "rev-list", "--topo-order", "HEAD")
	if err != nil {
		return "", err
	}
	var sorted []string
	for _, c := range strings.Fields(order) {
		if want[c] {
			sorted = append(sorted, c)
		}
	}
	if len(sorted) != len(want) {
		return "", fmt.Errorf("give each commit once, in full")
	}
	if _, err := git(d, append([]string{"revert", "--no-commit", "--no-edit"}, sorted...)...); err != nil {
		_, _ = git(d, "revert", "--abort")
		_, _ = git(d, "reset", "-q", "--hard", before) // (the memory directory is the host's alone)
		return "", fmt.Errorf("memory changed in the same places since; revert by hand (the memory view's editor)")
	}
	msg := fmt.Sprintf("Revert %d memory change(s)", len(sorted))
	after := before
	if _, err := git(d, "diff", "--cached", "--quiet"); err == nil { // nothing left to undo: done already
		_, _ = git(d, "reset", "-q", "--hard", before)
	} else {
		if _, err := git(d, "commit", "-q", "-m", msg, "--author", memAuthor("")); err != nil {
			_, _ = git(d, "reset", "-q", "--hard", before)
			return "", err
		}
		after, _ = git(d, "rev-parse", "HEAD")
		if changed, err := git(d, "diff", "-z", "--name-only", before, after); err == nil {
			for _, f := range strings.Split(changed, "\x00") {
				if f != "" {
					e.indexMemoryFile(projectID, f)
				}
			}
		}
		e.memoryChanged(projectID)
		e.Emit(projectID, "", "memory_write", map[string]string{"path": indexFile, "reason": msg, "by": "user"}, false)
	}
	// what was undone isn't done again by the next tidy (unless memory changes meanwhile)
	size := e.indexSize(projectID)
	e.updateTidyState(projectID, func(s *tidyState) { s.Head, s.SizeFloor = after, size })
	payload := map[string]any{"commits": sorted, "commit": after}
	if main, err := e.mainThreadIfAny(projectID); err == nil {
		e.Emit(projectID, main.ID, "memory_reverted", payload, false)
	} else {
		e.Emit(projectID, "", "memory_reverted", payload, false)
	}
	return after, nil
}

// mainThreadIfAny is the project's main chat, without making one.
func (e *Engine) mainThreadIfAny(projectID string) (*store.Thread, error) {
	threads, err := e.st.Threads(projectID)
	if err != nil {
		return nil, err
	}
	for i := range threads {
		if isMainChat(&threads[i]) {
			return &threads[i], nil
		}
	}
	return nil, store.ErrNotFound
}
