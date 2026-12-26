package setup_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/setup"
	"github.com/Sh1d0w/switchboard-core/internal/ui"
)

// fakeTokens is the server's API for --name; log is shared with the harness's answers, so the
// order of the review and the machine's making shows.
type fakeTokens struct {
	mu        sync.Mutex
	log       *[]string
	removeErr error
	plainOK   bool
	onMake    func() // (called while the machine is being made)

	needsApproval bool
	approve       func(ctx context.Context) error // (the wait for another device's answer)
}

func (f *fakeTokens) ApproveMachine(ctx context.Context, name string, say func(string)) (string, error) {
	f.add("approve " + name)
	say("Approve it on your phone")
	return " (approved)", f.approve(ctx)
}

func (f *fakeTokens) add(s string) { f.mu.Lock(); *f.log = append(*f.log, s); f.mu.Unlock() }

func (f *fakeTokens) ServerURL(context.Context) (string, error) {
	f.add("whoami")
	return "https://box.tail1234.ts.net", nil
}

// MachineToken behaves as an HTTP client would: the server makes the machine, and if ctx ends
// before the answer is read, the caller gets an error and never learns its id ("lost").
func (f *fakeTokens) MachineToken(ctx context.Context, name, approval string) (setup.NewMachine, error) {
	if f.needsApproval && approval == "" {
		f.add("refused " + name)
		return setup.NewMachine{}, setup.ErrNeedsApproval
	}
	f.add("make " + name + approval)
	if f.onMake != nil {
		f.onMake()
	}
	if _, ok := ctx.Deadline(); !ok {
		f.add("no deadline")
	}
	if ctx.Err() != nil {
		f.add("lost mc_1")
		return setup.NewMachine{}, ctx.Err()
	}
	return setup.NewMachine{ID: "mc_1", Server: "https://box.tail1234.ts.net/", Token: []byte("sbm_made"), PlainOK: f.plainOK}, nil
}

func (f *fakeTokens) RemoveMachine(ctx context.Context, id string) error {
	f.add("remove " + id)
	if _, ok := ctx.Deadline(); !ok || ctx.Err() != nil {
		f.add("remove without its own deadline")
	}
	return f.removeErr
}

// `setup machine --name N`: the machine is made on the server only once the review is
// confirmed; a declined review makes nothing; when the setup fails or stops after it was made,
// it is removed again, or the failure says which machine is left over and how to remove it.
func TestMachineNameMadeAfterTheReview(t *testing.T) {
	const joined = `IFS= read -r pw; IFS= read -r server; IFS= read -r token; IFS= read -r plain
printf '%s|%s|%s' "$server" "$token" "$plain" > "$SB_FAKE/got-stdin"
echo "@step os ok Linux, x86_64"
echo "@step agent ok Connected to $server"
`
	const fails = `IFS= read -r pw; IFS= read -r server; IFS= read -r token; IFS= read -r plain
echo "@step os ok Linux, x86_64"
echo "@step agent fail The machine installer from $server failed."
exit 1
`
	setupRun := func(t *testing.T, scenario, confirm string, removeErr error, plainOK ...bool) (*harness, []string, []ui.Event, error) {
		h := newHarness(t)
		h.sb.Scenario(t, scenario)
		var log []string
		tokens := &fakeTokens{log: &log, removeErr: removeErr, plainOK: len(plainOK) > 0 && plainOK[0]}
		h.deps.Tokens = tokens
		var summary [][2]string
		h.reply = func(p ui.Prompt) ui.Answer {
			switch p.ID {
			case setup.PromptNetwork:
				return ui.Answer{ID: p.ID, Value: "tailscale"}
			case setup.PromptConfirm:
				tokens.add("review " + confirm)
				summary = p.Lines
				return ui.Answer{ID: p.ID, Value: confirm}
			}
			return ui.Answer{ID: p.ID, None: true}
		}
		ev, err := h.run(setup.Options{Mode: "machine", Target: "pool-1", Name: "pool-1"}, nil)
		rows := map[string]string{}
		for _, r := range summary {
			rows[r[0]] = r[1]
		}
		if server := rows["Server"]; server != "https://box.tail1234.ts.net" || rows["Name"] != "pool-1 (added to the server)" {
			t.Fatalf("the review's server: %q (%v)", server, summary)
		}
		return h, log, ev, err
	}

	t.Run("declined: nothing made", func(t *testing.T) {
		h, log, _, err := setupRun(t, joined, "no", nil)
		if code(err) != ui.ExitInterrupted || strings.Join(log, ", ") != "whoami, review no" || h.sb.Log("ssh") != "" {
			t.Fatalf("exit %d, %v", code(err), log)
		}
	})

	t.Run("confirmed: made after the review, and kept", func(t *testing.T) {
		h, log, _, err := setupRun(t, joined, "yes", nil)
		if err != nil {
			t.Fatalf("%v\n%s", err, h.sb.Logs())
		}
		if strings.Join(log, ", ") != "whoami, review yes, make pool-1" {
			t.Fatalf("calls: %v", log)
		}
		if got := h.sb.Read("fake/got-stdin"); got != "https://box.tail1234.ts.net|sbm_made|" {
			t.Fatalf("stdin %q", got)
		}
	})

	t.Run("the server says plain http is fine for its machines", func(t *testing.T) {
		h, _, _, err := setupRun(t, joined, "yes", nil, true)
		if err != nil {
			t.Fatalf("%v\n%s", err, h.sb.Logs())
		}
		if got := h.sb.Read("fake/got-stdin"); got != "https://box.tail1234.ts.net|sbm_made|1" {
			t.Fatalf("stdin %q", got)
		}
	})

	t.Run("it joined, then a later step fails: it stays", func(t *testing.T) {
		_, log, ev, err := setupRun(t, `IFS= read -r pw; IFS= read -r server; IFS= read -r token; IFS= read -r plain
echo "@step os ok Linux, x86_64"
echo "@step agent ok Connected to $server"
echo "@step tailscale-autoupdate fail Couldn't turn on Tailscale's updates."
exit 1
`, "yes", nil)
		msg := ev[len(ev)-1].Err.Message
		if code(err) != ui.ExitFailed || strings.Join(log, ", ") != "whoami, review yes, make pool-1" || !strings.Contains(msg, `"pool-1" joined the server before this, and stays`) {
			t.Fatalf("exit %d, %v, %q", code(err), log, msg)
		}
	})

	t.Run("the setup fails: removed again", func(t *testing.T) {
		_, log, ev, err := setupRun(t, fails, "yes", nil)
		msg := ev[len(ev)-1].Err.Message
		if code(err) != ui.ExitFailed || strings.Join(log, ", ") != "whoami, review yes, make pool-1, remove mc_1" ||
			!strings.Contains(msg, `the machine "pool-1" added for this setup was removed again`) {
			t.Fatalf("exit %d, %v, %q", code(err), log, msg)
		}
		if c := ev[len(ev)-1].Err.Command; !strings.Contains(c, "--name pool-1") {
			t.Fatalf("the command to run again: %q", c)
		}
	})

	t.Run("the setup fails and the server can't remove it: said", func(t *testing.T) {
		_, log, ev, err := setupRun(t, fails, "yes", errors.New("connection refused"))
		msg := ev[len(ev)-1].Err.Message
		if code(err) != ui.ExitFailed || len(log) != 4 ||
			!strings.Contains(msg, `the machine "pool-1" added for this setup is left over (connection refused): remove it with swbctl machine rm mc_1 --now`) {
			t.Fatalf("exit %d, %v, %q", code(err), log, msg)
		}
	})

	t.Run("stopped while it is being made: removed again", func(t *testing.T) {
		h := newHarness(t)
		var log []string
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		h.ctx = ctx
		h.deps.Tokens = &fakeTokens{log: &log, onMake: cancel}
		ev, err := h.run(setup.Options{Mode: "machine", Target: "pool-1", Name: "pool-1", Network: "tailscale"}, nil)
		msg := ev[len(ev)-1].Err.Message
		if code(err) != ui.ExitInterrupted || strings.Join(log, ", ") != "whoami, make pool-1, remove mc_1" || !strings.Contains(msg, "was removed again") || h.sb.Log("ssh") != "" {
			t.Fatalf("exit %d, %v, %q", code(err), log, msg)
		}
	})

	t.Run("stopped: removed again", func(t *testing.T) {
		h := newHarness(t)
		h.sb.Scenario(t, `IFS= read -r pw; echo "@step os ok Linux"; echo "@step agent run Joining"; sleep 30`)
		var log []string
		h.deps.Tokens = &fakeTokens{log: &log}
		ctx, cancel := context.WithCancel(context.Background())
		h.ctx = ctx
		h.onEvent = cancelAt("agent", cancel)
		ev, err := h.run(setup.Options{Mode: "machine", Target: "pool-1", Name: "pool-1", Network: "tailscale"}, nil)
		msg := ev[len(ev)-1].Err.Message
		if code(err) != ui.ExitInterrupted || strings.Join(log, ", ") != "whoami, make pool-1, remove mc_1" || !strings.Contains(msg, "was removed again") {
			t.Fatalf("exit %d, %v, %q", code(err), log, msg)
		}
	})
}

// --name with a token of one's own, or for a server: a usage error before anything happens.
func TestMachineNameMisused(t *testing.T) {
	for _, c := range []struct {
		o   setup.Options
		sec *setup.Secrets
	}{
		{setup.Options{Mode: "machine", Target: "pool-1", Name: "pool-1", Network: "tailscale"}, &setup.Secrets{Token: []byte("sbm_x")}},
		{setup.Options{Mode: "server", Target: "me@box", Name: "pool-1", Network: "tailscale"}, nil},
		{setup.Options{Mode: "server", Here: true, Name: "pool-1"}, nil},
	} {
		h := newHarness(t)
		var log []string
		h.deps.Tokens = &fakeTokens{log: &log}
		_, err := h.run(c.o, c.sec)
		if code(err) != ui.ExitUsage || len(log) != 0 || h.sb.Log("ssh") != "" {
			t.Errorf("%+v: exit %d, %v", c.o, code(err), log)
		}
	}
}

// An answer to a question not being asked is dropped with its secret overwritten.
func TestStrayAnswerZeroed(t *testing.T) {
	h := newHarness(t)
	h.sb.Scenario(t, `IFS= read -r pw; [ -n "$pw" ] || exit 10; echo "@step os ok Linux"`)
	pw := []byte("stray-secret")
	answers := make(chan ui.Answer, 2)
	events := make(chan ui.Event, 256)
	go func() {
		for ev := range events {
			if ev.Type == ui.EventNeed && ev.Need.ID == setup.PromptSudo {
				answers <- ui.Answer{ID: setup.PromptToken, Secret: pw}
				answers <- ui.Answer{ID: setup.PromptSudo, None: true}
			}
		}
	}()
	err := setup.Run(context.Background(), setup.Options{Mode: "server", Target: "me@box", Network: "tailscale", Yes: true, Version: "0.2.0"}, nil, h.deps, events, answers)
	close(events)
	if code(err) != ui.ExitNeedsSudo {
		t.Fatalf("exit %d", code(err))
	}
	if !bytes.Equal(pw, make([]byte, len(pw))) {
		t.Fatalf("not zeroed: %q", pw)
	}
}

// A server that wants the new machine approved: the setup says so, waits as long as it takes,
// and makes the machine with the approval; a stop or a refusal meanwhile makes nothing.
func TestMachineNameWaitsForApproval(t *testing.T) {
	for _, c := range []struct{ name, log string }{
		{"approved", "whoami, refused pool-1, approve pool-1, make pool-1 (approved)"},
		{"denied", "whoami, refused pool-1, approve pool-1"},
		{"stopped", "whoami, refused pool-1, approve pool-1"},
		{"stopped as approved", "whoami, refused pool-1, approve pool-1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			h.sb.Scenario(t, `IFS= read -r pw; IFS= read -r server; IFS= read -r token; IFS= read -r plain
echo "@step os ok Linux, x86_64"
echo "@step agent ok Connected to $server"
`)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			h.ctx = ctx
			var log []string
			h.deps.Tokens = &fakeTokens{log: &log, needsApproval: true, approve: func(ctx context.Context) error {
				if d, ok := ctx.Deadline(); ok && time.Until(d) <= setup.MachineTokenTimeout {
					t.Error("the wait has the request's deadline")
				}
				switch c.name {
				case "denied":
					return errors.New("another Owner device denied it")
				case "stopped":
					cancel()
					<-ctx.Done()
					return ctx.Err()
				case "stopped as approved":
					cancel()
				}
				return nil
			}}
			ev, err := h.run(setup.Options{Mode: "machine", Target: "pool-1", Name: "pool-1", Network: "tailscale"}, nil)
			if strings.Join(log, ", ") != c.log {
				t.Errorf("calls: %v, want %s", log, c.log)
			}
			var notices []string
			for _, e := range ev {
				if e.Type == ui.EventNotice {
					notices = append(notices, e.Notice.Text)
				}
			}
			if strings.Join(notices, "|") != "Approve it on your phone" {
				t.Errorf("notices: %q", notices)
			}
			want := map[string]int{"approved": 0, "denied": ui.ExitFailed, "stopped": ui.ExitInterrupted, "stopped as approved": ui.ExitInterrupted}[c.name]
			if got := code(err); (err != nil || want != 0) && got != want {
				t.Errorf("exit %d (%v), want %d", got, err, want)
			}
		})
	}
}
