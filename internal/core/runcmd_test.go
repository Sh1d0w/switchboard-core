package core

import (
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A Send now while the agent's shell command runs waits for the command: the turn isn't
// cancelled, the messages stay queued, and the agent takes them with the command's result.
// Without defer it ends the turn at once as before. The command's tool_progress gets its since, and the
// chat shows the command while it runs.
func TestSendNowWaitsForARunningCommand(t *testing.T) {
	a, rt, post, interject := interruptSetup(t)
	sub := a.e.hub.Subscribe("")
	defer a.e.hub.Unsubscribe(sub)
	post("tool_progress", `{"id":"c1","title":"bin/test","kind":"execute","status":"in_progress"}`)
	c := a.e.RunningCommandOf(a.helper.ID)
	if c == nil || c.ID != "c1" || c.Title != "bin/test" || c.Since == 0 {
		t.Fatalf("running command %+v", c)
	}
	if p := eventsOf(sub, "tool_progress"); len(p) != 1 || p[0]["since"] != float64(c.Since) {
		t.Fatalf("tool_progress %v", p)
	}
	if err := a.e.PostUserMessage(a.helper.ID, "are you stuck?", store.Grant{}, nil); err != nil {
		t.Fatal(err)
	}
	res, err := a.e.SendNow(a.helper.ID, true)
	if err != nil || res.Interrupted || !res.Deferred || res.Command == nil || res.Command.ID != "c1" {
		t.Fatalf("send now %+v %v", res, err)
	}
	if rt.isInterrupting() {
		t.Fatal("the turn was cancelled under the command")
	}
	for _, cmd := range rt.control {
		if cmd.Type == "cancel" {
			t.Fatal("a cancel was sent")
		}
	}
	if d := eventsOf(sub, "interrupt_deferred"); len(d) != 1 {
		t.Fatalf("interrupt_deferred %v", d)
	}
	// the command ends: the next step takes the message
	post("tool_call", `{"id":"c1","title":"bin/test","kind":"execute","status":"completed"}`)
	if a.e.RunningCommandOf(a.helper.ID) != nil {
		t.Fatal("the command still shows after its result")
	}
	if got := interject(); !strings.Contains(got, "are you stuck?") {
		t.Fatalf("interjection %q", got)
	}

	// without defer (Interrupt anyway; a released app's Send now): the turn ends at once
	post("tool_progress", `{"id":"c2","title":"make -j","kind":"execute","status":"in_progress"}`)
	if err := a.e.PostUserMessage(a.helper.ID, "stop that", store.Grant{}, nil); err != nil {
		t.Fatal(err)
	}
	res, err = a.e.SendNow(a.helper.ID, false)
	if err != nil || !res.Interrupted || res.Deferred {
		t.Fatalf("forced send now %+v %v", res, err)
	}

	// a tool that isn't a shell command doesn't hold a Send now
	post("run_started", `{"mail_ids":[]}`)
	post("tool_progress", `{"id":"r1","title":"read","kind":"read","status":"in_progress"}`)
	if a.e.RunningCommandOf(a.helper.ID) != nil {
		t.Fatal("a read counted as a command")
	}
}

// A turn that fails shows as an error, and the coordinator hears why, even when the user had
// spoken in that turn; a turn that just ends is idle and quiet as before.
func TestAFailedTurnShowsAndIsTold(t *testing.T) {
	a, rt, post, _ := interruptSetup(t)
	e := a.e
	leadMail := func() []store.Mail {
		m, _ := e.st.InterjectMail(a.lead.ID, 20)
		return m
	}
	give := func() {
		if err := e.deliver(a.lead, a.helper, "agent", "Add the upload endpoint."); err != nil {
			t.Fatal(err)
		}
		if _, err := e.st.InterjectMail(a.helper.ID, 20); err != nil {
			t.Fatal(err)
		}
	}
	// a control: a turn the user spoke in that just ends tells the coordinator nothing
	give()
	if err := e.PostUserMessage(a.helper.ID, "hi", store.Grant{}, nil); err != nil {
		t.Fatal(err)
	}
	_, _ = e.st.InterjectMail(a.helper.ID, 20)
	_ = e.st.SetThreadStatus(a.helper.ID, "running")
	post("run_finished", `{"stop_reason":"end_turn"}`)
	for _, x := range leadMail() {
		if x.Kind == "system" {
			t.Fatalf("a user's turn that ended well was told: %v", x.Body)
		}
	}
	post("run_started", `{"mail_ids":[]}`)
	rt.mu.Lock()
	rt.busy = true
	rt.mu.Unlock()
	_ = e.st.SetThreadStatus(a.helper.ID, "running")
	// (as long as a lost OpenCode's error gets before its last figures: runner/lost.ts)
	post("error", `{"message":"HTTP 400: context length exceeded`+strings.Repeat(" and more", 45)+` CPU 3%"}`)
	post("run_finished", `{"stop_reason":"error"}`)
	if h, _ := e.st.Thread(a.helper.ID); h.Status != "error" {
		t.Fatalf("status %q after a failed turn, want error", h.Status)
	}
	m := leadMail()
	if len(m) != 1 || !strings.Contains(m[0].Body, "failed") || !strings.Contains(m[0].Body, "context length exceeded") || !strings.Contains(m[0].Body, "CPU 3%") {
		t.Fatalf("coordinator's mail %v", m)
	}
	if e.ModelWaitOf(a.helper.ID) != nil {
		t.Fatal("an error of its own counted as waiting for the model")
	}

	// a failed turn the user started is still told
	give()
	post("run_started", `{"mail_ids":[]}`)
	rt.mu.Lock()
	rt.busy = true
	rt.mu.Unlock()
	if err := e.PostUserMessage(a.helper.ID, "go on", store.Grant{}, nil); err != nil {
		t.Fatal(err)
	}
	_, _ = e.st.InterjectMail(a.helper.ID, 20)
	post("error", `{"message":"HTTP 500: boom"}`)
	post("run_finished", `{"stop_reason":"error"}`)
	told := 0 // (the coordinator also has the user's message relayed: relayToCoordinator)
	m = leadMail()
	for _, x := range m {
		if x.Kind == "system" && strings.Contains(x.Body, "failed") && strings.Contains(x.Body, "boom") {
			told++
		}
	}
	if told != 1 {
		t.Fatalf("coordinator's mail after a failed user turn %v", m)
	}

	// the error of a turn doesn't stick to the next one, which ends well
	post("run_started", `{"mail_ids":[]}`)
	post("run_finished", `{"stop_reason":"end_turn"}`)
	if h, _ := e.st.Thread(a.helper.ID); h.Status == "error" {
		t.Fatal("a turn that ended well left the error")
	}
}

// What counts as a running command: in_progress only (a pending call may wait for the user's
// permission), never a call the chat has had (OpenCode's history sent again), each of several
// at once until its own end, and a call's end clears it even when the end itself is a replay.
func TestRunningCommandsTracked(t *testing.T) {
	a, rt, post, _ := interruptSetup(t)
	e := a.e
	post("tool_progress", `{"id":"p1","title":"rm -rf build","kind":"execute","status":"pending"}`)
	if e.RunningCommandOf(a.helper.ID) != nil {
		t.Fatal("a pending call counted")
	}
	post("tool_call", `{"id":"old","title":"make","kind":"execute","status":"completed"}`)
	post("tool_progress", `{"id":"old","title":"make","kind":"execute","status":"in_progress"}`)
	if e.RunningCommandOf(a.helper.ID) != nil {
		t.Fatal("a replayed call counted")
	}
	post("tool_progress", `{"id":"x1","title":"make -j","kind":"execute","status":"in_progress"}`)
	post("tool_progress", `{"id":"x2","title":"npm test","kind":"execute","status":"in_progress"}`)
	post("tool_call", `{"id":"x2","title":"npm test","kind":"execute","status":"completed"}`)
	if c := e.RunningCommandOf(a.helper.ID); c == nil || c.ID != "x1" {
		t.Fatalf("after one of two ended: %+v", c)
	}
	// its end sent again (a replay, dropped from the transcript) still ends it
	rt.mu.Lock()
	rt.calls.add("x1")
	rt.mu.Unlock()
	post("tool_call", `{"id":"x1","title":"make -j","kind":"execute","status":"completed"}`)
	if c := e.RunningCommandOf(a.helper.ID); c != nil {
		t.Fatalf("still running: %+v", c)
	}
}
