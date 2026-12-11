package core

import (
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A Send now while the agent's shell command runs waits for the command: the turn isn't
// cancelled, the messages stay queued, and the agent takes them with the command's result.
// force ends the turn at once as before. The command's tool_progress gets its since, and the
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
	res, err := a.e.SendNow(a.helper.ID, false)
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

	// force: the turn ends at once, command or not
	post("tool_progress", `{"id":"c2","title":"make -j","kind":"execute","status":"in_progress"}`)
	if err := a.e.PostUserMessage(a.helper.ID, "stop that", store.Grant{}, nil); err != nil {
		t.Fatal(err)
	}
	res, err = a.e.SendNow(a.helper.ID, true)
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
	give()
	_ = e.st.SetThreadStatus(a.helper.ID, "running")
	post("error", `{"message":"HTTP 400: context length exceeded"}`)
	post("run_finished", `{"stop_reason":"error"}`)
	if h, _ := e.st.Thread(a.helper.ID); h.Status != "error" {
		t.Fatalf("status %q after a failed turn, want error", h.Status)
	}
	m := leadMail()
	if len(m) != 1 || !strings.Contains(m[0].Body, "failed") || !strings.Contains(m[0].Body, "context length exceeded") {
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
