package setup_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/setup"
	"github.com/Sh1d0w/switchboard-core/internal/setup/setuptest"
	"github.com/Sh1d0w/switchboard-core/internal/ui"
	plainui "github.com/Sh1d0w/switchboard-core/internal/ui/plain"
)

// The plain view's line prompts with the engine: Tailnet Lock's question waits on its own
// goroutine while the script stops for the sudo password; the typed password goes to the
// sudo question only (one reader of stdin), and nothing is signed. Run with -race.
func TestPlainPromptsSignThenSudo(t *testing.T) {
	h := newHarness(t)
	nk := "nodekey:" + strings.Repeat("ab", 32)
	h.sb.WriteBin(t, "tailscale", setuptest.FakeTailscale(nk))
	h.sb.Switch(t, "signing-device", "")
	h.sb.Switch(t, "peer", "box")
	h.sb.Scenario(t, `IFS= read -r pw
if [ -z "$pw" ]; then
  echo "@step os ok Linux, x86_64"
  echo "@step tailscale run Tailnet Lock is on"
  echo "@sign `+nk+`"
  i=0; while [ ! -f "$SB_FAKE/sign-asked" ]; do sleep 0.02; i=$((i+1)); [ $i -gt 500 ] && break; done
  echo "@need sudo"; exit 10
fi
printf '%s' "$pw" > "$SB_FAKE/got-pw"
echo "@step os ok Linux, x86_64"
echo "@step agent ok Connected"
`)
	pr, pw := io.Pipe()
	defer pw.Close()
	out := &syncBuf{}
	view := &plainui.Renderer{Out: out, In: pr, Prompts: true}
	events, toView := make(chan ui.Event, 256), make(chan ui.Event, 256)
	answers := make(chan ui.Answer, 16)
	viewDone := make(chan struct{})
	go func() { view.Run(context.Background(), toView, answers); close(viewDone) }()
	go func() {
		for ev := range events {
			if ev.Type == ui.EventNeed && ev.Need.ID == setup.PromptSign {
				os.WriteFile(filepath.Join(h.sb.Fake, "sign-asked"), []byte("yes"), 0o644)
			}
			toView <- ev
			if ev.Type == ui.EventNeed && ev.Need.ID == setup.PromptSudo {
				go func() { // (typed once it is asked: the question shows once it waits)
					for deadline := time.Now().Add(10 * time.Second); !strings.Contains(out.String(), "(not shown as you type): "); time.Sleep(5 * time.Millisecond) {
						if time.Now().After(deadline) {
							t.Error("the sudo question never showed")
							break
						}
					}
					pw.Write([]byte("hunter2\n"))
				}()
			}
		}
		close(toView)
	}()
	events <- ui.Event{Type: ui.EventHello, Hello: &ui.Hello{Schema: core.SetupSchema, Version: "0.2.0"}}
	err := setup.Run(context.Background(), setup.Options{Mode: "machine", Target: "box", Network: "tailscale",
		ServerURL: "https://sb.example.com", Yes: true, Version: "0.2.0"}, &setup.Secrets{Token: []byte("sbm_x")}, h.deps, events, answers)
	close(events)
	<-viewDone
	if err != nil {
		t.Fatalf("%v\n%s\n%s", err, out.String(), h.sb.Logs())
	}
	if h.sb.Read("fake/sign-asked") == "" || !strings.Contains(out.String(), "from this computer?") {
		t.Fatalf("the sign question wasn't asked:\n%s", out.String())
	}
	if got := h.sb.Read("fake/got-pw"); got != "hunter2" {
		t.Fatalf("the script got %q\n%s", got, out.String())
	}
	if h.sb.Read("fake/signed") != "" || strings.Contains(out.String(), "hunter2") {
		t.Fatalf("signed, or the password shown:\n%s", out.String())
	}
}

type syncBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }
