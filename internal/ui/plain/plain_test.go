package plain

import (
	"bytes"
	"context"
	"flag"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/ui"
	"github.com/Sh1d0w/switchboard-core/internal/ui/jsonui"
)

var update = flag.Bool("update", false, "rewrite the golden files")

var escape = regexp.MustCompile("\x1b")

// Every protocol transcript (internal/setup/testdata/protocol/v1) through the plain view,
// without prompts: compared byte for byte with testdata/<name>.golden, and never an escape.
func TestGoldens(t *testing.T) {
	files, _ := filepath.Glob("../../setup/testdata/protocol/v1/*.ndjson")
	if len(files) == 0 {
		t.Fatal("no transcripts")
	}
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".ndjson")
		t.Run(name, func(t *testing.T) {
			b, _ := os.ReadFile(f)
			events, err := jsonui.Decode(bytes.NewReader(b))
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			r := &Renderer{Out: &out, Err: &out}
			ch := make(chan ui.Event, len(events))
			for _, e := range events {
				ch <- e
			}
			close(ch)
			answers := make(chan ui.Answer, 16)
			if err := r.Run(context.Background(), ch, answers); err != nil {
				t.Fatal(err)
			}
			if escape.Match(out.Bytes()) {
				t.Fatalf("an escape sequence in plain output:\n%q", out.String())
			}
			// a need without prompts is answered "none" (the engine then fails naming the flag)
			for _, e := range events {
				if e.Type == ui.EventNeed && !e.Need.Optional {
					select {
					case a := <-answers:
						if !a.None || a.ID != e.Need.ID {
							t.Fatalf("answer %+v", a)
						}
					default:
						t.Fatalf("no answer to %s", e.Need.ID)
					}
				}
			}
			path := filepath.Join("testdata", name+".golden")
			if *update {
				os.WriteFile(path, out.Bytes(), 0o644)
				return
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("%v (run with -update)", err)
			}
			if !bytes.Equal(want, out.Bytes()) {
				t.Fatalf("differs from %s:\n--- got\n%s\n--- want\n%s", path, out.String(), want)
			}
		})
	}
}

// Line prompts (SWBCTL_ACCESSIBLE=1 / --plain): numbered choices, a typed line checked and
// asked again, a confirm, and the end of input as "none".
func TestLinePrompts(t *testing.T) {
	network := ui.NewPrompt("network", "--network", ui.KindSelect, "Who should be able to reach it?")
	network.Options = []ui.Option{{Value: "tailscale", Label: "Tailscale", Help: "Your devices."}, {Value: "local", Label: "This computer only"}}
	network.Default = "tailscale"
	target := ui.NewPrompt("target", "<ssh-target>", ui.KindText, "Which computer?")
	target.Validate = func(s string) error {
		if strings.Contains(s, ";") {
			return errorString("letters, digits and ._@- only")
		}
		return nil
	}
	confirm := ui.NewPrompt("confirm", "--yes", ui.KindConfirm, "Ready to set it up?")
	confirm.Default = "yes"
	confirm.Lines = [][2]string{{"Computer", "me@box"}}
	confirm.Command = "swbctl setup server me@box --network local"
	sudo := ui.NewPrompt("sudo", "--sudo-stdin", ui.KindSecret, "Password for sudo on me@box")

	in := strings.NewReader("9\n2\nme@box;id\nme@box\n\nhunter2\n")
	var out bytes.Buffer
	r := &Renderer{Out: &out, Err: &out, In: in, Prompts: true}
	ch := make(chan ui.Event, 8)
	for _, p := range []ui.Prompt{network, target, confirm, sudo, target} {
		p := p
		ch <- ui.Event{Type: ui.EventNeed, Need: &p}
	}
	close(ch)
	answers := make(chan ui.Answer, 8)
	r.Run(context.Background(), ch, answers)
	close(answers)
	var got []string
	for a := range answers {
		got = append(got, a.ID+"="+a.Value+string(a.Secret)+map[bool]string{true: "(none)"}[a.None])
	}
	want := "network=local target=me@box confirm=yes sudo=hunter2 target=(none)"
	if strings.Join(got, " ") != want {
		t.Fatalf("answers %q, want %q\n%s", got, want, out.String())
	}
	s := out.String()
	for _, w := range []string{"  1) Tailscale: Your devices.", "  2) This computer only", "Type a number from 1 to 2.", "That isn't right: letters, digits and ._@- only.", "Next time, without questions:\n  swbctl setup server me@box --network local", "Ready to set it up? [Y/n]: "} {
		if !strings.Contains(s, w) {
			t.Errorf("missing %q in:\n%s", w, s)
		}
	}
	if strings.Contains(s, "hunter2") || escape.MatchString(s) {
		t.Fatalf("the password or an escape was shown:\n%s", s)
	}
}

// A window too small for the screen: the question and its choices, without help lines.
func TestCompact(t *testing.T) {
	p := ui.NewPrompt("network", "--network", ui.KindSelect, "Who should be able to reach it?")
	p.Help = "Whoever can reach Switchboard can use it."
	p.Options = []ui.Option{{Value: "tailscale", Label: "Tailscale", Help: "Your devices."}, {Value: "local", Label: "This computer only"}}
	var out bytes.Buffer
	r := &Renderer{Out: &out, In: strings.NewReader("2\n"), Prompts: true, Compact: true}
	ch := make(chan ui.Event, 1)
	ch <- ui.Event{Type: ui.EventNeed, Need: &p}
	close(ch)
	answers := make(chan ui.Answer, 1)
	r.Run(context.Background(), ch, answers)
	if a := <-answers; a.Value != "local" {
		t.Fatalf("%+v", a)
	}
	if want := "Who should be able to reach it?\n  1) Tailscale\n  2) This computer only\nChoose 1-2 [1]: "; out.String() != want {
		t.Fatalf("%q", out.String())
	}
}

type errorString string

func (e errorString) Error() string { return string(e) }

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// Tailnet Lock's question waits while sudo is asked: the next line goes to sudo (the question
// asked last), then the sign question is shown again and gets the line after.
func TestOneReaderForTwoQuestions(t *testing.T) {
	sign := ui.NewPrompt("sign", "--sign-here", ui.KindConfirm, "Sign box from this computer?")
	sign.Optional = true
	sudo := ui.NewPrompt("sudo", "--sudo-stdin", ui.KindSecret, "Password for sudo on box")
	pr, pw := io.Pipe()
	out := &syncBuf{}
	r := &Renderer{Out: out, In: pr, Prompts: true}
	ch := make(chan ui.Event, 4)
	answers := make(chan ui.Answer, 4)
	done := make(chan struct{})
	go func() { r.Run(context.Background(), ch, answers); close(done) }()
	ch <- ui.Event{Type: ui.EventNeed, Need: &sign}
	for !strings.Contains(out.String(), "[y/N]: ") {
		time.Sleep(5 * time.Millisecond)
	}
	ch <- ui.Event{Type: ui.EventNeed, Need: &sudo}
	for !strings.Contains(out.String(), "(not shown as you type): ") { // (typed once it is asked)
		time.Sleep(5 * time.Millisecond)
	}
	pw.Write([]byte("hunter2\n"))
	if a := <-answers; a.ID != "sudo" || string(a.Secret) != "hunter2" {
		t.Fatalf("first answer %+v", a)
	}
	pw.Write([]byte("y\n"))
	if a := <-answers; a.ID != "sign" || a.Value != "yes" {
		t.Fatalf("second answer %+v", a)
	}
	close(ch)
	pw.Close()
	<-done
	if n := strings.Count(out.String(), "Sign box from this computer? [y/N]: "); n != 2 {
		t.Fatalf("the sign question shown %d times:\n%s", n, out.String())
	}
}

// The probe's sequence: the Tailnet Lock question is asked, then withdrawn (its request
// ended), a late "y" comes, then sudo is asked: the "y" is dropped, never the password.
func TestLateLineIsntTheSudoPassword(t *testing.T) {
	sign := ui.NewPrompt("sign", "--sign-here", ui.KindConfirm, "Sign box from this computer?")
	sign.Optional = true
	sudo := ui.NewPrompt("sudo", "--sudo-stdin", ui.KindSecret, "Password for sudo on box")
	pr, pw := io.Pipe()
	out := &syncBuf{}
	r := &Renderer{Out: out, In: pr, Prompts: true}
	ch := make(chan ui.Event, 4)
	answers := make(chan ui.Answer, 4)
	done := make(chan struct{})
	go func() { r.Run(context.Background(), ch, answers); close(done) }()
	ch <- ui.Event{Type: ui.EventNeed, Need: &sign}
	for !strings.Contains(out.String(), "[y/N]: ") {
		time.Sleep(5 * time.Millisecond)
	}
	ch <- ui.Event{Type: ui.EventSign, Sign: &ui.Sign{}} // (the request ended: withdrawn)
	ch <- ui.Event{Type: ui.EventStep, Step: &ui.Step{ID: "tailscale", State: ui.StateOK}}
	for !strings.Contains(out.String(), "[ok]") { // (the view has taken the withdrawal)
		time.Sleep(5 * time.Millisecond)
	}
	pw.Write([]byte("y")) // late, for the question that went: read before sudo is asked…
	ch <- ui.Event{Type: ui.EventNeed, Need: &sudo}
	for !strings.Contains(out.String(), "(not shown as you type): ") {
		time.Sleep(5 * time.Millisecond)
	}
	go func() {
		pw.Write([]byte("\n")) // …and ended after
		pw.Write([]byte("hunter2\n"))
	}()
	var a ui.Answer
	select {
	case a = <-answers:
	case <-time.After(5 * time.Second):
		t.Fatal("no answer")
	}
	if a.ID != "sudo" || string(a.Secret) != "hunter2" {
		t.Fatalf("sudo got %+v (%q)", a, a.Secret)
	}
	select {
	case a := <-answers:
		t.Fatalf("another answer: %+v", a)
	default:
	}
	close(ch)
	pw.Close()
	<-done
}

// A last answer without a newline (printf hunter2 | swbctl …) is taken whole.
func TestLastLineWithoutNewline(t *testing.T) {
	sudo := ui.NewPrompt("sudo", "--sudo-stdin", ui.KindSecret, "Password for sudo on box")
	r := &Renderer{Out: &syncBuf{}, In: strings.NewReader("hunter2"), Prompts: true}
	ch := make(chan ui.Event, 2)
	answers := make(chan ui.Answer, 2)
	done := make(chan struct{})
	go func() { r.Run(context.Background(), ch, answers); close(done) }()
	ch <- ui.Event{Type: ui.EventNeed, Need: &sudo}
	select {
	case a := <-answers:
		if string(a.Secret) != "hunter2" {
			t.Fatalf("got %q", a.Secret)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no answer")
	}
	close(ch)
	<-done
}
