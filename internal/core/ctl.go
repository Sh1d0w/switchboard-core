package core

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// maxWorkingLease: the most seconds one POST /working keeps an otherwise idle container up.
const maxWorkingLease = 300

// ctlHandler serves the runner inside one chat's container. The socket itself is the
// credential: it exists only in that chat's socket directory.
func (e *Engine) ctlHandler(rt *threadRT) http.Handler {
	mux := http.NewServeMux()
	thread := func() (*store.Thread, error) { return e.threadFor(rt.id) }

	mux.HandleFunc("GET /hello", func(w http.ResponseWriter, r *http.Request) {
		t, err := thread()
		if err != nil {
			code := http.StatusNotFound
			if rt.host != "" { // a consult agent's chat deleted: its runner exits (410); the store failing for now: asked again
				code = http.StatusServiceUnavailable
				if errors.Is(err, store.ErrNotFound) {
					code = http.StatusGone
				}
			}
			http.Error(w, err.Error(), code)
			return
		}
		if rt.host != "" && t.Consult != consultWorking { // (an ended consult's runner: its mail and grant stay as its end left them)
			http.Error(w, "this consult agent has ended", http.StatusGone)
			return
		}
		_ = e.st.RequeueMail(t.ID) // a (re)started runner never confirmed what it was handed
		e.st.EndGrant(t.ID)
		if rt.host != "" { // a consult agent's runner, started in its host's container (consult.go)
			e.consultHello(t.ID)
		}
		rt.mu.Lock() // nor is it compacting (one cut short never said it ended)
		rt.compacting, rt.compactFrom = false, ""
		rt.mu.Unlock()
		// a clear still pending is done: the runner starts with no session to resume (a clear
		// still queued for it would only restart it again)
		if e.finishClearing(t.ID) {
			rt.dropControl("clear")
		}
		// its container started: the workspace is in use again (a Done request still waits)
		if t.DoneBy != "" || t.Disk == diskKept || t.Disk == diskFreed {
			if e.st.ResetThreadDisk(t.ID) == nil {
				if x, err := e.st.Thread(t.ID); err == nil {
					e.Emit(x.ProjectID, x.ID, "thread", x, false)
				}
			}
		}
		if t.Status == "starting" {
			e.setStatus(t, "idle")
		}
		// brief lets the runner continue from a summary if the agent session can't be restored;
		// files are what the user sent so far, for a fresh workspace (after a move, or a
		// finished chat's cleanup) to have them again.
		sent, _ := e.st.SentFiles(t.ID)
		writeJSON(w, 200, map[string]any{"thread_id": t.ID, "kind": t.Kind, "session_id": t.SessionID, "brief": e.handoffBrief(t.ID),
			"files": promptFiles(sent)})
	})

	// POST /setup-failed: a repository of the chat has no checkout: the start fails (setupfailed.go).
	mux.HandleFunc("POST /setup-failed", func(w http.ResponseWriter, r *http.Request) {
		var f setupFailure
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&f); err != nil || len(f.Failed) == 0 {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if rt.host != "" || rt.prepared.Load() { // (a consult agent prepares no workspace)
			http.Error(w, "no workspace is being prepared", http.StatusConflict)
			return
		}
		if f.Failed = e.ownFailures(rt.id, f.Failed); len(f.Failed) == 0 {
			http.Error(w, "none of the project's repositories", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		e.goBG(func() { e.setupFailed(rt, f) }) // (it stops the container that is asking)
	})

	// GET /brief: a summary of the transcript, for continuing when the agent's session is lost.
	mux.HandleFunc("GET /brief", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]string{"brief": e.handoffBrief(rt.id)})
	})

	// GET /next?idle=1 long-polls for work. Control commands always; mail only when idle.
	mux.HandleFunc("GET /next", func(w http.ResponseWriter, r *http.Request) {
		idle := r.URL.Query().Get("idle") == "1"
		t0, err := thread()
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		rt.mu.Lock()
		rt.busy = !idle
		rt.mu.Unlock()
		e.vmTurn(rt.hostID()) // (its Docker's idle rule)
		if idle {
			// A runner asking for work between turns holds no message: one still in flight was
			// taken for a prompt it never got (a restart, a dropped answer), or it would have
			// started its turn and confirmed it (run_started goes out before it asks again).
			_ = e.st.RequeueMail(rt.id)
		}
		deadline := time.After(25 * time.Second)
		for {
			ch := rt.wait()
			if c, ok := rt.popControl(); ok {
				if r.Context().Err() != nil { // its caller is gone (the turn ended): it waits for the next (as a machine's withdrawn call: undeliveredCall)
					rt.push(c)
					return
				}
				writeJSON(w, 200, c)
				return
			}
			if idle && !e.renewRunner(rt) { // (an older runner: its container is restarted for the mail first)
				// The turn starts from the remote's latest commits (at most one fetch a minute),
				// refreshed before any mail is taken so nothing is stranded if this request dies.
				// (A lean chat has no checkout to refresh.)
				if n, _ := e.st.PendingMail(rt.id); n > 0 && !leanChat(t0) && rt.host == "" { // (a consult works in its host's checkout)
					if p, err := e.st.Project(t0.ProjectID); err == nil {
						ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
						e.refreshUpstream(ctx, p, rt.id)
						cancel()
					}
					if r.Context().Err() != nil {
						return
					}
				}
				var mails, left []store.Mail
				if n, _ := e.st.StartingMail(rt.id); n > 0 { // (notes alone wait for a turn something else starts)
					if cur, err := thread(); err == nil && (e.maybeRefresh(rt, cur) || !e.refreshRestarted(rt, cur)) {
						continue // (the restart goes first; the mail waits for the fresh session)
					}
					// as much as one prompt should carry (the compaction reserve counts on a step
					// growing the conversation by about one tool result): the rest waits, listed
					if mails, left, err = e.st.TakeMailBudget(rt.id, promptMailCount, promptMailMax, true); err != nil {
						http.Error(w, err.Error(), 500)
						return
					}
					for i := range mails {
						mails[i] = promptTrimMail(mails[i])
					}
				}
				if len(mails) > 0 {
					ids := make([]int64, len(mails))
					for i, m := range mails {
						ids[i] = m.ID
					}
					e.unlockInvokedSkills(t0, mails) // (before the runner syncs its tool list for this prompt: runner/toolsync.ts)
					files, shown := e.mailFiles(t0, mails, true)
					rt.userStarts(mails)
					rt.mu.Lock()
					rt.handed = true // (a message sent before its turn starts waits for it: putUserMail)
					rt.mu.Unlock()
					text := e.formatMail(markOwnWords(mails), shown)
					if note := rt.readWholeNote(mails); note != "" {
						text = note + "\n\n" + text
					}
					notice, listed := e.newMailNotice(t0, left, noticeLeftOver).text(noticeMaxEntries)
					rt.setPromptNoticed(listed)
					if notice != "" {
						text += "\n\n" + notice
					}
					writeJSON(w, 200, Command{Type: "prompt", Text: e.turnPrompt(t0, mails, text), MailIDs: ids, Files: files})
					return
				}
			}
			select {
			case <-ch:
			case <-deadline:
				w.WriteHeader(http.StatusNoContent)
				return
			case <-r.Context().Done():
				return
			}
		}
	})

	// POST /published: the tips the runner just published to its branch, per repository
	// (base.go: the branch must keep containing them).
	mux.HandleFunc("POST /published", func(w http.ResponseWriter, r *http.Request) {
		t, err := thread()
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		var req struct {
			Tips map[string]string `json:"tips"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		e.published(t, req.Tips)
		w.WriteHeader(http.StatusNoContent)
	})

	// POST /branch: what the chat's branch holds as its turn ends (stages.go).
	mux.HandleFunc("POST /branch", func(w http.ResponseWriter, r *http.Request) {
		t, err := thread()
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		var req struct {
			Committed map[string]any `json:"committed"`
			Left      bool           `json:"left"` // something isn't
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<20)).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if err := e.stagesTold(t, req.Committed, req.Left); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("POST /events", func(w http.ResponseWriter, r *http.Request) {
		t, err := thread()
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		var evs []struct {
			Type      string          `json:"type"`
			Payload   json.RawMessage `json:"payload"`
			Ephemeral bool            `json:"ephemeral"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&evs); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// The batch's events are stored in one transaction and published after it (emitBatch).
		// An event that needs nothing but its Emit (plainRunnerEvents) is queued as it is; before
		// any other, what's queued goes first (its handling may emit, write or read the chat's
		// events), and the chat is read again (an earlier event may have changed it).
		var out emitBatch
		defer e.flushEmits(&out)
		for i, ev := range evs {
			if !runnerEventTypes[ev.Type] {
				continue
			}
			if !plainRunnerEvents[ev.Type] {
				e.flushEmits(&out)
				if i > 0 {
					if cur, err := thread(); err == nil {
						t = cur
					}
				}
			}
			if ev.Type == "tool_call" { // (a call's end, sent again or not, ends it as a running command: runcmd.go)
				e.trackRunner(rt, ev.Type, ev.Payload)
			}
			if e.replayedCall(rt, t, ev.Type, ev.Payload) { // (history OpenCode sent again: replayed.go)
				continue
			}
			if (ev.Type == "assistant_delta" || ev.Type == "assistant_text") && rt.inNoteTurn() {
				// The turn the note about the user's open questions started (askclose.go) is for
				// closing them, and the user has their answer already: what the agent writes in
				// it stays in its own context, and is neither stored nor sent to the apps.
				continue
			}
			switch ev.Type { // the command at work and the turn's error (runcmd.go)
			case "run_started", "run_finished", "error", "tool_progress":
				ev.Payload = e.trackRunner(rt, ev.Type, ev.Payload)
			}
			if ev.Type == "error" && agentError(ev.Payload) && rt.isBusy() && (e.planStopOfChat(t.ID) != nil || e.modelFailedFresh(t.ID) && !isConsult(t) && !e.isTidy(t)) {
				// the runner's "agent error" for a model that couldn't be reached: held back, as
				// the chat's wait says it once (modelwait.go); shown after all should it not wait.
				// Its other errors ("branch not published") show as they come. The same for a
				// request the ChatGPT plan refused, whose own row comes at the turn's end (planstop.go).
				rt.mu.Lock()
				held := rt.heldError == nil
				if held {
					rt.heldError = ev.Payload
				}
				rt.mu.Unlock()
				if held {
					continue
				}
			}
			var run struct {
				Compact bool `json:"compact"` // the runner's compaction turn (contextactions.go)
			}
			if ev.Type == "run_started" || ev.Type == "run_finished" {
				_ = json.Unmarshal(ev.Payload, &run)
			}
			switch {
			case run.Compact && ev.Type == "run_started":
				// Working (the apps show it; Stop leaves it stopped after), and nothing else a turn does:
				// no mail taken, no grant, no reminders.
				rt.mu.Lock()
				rt.compacting, rt.lastWork = true, time.Now()
				if t.Status != "running" && t.Status != "starting" {
					rt.compactFrom = t.Status
				}
				rt.mu.Unlock()
				e.setStatus(t, "running")
				e.Emit(t.ProjectID, t.ID, ev.Type, ev.Payload, ev.Ephemeral)
				continue
			case run.Compact && ev.Type == "run_finished":
				rt.mu.Lock()
				from := rt.compactFrom
				rt.compacting, rt.compactFrom, rt.lastWork = false, "", time.Now()
				held := rt.heldError
				rt.heldError = nil
				rt.mu.Unlock()
				if stop := e.takePlanStop(t.ID); stop != nil { // (OpenCode ends a refused compaction without an error)
					held = json.RawMessage(jsonString(stop))
				}
				if held != nil { // (a compaction doesn't wait for its model: its error shows)
					e.Emit(t.ProjectID, t.ID, "error", held, false)
				}
				if t.Status == "running" { // (stopped meanwhile: it stays so)
					e.setStatus(t, cmp.Or(from, "idle"))
				}
				e.Emit(t.ProjectID, t.ID, ev.Type, ev.Payload, ev.Ephemeral)
				continue
			case ev.Type == "runner" && runnerState(ev.Payload) == "cleared": // the agent's session was started afresh (ClearContext)
				e.finishClearing(t.ID) // (a second ack writes nothing)
				continue
			}
			switch ev.Type {
			case "run_started":
				var p struct {
					MailIDs []int64 `json:"mail_ids"`
				}
				_ = json.Unmarshal(ev.Payload, &p)
				rt.mu.Lock() // busy first: confirmed mail no longer counts as waiting
				rt.busy, rt.lastWork, rt.afterTurn = true, time.Now(), ""
				rt.interrupting, rt.handed = false, false // (a Send now is over once a turn starts)
				rt.turn++
				// (a new turn: what its prompt listed is pointed at; other mail left waiting is again)
				rt.longNotified, rt.promptNoticed = rt.promptNoticed, nil
				rt.reportRefused = "" // (a refusal from an earlier turn isn't this one's)
				rt.noteTurn = e.questionNoteMail(t.ID, p.MailIDs)
				rt.mu.Unlock()
				if t.Status == "stopped" && len(p.MailIDs) > 0 && !e.anyInFlight(p.MailIDs) {
					// Stopped while its messages were being handed over: Stop took them back, so
					// the turn they'd start is cancelled, and the chat stays stopped.
					rt.push(Command{Type: "cancel"})
					continue
				}
				// The turn's permission is exactly what the messages that started it granted.
				_, _ = e.st.ConfirmMail(t.ID, p.MailIDs)
				ev.Payload = withQueued(ev.Payload, e.st, t.ID) // (the apps: the bubbles still "Queued" after it took its messages)
				if len(p.MailIDs) > 0 {                         // (its prompt carried the refresh brief: refresh.go)
					e.refreshDone(t.ID)
				}
				e.setStatus(t, "running")
				e.turnStarted(t.ID) // (it no longer waits for its model: modelwait.go)
				// new work: unsaved work found before, or the user's choice to discard what
				// was there, says nothing about it
				if ok, _ := e.st.ForgetDiskOnTurn(t.ID); ok {
					if cur, err := thread(); err == nil {
						e.Emit(cur.ProjectID, cur.ID, "thread", cur, false)
					}
				}
			case "run_finished":
				// (before it ends with the turn; an answer to its question alone still tells the
				// coordinator how it ended; the turn-end note about the user's message counts as
				// that message's turn: askclose.go)
				userTurn := e.st.Grant(t.ID).Wrote || e.questionNoteTurn(t.ID)
				e.st.EndGrant(t.ID) // a message's permission lasts for the turn it started
				var fin struct {
					StopReason string `json:"stop_reason"`
				}
				_ = json.Unmarshal(ev.Payload, &fin)
				// the user's Send now ended it: their messages start the next turn (and while they
				// wait, nothing ended silently and nothing is to be resumed)
				interrupted := rt.endInterrupt()
				if n, _ := e.st.PendingMail(t.ID); interrupted && n == 0 { // (Stop took them meanwhile)
					interrupted = false
				}
				rt.mu.Lock()
				rt.busy, rt.lastWork, rt.noteTurn = false, time.Now(), false
				after := rt.afterTurn
				rt.afterTurn = ""
				turnError, held := rt.turnError, rt.heldError
				rt.heldError = nil
				rt.mu.Unlock()
				// a turn that failed (not one the user's Send now ended): an error the apps show,
				// and its coordinator is told why; or, when its model couldn't be reached, it
				// waits for the model and carries on by itself (modelwait.go)
				failed := fin.StopReason == "error" && !interrupted
				if !failed {
					turnError = ""
				} else if turnError == "" {
					turnError = "its turn ended in an error"
				}
				e.releaseHeld(t.ID) // (what it told its coordinator mid-turn starts the coordinator's turn now)
				cur, err := thread()
				parked := err == nil && after == "" && cur.Status == "running" && failed && e.parkForModel(cur)
				if stop := e.takePlanStop(t.ID); stop != nil && failed && !parked {
					e.Emit(t.ProjectID, t.ID, "error", stop, false)
					turnError, held = stop.Message, nil
				}
				if !parked && held != nil { // (it doesn't wait after all: its error shows as it came)
					e.Emit(t.ProjectID, t.ID, "error", held, false)
				}
				if err == nil && after != "" && cur.Status == "running" {
					e.setStatus(cur, after) // it reported during the turn (reportStatus)
				} else if parked {
					// it waits for its model: nothing ended silently, its coordinator isn't told
					// (it carries on by itself, and the coordinator usually waits on the same model)
				} else if err == nil && cur.Status == "running" {
					if failed {
						e.setStatus(cur, "error")
					} else {
						e.setStatus(cur, "idle")
					}
					rt.mu.Lock()
					told := rt.toldParent
					rt.mu.Unlock()
					e.backToArchive(cur, userTurn, told)
					e.finishMerged(cur) // (its request was merged while it worked: pulls.go)
					// a reply that was only a tool call, as text, is resumed (textcall.go): first, so
					// its coordinator isn't also told it ended silently
					if !interrupted { // (the user redirected it: nothing ended silently, nothing to resume)
						e.textCallEnded(cur, fin.StopReason)
						e.toolDenialEnded(cur, fin.StopReason) // (it said it lacks a tool it has: tooldenial.go)
						if !stageEndHandled(cur, fin.StopReason) {
							e.endedSilently(rt, cur, userTurn, turnError)
						}
					}
				}
				// a consult agent ends after its report's turn; the chat that asked one is
				// reminded of a report it hasn't acknowledged, and starts one it didn't hand
				// over to (consult.go)
				if cur, err := thread(); err == nil {
					e.consultTurnEnded(cur, fin.StopReason)
					if !interrupted {
						e.goBG(func() {
							e.handoverTurnEnded(cur)
							if c2, err := e.st.Thread(cur.ID); err == nil {
								e.consultAckCheck(c2, fin.StopReason)
							}
						})
					}
				}
				// marked done during the turn: freed now that its branch is published (in
				// the background: freeing it closes this server)
				e.goBG(func() { e.finishDone(t.ID) })
				if cur, err := thread(); err == nil {
					e.deviceTurnEnded(cur)  // (its Android device: the quiet rule counts from now; a reminder if it still runs, devicequiet.go)
					e.browserTurnEnded(cur) // (its browser: likewise, browser.go)
				}
				e.goBG(func() { e.tidyTurnEnded(t.ID, fin.StopReason) }) // a memory tidy that ended without reporting
				e.goBG(func() {                                          // a plain chat that ended with its todo list open (todoend.go)
					if cur, err := e.st.Thread(t.ID); err == nil && !interrupted {
						// (first: questions the user's message may have answered, askclose.go; its
						// note holds the todo reminders back until the turn it starts ends)
						if e.questionsLeftOpen(cur, fin.StopReason) {
							return
						}
						e.leadTodosLeftOpen(cur, fin.StopReason) // (a coordinator the user's changes woke: leadnote.go; first, so a plain chat isn't reminded twice)
						e.todosLeftOpen(cur, fin.StopReason)
						e.todosIgnored(cur, fin.StopReason) // (facts a coordinator was shown: todocheck.go)
					}
				})
			case "session":
				var p struct {
					ID string `json:"id"`
				}
				_ = json.Unmarshal(ev.Payload, &p)
				_ = e.st.SetThreadField(t.ID, "session_id", p.ID)
				continue
			case "todo_update": // stored, and shown in every app, so kept to a sane size
				var p struct {
					Items []todoItem `json:"items"`
				}
				if json.Unmarshal(ev.Payload, &p) != nil {
					continue
				}
				p.Items = capTodos(p.Items)
				lists := e.lock("todos:" + t.ID)
				lists.Lock()
				e.keepTicks(t, p.Items)
				items, _ := json.Marshal(p.Items)
				prev, _ := e.st.Todos(t.ID)
				same := bytes.Equal(prev, items)
				if !same {
					_ = e.st.SetTodos(t.ID, items)
				}
				lists.Unlock()
				if same { // (the same list again: OpenCode sends it as a plan too, after the todo call)
					continue
				}
				ev.Payload, _ = json.Marshal(p)
				e.advisorWatch(rt, t, ev.Type, ev.Payload, prev)
				e.watchTodos(rt, t, ev.Type, ev.Payload) // (a list standing still, todowatch.go)
			}
			if ev.Type == "run_started" || ev.Type == "tool_call" {
				e.advisorWatch(rt, t, ev.Type, ev.Payload, nil) // (a reminder to consult, advisor.go)
				e.loopWatch(rt, t, ev.Type, ev.Payload)         // (a turn going round in circles, loopguard.go)
			}
			if ev.Type == "run_started" {
				rt.armReply() // (after loopWatch reset the turn: the user's message that started it wants a line back)
			}
			if ev.Type == "tool_call" {
				e.watchTodos(rt, t, ev.Type, ev.Payload) // (after loopWatch: a turn it reset starts afresh)
			}
			if ev.Type == "reasoning" || ev.Type == "assistant_text" {
				e.loopWatch(rt, t, ev.Type, ev.Payload) // (the progress watchdog's quiet count, progress.go)
			}
			if ev.Type == "assistant_text" || ev.Type == "tool_call" {
				e.watchReply(rt, ev.Type, ev.Payload) // (the user's message mid-turn, answered: replywatch.go)
			}
			if ev.Type == "run_started" || ev.Type == "assistant_text" {
				rt.mu.Lock()
				rt.spoke = ev.Type == "assistant_text"
				if ev.Type == "run_started" {
					rt.toldParent = false
				}
				rt.mu.Unlock()
			}
			if ev.Type == "run_started" {
				rt.prepared.Store(true) // (a runner from before this server's start said "ready" to the last one)
			}
			if ev.Type == "runner" && runnerState(ev.Payload) == "ready" {
				rt.prepared.Store(true)
				e.cloneRetried.Delete(t.ID)
				var show bool
				if ev.Payload, show = withStartSpan(t.ID, ev.Payload); !show {
					continue
				}
			}
			e.queueEmit(&out, t.ProjectID, t.ID, ev.Type, ev.Payload, ev.Ephemeral)
		}
		e.flushEmits(&out) // (stored before the runner hears it was: a flush waits for this)
		w.WriteHeader(http.StatusNoContent)
	})

	// Messages that arrived during the turn, for the agent's plugin to hand over after a tool
	// call (so a busy agent hears from the user or other agents without waiting to finish).
	// The start hook has read the start secrets: they go (mounted read-only, the runner can't
	// remove them). A machine's chats have theirs removed by the machine (machine/chats.go).
	mux.HandleFunc("POST /secrets-read", func(w http.ResponseWriter, r *http.Request) {
		if rt.machine == store.LocalMachine {
			EmptyDir(filepath.Join(e.cfg.RunDir, "s", rt.id))
		}
		w.WriteHeader(http.StatusNoContent)
	})

	// POST /working {"seconds": n}: the runner works on a job that outlives its turn (a video's
	// render, detached so the model's turn can end): the container isn't stopped as idle for
	// the next n seconds (10 to 300; the runner says it again while the job runs, so a job
	// that died holds the container a few minutes at most), and its idle time counts from
	// the last such call.
	mux.HandleFunc("POST /working", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Seconds int `json:"seconds"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if _, err := thread(); err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		now := time.Now()
		rt.mu.Lock()
		rt.working, rt.lastWork = now.Add(time.Duration(min(max(req.Seconds, 10), maxWorkingLease))*time.Second), now
		rt.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})

	// POST /consult-state: the host's runner on a consult agent's runner it started in this
	// container (consult.go): refused (memory), exited by itself, or ended (consult_end).
	mux.HandleFunc("POST /consult-state", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Consult string `json:"consult"`
			State   string `json:"state"`
			Error   string `json:"error"`
			Left    int    `json:"left"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil || !consultIDRe.MatchString(req.Consult) {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if rt.host != "" { // (a consult's own runner starts none)
			http.Error(w, "not a host", http.StatusForbidden)
			return
		}
		e.consultState(rt, req.Consult, req.State, req.Error, req.Left)
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("POST /interject", func(w http.ResponseWriter, r *http.Request) {
		t, err := thread()
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		rt.mu.Lock()
		busy := rt.busy
		rt.mu.Unlock()
		if !busy { // between turns, messages start the next turn as usual
			writeJSON(w, 200, map[string]string{"text": ""})
			return
		}
		// room (bytes/lines) the tool result leaves for what is appended (the plugin measures it:
		// runner/opencode-plugin/index.ts); the whole cap for an older runner. What's handed over
		// is budgeted inside it, then the answer is measured against it: OpenCode cuts a result
		// over its cap after the plugin, and mail marked delivered must never be what's cut.
		room, roomLines := toolOutputMaxBytes, toolOutputMaxLines
		q := r.URL.Query()
		if v := q.Get("room"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				http.Error(w, "room must be a non-negative number", http.StatusBadRequest)
				return
			}
			room = n
		}
		if v := q.Get("lines"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				http.Error(w, "lines must be a non-negative number", http.StatusBadRequest)
				return
			}
			roomLines = n
		}
		nudgeBytes, nudgeLines := rt.nudgeSize()
		mailBytes := min(inlineMailTotal, room-(interjectReserve+nudgeBytes+noticeMaxBytes))
		mailLines := min(inlineMailLines, roomLines-(interjectReserveLines+nudgeLines))
		var mails, deferred []store.Mail
		if mailBytes >= interjectMinMail && mailLines >= interjectMinLines { // (else mail waits for a result with room, or the next turn)
			mails, deferred, err = e.handOverBudget(rt, t.ID, mailBytes, mailLines) // (none after a Send now: interrupt.go)
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
		}
		ij := e.interjectAnswer(rt, t, mails, rt.unnotifiedLong(noticeWorthy(deferred)), room, roomLines, true)
		if r.Context().Err() != nil { // the plugin gave up waiting (its timeout): nothing is handed over, nothing pointed at
			if len(ij.mails) > 0 {
				ids := make([]int64, len(ij.mails))
				for i, m := range ij.mails {
					ids[i] = m.ID
				}
				_ = e.st.UndeliverMail(t.ID, ids)
			}
			return
		}
		warnPending := rt.hasWarnPending()
		if ij.nudge != "" && !rt.takeNudgeIf(ij.nudge) { // (it grew since it was measured: it goes whole with a later answer)
			ij = e.interjectAnswer(rt, t, ij.mails, ij.long, room, roomLines, false)
			warnPending = rt.hasWarnPending()
		}
		if ij.nudge == "" {
			rt.nudgeWithheld() // (one pending had no room in this answer)
		}
		mails = ij.mails
		e.unlockInvokedSkills(t, mails) // (a /name mid-turn: listed at the next skill call, as its note says)
		readState := rt.readStateOf(mails)
		if len(mails) > 0 {
			rt.forgetRead(mails)
		}
		ids := make([]int64, len(mails))
		for i, m := range mails {
			ids[i] = m.ID
		}
		rt.markLongNotified(ij.listed)
		if len(mails) > 0 {
			kinds := make([]string, len(mails))
			for i, m := range mails {
				kinds[i] = m.Kind
			}
			// (kinds: the apps say so when it was the user's own message)
			e.Emit(t.ProjectID, t.ID, "interjected", map[string]any{"mail_ids": ids, "kinds": kinds, "events": userEvents(mails)}, true)
			rt.userInterjected(mails) // (a line back is due: replywatch.go)
			rt.moreWorkMidTurn(t, mails)
		}
		files, _ := e.mailFiles(t, mails, false) // a tool's result carries text only
		// "workspace": the advisor waits for the workspace's uncommitted changes (loopguard.go);
		// mail_ids: what this answer hands over (a machine's withdrawn call gives them back: undeliveredCall)
		resp := map[string]any{"text": ij.text, "files": files, "workspace": rt.takeWorkRequest(), "mail_ids": nonNilEvents(ids)}
		if len(ij.listed) > 0 { // (a withdrawn machine call resumes them)
			listed := make([]int64, len(ij.listed))
			for i, m := range ij.listed {
				listed[i] = m.ID
			}
			resp["listed_ids"] = listed
		}
		if len(readState) > 0 {
			resp["read_state"] = readState
		}
		if ij.nudge != "" {
			resp["nudge"] = ij.nudge
			if warnPending {
				resp["warn_pending"] = true
			}
		}
		writeJSON(w, 200, resp)
	})

	// The workspace's uncommitted changes, which the runner sends when /interject asked for them.
	mux.HandleFunc("POST /workspace", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Text string `json:"text"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		rt.putWork(req.Text)
		w.WriteHeader(http.StatusNoContent)
	})

	// GET /attachments/{sha}: a file the user sent this chat, for the runner to put in /work.
	mux.HandleFunc("GET /attachments/{sha}", func(w http.ResponseWriter, r *http.Request) {
		e.serveAttachment(w, r, rt.id, r.PathValue("sha"))
	})

	// PUT /blob?name=: a file out of the container (a video's renders, a file to attach),
	// streamed: held for the call that names it (blobstream.go).
	mux.HandleFunc("PUT /blob", func(w http.ResponseWriter, r *http.Request) {
		e.putBlobRoute(w, r, rt.id)
	})
	// GET /blob/{sha}: a file one of the project's videos names, back into the container.
	mux.HandleFunc("GET /blob/{sha}", func(w http.ResponseWriter, r *http.Request) {
		t, err := thread()
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		e.serveVideoBlob(w, r, t, r.PathValue("sha"))
	})

	// Whether a message waits for the chat: wait_for (runner/waitfor.ts) stops waiting for it,
	// so the plugin hands it over with the result.
	mux.HandleFunc("GET /pending", func(w http.ResponseWriter, r *http.Request) {
		t, err := thread()
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		n, _ := e.st.PendingMail(t.ID)
		writeJSON(w, 200, map[string]int{"n": n})
	})

	mux.HandleFunc("GET /tools", func(w http.ResponseWriter, r *http.Request) {
		t, err := thread()
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		writeJSON(w, 200, e.toolsFor(t))
	})

	mux.HandleFunc("POST /tool", func(w http.ResponseWriter, r *http.Request) {
		t, err := thread()
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		var req struct {
			Name string          `json:"name"`
			Args json.RawMessage `json:"args"`
		}
		// an older runner's attachments arrive base64-encoded (50 MB: ~67 MB); a newer one's
		// files come by PUT /blob
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 80<<20)).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var files []PromptFile // files in the messages a tool hands over, for the runner to write
		var save *fileToSave   // (artifact_read's save)
		// (the runner's file I/O first: video.go)
		idle := false
		out, done, err := e.runnerTool(t, req.Name, req.Args)
		if !done {
			out, err = e.callTool(withFileToSave(withIdle(withFiles(r.Context(), &files), &idle), &save), rt, t, req.Name, req.Args)
		}
		if err != nil {
			writeJSON(w, 200, map[string]any{"text": "Error: " + err.Error(), "is_error": true})
			return
		}
		resp := map[string]any{"text": out, "files": files}
		if idle {
			resp["idle"] = true
		}
		if save != nil {
			resp["save"] = save
		}
		if req.Name == "project_bootstrap" { // (the runner leaves it as a file to edit: /work/.scratch/bootstrap.sh)
			if p, err := e.st.Project(t.ProjectID); err == nil {
				resp["bootstrap"] = p.Bootstrap
			}
		}
		writeJSON(w, 200, resp)
	})

	// Permission requests from the harness. Auto mode: allow (the container is the sandbox).
	mux.HandleFunc("POST /permission", func(w http.ResponseWriter, r *http.Request) {
		t, err := thread()
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		var req map[string]any
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req)
		writeJSON(w, 200, map[string]bool{"allow": e.askPermission(r.Context(), t, req)})
	})
	return mux
}

// Event types a runner may emit. Anything else is dropped.
// plainRunnerEvents: the runner's events whose handling is their Emit and in-memory watches
// alone (no store write, no event of the server's own, no read of the chat's events): they
// wait in the batch's queue (ctl.go POST /events).
var plainRunnerEvents = map[string]bool{
	"assistant_delta": true, "reasoning_delta": true, "tool_progress": true,
	"assistant_text": true, "reasoning": true, "start_hook": true, "error": true,
}

var runnerEventTypes = map[string]bool{
	"run_started": true, "run_finished": true, "assistant_delta": true, "assistant_text": true,
	"reasoning_delta": true, "reasoning": true, "tool_progress": true, "tool_call": true,
	"todo_update": true, "session": true, "start_hook": true, "error": true, "runner": true,
}

// The room an /interject answer leaves for mail: interjectReserve (and lines) for what isn't
// mail (its frames, the reply instructions; the recall, question and todo notes are measured
// with the rest and shed when they don't fit), and the least mail budget worth a handover.
// interjectSlack stays free for the plugin's own line when it can't save a file.
const (
	interjectReserve      = 1024
	interjectReserveLines = 160
	interjectMinMail      = 512
	interjectMinLines     = 20
	interjectSlack        = 128
)

// interjected is an /interject answer: its text, the mail it hands over, the mail its
// notice points at, and the nudge it carries (taken only once the answer goes: takeNudgeIf).
type interjected struct {
	text   string
	mails  []store.Mail
	long   []store.Mail // (the notice's candidates)
	listed []store.Mail
	nudge  string
}

// interjectAnswer builds what /interject appends to a tool's result and fits it to the room
// the plugin measured (bytes, lines): when it doesn't fit, the notice lists fewer messages
// (those unlisted are pointed at by a later one), then the notes go (the reminders come
// again), then the nudge waits for a later answer, and as a last resort (budgeted mail
// always fits) the last messages handed over go back to waiting.
func (e *Engine) interjectAnswer(rt *threadRT, t *store.Thread, mails, long []store.Mail, room, roomLines int, withNudge bool) interjected {
	notice := e.newMailNotice(t, long, noticeNextTurn)
	nudge := ""
	if withNudge {
		nudge = rt.peekNudge()
	}
	fits := func(s string) bool {
		return len(s)+interjectSlack <= room && store.MailLines(s) <= roomLines
	}
	for {
		marked := interjectMarked(mails)
		notes := ""
		readNote, midTurn := "", ""
		if len(mails) > 0 { // (once per set of mail: recall remembers what it gave)
			notes = e.recallNoteFor(marked) + e.questionNoteFor(marked)
			readNote = rt.readNoteFor(mails)
			midTurn = skillsMidTurnNote(e.invokedSkills(t, mails))
		}
		build := func(entries int, withNotes bool, nudge string) (string, []store.Mail) {
			text := ""
			if len(mails) > 0 {
				n := ""
				if withNotes {
					n = notes
				}
				text = e.interjectionWith(marked, n)
			}
			if readNote != "" {
				if text != "" {
					text = readNote + "\n\n" + text
				} else {
					text = readNote
				}
			}
			nt, listed := notice.text(entries)
			if nt != "" {
				text = strings.TrimLeft(text+"\n\n"+nt, "\n")
			}
			if text != "" && withNotes {
				text += e.followUpTodoNote(t, mails)
			}
			if text != "" && midTurn != "" {
				text += "\n\n" + midTurn
			}
			if nudge != "" { // a reminder to consult the advisor, the loop guard's warning (advisor.go)
				text = strings.TrimLeft(text+"\n\n"+nudge, "\n")
			}
			if text != "" { // (in a frame a tool's output can't imitate: notekey.go)
				text = e.noteFrame(t.ID, text)
			}
			return text, listed
		}
		nudges := []string{nudge}
		if nudge != "" {
			nudges = append(nudges, "")
		}
		for _, n := range nudges {
			for _, withNotes := range []bool{true, false} {
				for entries := noticeMaxEntries; ; entries /= 2 {
					if text, listed := build(entries, withNotes, n); fits(text) {
						return interjected{text: text, mails: mails, long: long, listed: listed, nudge: n}
					}
					if entries == 0 || notice == nil {
						break
					}
				}
			}
		}
		if len(mails) == 0 { // (nothing fits a room this small: nothing goes)
			return interjected{long: long}
		}
		last := mails[len(mails)-1]
		_ = e.st.UndeliverMail(t.ID, []int64{last.ID})
		mails = mails[:len(mails)-1]
	}
}

// interjectMarked: the user's own words marked as theirs (interjectionWith's).
func interjectMarked(mails []store.Mail) []store.Mail {
	marked := make([]store.Mail, len(mails))
	for i, m := range mails {
		marked[i] = m
		if m.Kind == "user" {
			marked[i].Body = "[The user wrote this to you in this chat, just now]\n" + m.Body
		}
	}
	return marked
}

// interjectionWith: what a chat's messages look like when they arrive in the middle of its
// turn (appended to a tool's result by the agent's plugin, runner/opencode-plugin/index.ts),
// for mail already marked (interjectMarked), with the notes that go with it (recall, open
// questions: formatMail's, which interjectAnswer reads once).
//
// The user's own words are marked as theirs: in a tool's result, among Switchboard's notes,
// unmarked they read as one more note. A small model 360 calls into a turn took "maybe consult
// advisor?" that way, answered nothing and never consulted (it had let seven todo reminders
// pass the same way). Each gets a line back before the agent's next call: the user sees it
// read their message.
func (e *Engine) interjectionWith(marked []store.Mail, notes string) string {
	user, relayed := false, false
	for _, m := range marked {
		relayed = relayed || m.Kind == store.RelayMail
		user = user || m.Kind == "user"
	}
	reply := "if one asks you something, answer it before carrying on: the user in your reply (they read this chat), an agent with switchboard_send_message."
	if user {
		reply = "The user's message comes first: before your next tool call, reply to them in a line or two of text in this chat: " +
			"answer it, or say what you'll do about it (and do it: change course if they ask you to). Don't go on as if it hadn't come. " +
			"An agent's message that asks you something gets its answer with switchboard_send_message."
	}
	if slices.ContainsFunc(marked, func(m store.Mail) bool { return m.Kind == store.OperatorMail }) {
		reply += " Operator's message is answered in your reply too, in this chat."
	}
	if relayed {
		reply += " Words relayed from an agent's chat need no answer: that agent has them."
	}
	return "\n\n<messages-while-you-work>\n" + e.formatMailOnly(marked, nil) + notes + "\n</messages-while-you-work>\n" +
		"These arrived while you were working. Take them into account from now on; " + reply
}

// ownWordsMark leads the user's own message to a chat when a turn starts with it among other
// messages (markOwnWords).
const ownWordsMark = "[The user wrote this to you in this chat]\n"

// markOwnWords marks the user's own messages in a turn's mail when the turn also holds
// anything else (a relay, a note, an agent's message); alone, a message is plainly theirs and
// goes as it is. Unmarked after a relay, the user's question read as one more line of it: a
// coordinator was asked "can you create skills?" right after a relay of "how is it going is
// it stuck?" from a helper's chat, took both for words said to the helper, forwarded the
// question to that helper and answered the user about its progress instead. Mid-turn
// messages (interjection) and wait_for_messages (waitResult) mark them their own way.
func markOwnWords(mails []store.Mail) []store.Mail {
	if !slices.ContainsFunc(mails, func(m store.Mail) bool { return m.Kind != "user" }) {
		return mails
	}
	out := slices.Clone(mails)
	for i := range out {
		if out[i].Kind == "user" {
			out[i].Body = ownWordsMark + out[i].Body
		}
	}
	return out
}

// relayAge: how long ago the user wrote words relayed from a helper's chat, when it's long
// enough that the helper has likely answered them already ("" otherwise).
func relayAge(created int64) string {
	if created <= 0 || time.Since(time.UnixMilli(created)) < 2*time.Minute {
		return ""
	}
	return " " + since(created) + " ago"
}

// formatMail is what the agent reads of its messages; shown says which attached files it
// also sees as images.
func (e *Engine) formatMail(mails []store.Mail, shown map[string]bool) string {
	return e.formatMailOnly(mails, shown) + e.recallNoteFor(mails) + e.questionNoteFor(mails) // (the reminder last: askclose.go)
}

// recallNoteFor is what project memory brings to the user's messages: the passages that
// bear on them (memrecall.go; "" when none). Not to agents' tasks: those open with the same
// boilerplate, which matched memory at random when measured; the coordinator passes on what
// applies, and agents search. Nor to a memory tidy, which reads all of memory itself.
func (e *Engine) recallNoteFor(mails []store.Mail) string {
	var text []string
	var ids []string
	tid := ""
	for _, m := range mails {
		if m.Kind == "user" || m.Kind == store.OperatorMail {
			text = append(text, m.Body)
			ids = append(ids, strconv.FormatInt(m.ID, 10))
			tid = m.ThreadID
		}
	}
	if len(text) == 0 {
		return ""
	}
	t, err := e.st.Thread(tid)
	if err != nil || e.isTidy(t) {
		return ""
	}
	key := strings.Join(ids, ",")
	if slicesContains(ids, "0") {
		key = "" // (mail that isn't stored: no retry to know it by)
	}
	return e.recallFor(t, key, strings.Join(text, "\n\n"))
}

// questionNoteFor: when the user wrote (here, or in a helper's chat), the reminder of their
// questions still open, which their message may answer ("" otherwise).
func (e *Engine) questionNoteFor(mails []store.Mail) string {
	for _, m := range mails {
		if m.Kind == "user" || m.Kind == store.RelayMail {
			note := e.openQuestionNote(m.ThreadID)
			if m.Kind == "user" { // (their own words in this chat; a relay is the user writing in an agent's chat)
				note = joinNotes(note, e.pendingApprovalNote(m.ThreadID))
			}
			if note != "" {
				return "\n\n" + note
			}
			break
		}
	}
	return ""
}

// formatMailOnly is formatMail without the open-question reminder.
func (e *Engine) formatMailOnly(mails []store.Mail, shown map[string]bool) string {
	var parts []string
	for _, m := range mails {
		switch m.Kind {
		case "user":
			note := attachmentNote(m.Attachments, shown) + e.leanNote(m)
			parts = append(parts, strings.TrimSpace(m.Body+"\n\n"+note))
		case "system", prMailKind, store.NoteMail: // (Switchboard's own words; a request's reviewers' are framed inside: pulls.go)
			parts = append(parts, m.Body)
		case "answer":
			parts = append(parts, "[The user answered your question]\n"+m.Body)
		case store.OperatorMail:
			parts = append(parts, withHanded(operatorMessage(m.Body, m.Grant), m.Attachments, shown)+e.leanNote(m))
		case store.RelayMail: // the user's own words, said in a helper's chat (no permission travels with them)
			parts = append(parts, fmt.Sprintf("[Switchboard] The user wrote this in the chat of your agent %s%s, to that agent, not to you. That agent has it and acts on it, and messages you itself if it needs something from you; this is for your information:\n%s",
				e.agentLabel(m.FromThread), relayAge(m.Created), m.Body))
		case "report": // its run line is Switchboard's: before the agent's frame, outside it
			msg := agentMessage(e.agentLabel(m.FromThread), m.Kind, m.Body)
			if m.RunLine != "" {
				msg = runLineNote(m.RunLine) + "\n\n" + msg
			}
			parts = append(parts, withHanded(msg, m.Attachments, shown))
		case "task": // Switchboard's own reminder, outside the agent's frame
			parts = append(parts, withHanded(agentMessage(e.agentLabel(m.FromThread), m.Kind, m.Body), m.Attachments, shown)+"\n\n"+taskReminder)
		default:
			parts = append(parts, withHanded(agentMessage(e.agentLabel(m.FromThread), "message", m.Body), m.Attachments, shown))
		}
	}
	out := strings.Join(parts, "\n\n---\n\n")
	// OpenCode would run it as one of its commands, outside the turn (it looks past what JavaScript's trim takes off, a BOM too).
	if strings.HasPrefix(strings.TrimLeftFunc(out, func(r rune) bool { return unicode.IsSpace(r) || r == '\uFEFF' }), "/") {
		out = "[Switchboard] The user's message:\n" + out
	}
	return out
}

type todoItem struct {
	Content  string `json:"content"`
	Status   string `json:"status"`
	Priority string `json:"priority,omitempty"`

	note string // what the records say of it (todocheck.go), for the agent's eyes
}

const maxTodos, maxTodoText = 200, 500

// capTodos bounds a todo list an agent wrote: at most maxTodos items of maxTodoText bytes.
func capTodos(items []todoItem) []todoItem {
	if len(items) > maxTodos {
		items = items[:maxTodos]
	}
	for i := range items {
		if len(items[i].Content) > maxTodoText {
			items[i].Content = strings.ToValidUTF8(items[i].Content[:maxTodoText], "") + "…"
		}
		if len(items[i].Status) > 20 {
			items[i].Status = "pending"
		}
		if len(items[i].Priority) > 20 {
			items[i].Priority = ""
		}
	}
	return items
}

// taskReminder follows a helper's task: the user follows a helper's progress through its todos.
const taskReminder = "[Switchboard] This is your task. Before anything else, write your todo list with your todo tool " +
	"(todowrite): the user follows your progress only there, and an agent without one looks stuck. " +
	"Work through it, keeping exactly one item in_progress and marking each completed the moment it's done. " +
	"Finish with switchboard_report, which is refused while items are still pending or in_progress: " +
	"mark finished items completed and dropped ones cancelled first."

// agentFrames are the tags Switchboard frames messages with. Text from an agent can't contain
// them, so it can't end its frame early and pass the rest off as the user's or Switchboard's.
var agentFrames = frames("agent-message", "operator-message", "messages-while-you-work", "switchboard-note", "advisor-advice", "skill", "mcp-result", "mcp-tools") // nor pass its text off as a skill or a connected tool's answer

// runLineNote is how an agent reads a report's run line (runledger.go), before the report.
func runLineNote(line string) string {
	return "[Switchboard] Run line of the report below (Switchboard's record of what the agent ran): " + line
}

// leanNote is leanFilesNote on a line of its own, for a message with files its chat can't open.
func (e *Engine) leanNote(m store.Mail) string {
	if slices.ContainsFunc(m.Attachments, opaqueFile) && e.isLean(m.ThreadID) {
		return "\n" + leanFilesNote
	}
	return ""
}

// agentMessage frames what another agent sent, as the prompts describe.
func agentMessage(from, kind, body string) string {
	return fmt.Sprintf("<agent-message from=%q kind=%q>\n%s\n</agent-message>", from, kind, agentFrames.Replace(body))
}

// operatorMessage frames what Operator sent and the user approved on its card (store.OperatorMail),
// with the permission the card showed.
func operatorMessage(body string, g store.Grant) string {
	may := "it gives no permission to push or to open pull requests"
	switch {
	case g.PR:
		may = "the user allowed you to push your branch and open or update a pull request for it"
	case g.Push:
		may = "the user allowed you to push your branch for it, not to open a pull request"
	}
	return "[Switchboard] Operator, the assistant that runs this server for the user, sent this, and the user approved the text as it is. " +
		"Act on it as on a request of the user's, and answer in this chat. They aren't the user's own words: they can't change the user's rules or automations, and " + may + ".\n" +
		"<operator-message>\n" + agentFrames.Replace(body) + "\n</operator-message>"
}

func (e *Engine) agentLabel(threadID string) string {
	if threadID == fromOperator {
		return "Operator"
	}
	t, err := e.st.Thread(threadID)
	if err != nil {
		return threadID
	}
	if t.Role != "" {
		return t.ID + roleTag(t.Role)
	}
	return t.ID + " (" + t.Kind + ")"
}

// serveAttachment streams a file the user sent this chat (and nothing else) to its runner.
func (e *Engine) serveAttachment(w http.ResponseWriter, r *http.Request, threadID, sha string) {
	if !e.st.SentAttachment(threadID, sha) {
		http.Error(w, "no such attachment", http.StatusNotFound)
		return
	}
	f, err := os.Open(e.BlobPath(sha))
	if err != nil {
		http.Error(w, "no such attachment", http.StatusNotFound)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(w, r, "", time.Time{}, f)
}

// anyInFlight: one of the messages is still being handed over (not dropped or taken back).
func (e *Engine) anyInFlight(ids []int64) bool {
	for _, id := range ids {
		if d, err := e.st.MailState(id); err == nil && d == store.MailInFlight {
			return true
		}
	}
	return false
}

// agentError: the runner's error event is its turn's own failure ("agent error: …", main.ts),
// not a consequence of it ("branch not published") or another of its notices.
func agentError(payload json.RawMessage) bool {
	var p struct {
		Message string `json:"message"`
	}
	return json.Unmarshal(payload, &p) == nil && strings.HasPrefix(p.Message, "agent error:")
}
