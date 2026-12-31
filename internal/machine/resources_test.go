package machine

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/chatvm"
	"github.com/Sh1d0w/switchboard-core/internal/chatvm/chatvmtest"
	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// What the three managers and the failed preparations tell stays within what the control plane
// takes, through a report that fails while more comes in: the newest are kept, oldest first.
func TestReportQueuesBounded(t *testing.T) {
	var a *Agent
	var got core.MachineResourceReport
	meanwhile, status := func() {}, http.StatusServiceUnavailable
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = core.MachineResourceReport{}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil || got.TooLarge() {
			http.Error(w, "report too large", http.StatusBadRequest)
			return
		}
		meanwhile()
		w.WriteHeader(status)
	}))
	defer cp.Close()
	vms, err := chatvm.New(chatvm.Config{Dir: t.TempDir(), Program: "/bin/true", Units: chatvmtest.New()})
	if err != nil {
		t.Fatal(err)
	}
	a = &Agent{Server: cp.URL, Token: testTokOld, DataDir: t.TempDir(), client: cp.Client(), vms: vms}
	a.rep.kick = make(chan struct{}, 1)
	docker, android, browser := a.vmConfig("/bin/true"), a.deviceConfig("/bin/true"), a.browserConfig("/bin/true")
	writers := []struct {
		kind string
		gone func(string)
		note func(string, string)
	}{{core.KindDocker, docker.Gone, docker.Note}, {core.KindAndroid, android.Gone, android.Note}, {core.KindBrowser, browser.Gone, browser.Note}}
	for _, w := range writers {
		t.Run(w.kind, func(t *testing.T) {
			tell := func(from, to int) {
				for i := from; i < to; i++ {
					w.gone(fmt.Sprintf("t%d", i))
					w.note("t1", fmt.Sprint(i))
				}
				for i := max(from, to-30); i < to; i++ {
					s := []string{fmt.Sprint(i)}
					a.rep.add(repLines{failed: s, failedAndroid: s, failedBrowser: s})
				}
			}
			tell(0, 6000)
			status, meanwhile = http.StatusServiceUnavailable, func() { tell(6000, 6040) } // (in flight)
			if err := a.sendResources(context.Background()); err == nil {
				t.Fatal("the refused report passed")
			}
			tell(6040, 6050) // (before the retry)
			status, meanwhile = http.StatusNoContent, func() {}
			if err := a.sendResources(context.Background()); err != nil {
				t.Fatalf("the report after the failed one: %v", err)
			}
			if len(got.Gone) != core.MaxReportGone || len(got.Notes) != core.MaxReportNotes {
				t.Fatalf("%d gone, %d notes", len(got.Gone), len(got.Notes))
			}
			for i, id := range got.Gone {
				if want := core.ResourceID(fmt.Sprintf("t%d", 6050-core.MaxReportGone+i), w.kind); id != want {
					t.Fatalf("gone %d: %s, want %s", i, id, want)
				}
			}
			for i, n := range got.Notes {
				if n.Text != fmt.Sprint(6050-core.MaxReportNotes+i) {
					t.Fatalf("note %d: %+v", i, n)
				}
			}
			for _, l := range [][]string{got.Failed, got.FailedAndroid, got.FailedBrowser} {
				if len(l) != core.MaxReportFailed || l[0] != "6040" || l[len(l)-1] != "6049" {
					t.Fatalf("failures: %v", l)
				}
			}
			if err := a.sendResources(context.Background()); err != nil || len(got.Gone)+len(got.Notes)+len(got.Failed) != 0 {
				t.Fatalf("told twice: %v %+v", err, got)
			}
		})
	}
}

// A preparation that fails is queued by the command that ran it, for the next report.
func TestFailedPreparationQueued(t *testing.T) {
	a, _, _, _ := testWebs(t, nil)
	a.rep.kick = make(chan struct{}, 1)
	if err := a.webs.RemoveRoot(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_HOST", "unix:///nonexistent")
	a.prepareBrowserRoot()
	for { // (it reports its progress too)
		<-a.rep.kick
		if l := a.rep.drain(); len(l.failedBrowser) == 1 {
			break
		}
	}
}

// The probe comes every 10 minutes by the clock, whatever changes are reported between the
// minutes' ticks (counted in reports, a busy machine's came too soon or, skipped, too late).
func TestProbeByTheClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var probes []time.Duration
		sent := 0
		kick := make(chan struct{}, 1)
		ctx, cancel := context.WithCancel(context.Background())
		go reportLoop(ctx, kick, func() { probes = append(probes, time.Since(start)) }, func() { sent++ })
		kicks := 0
		for time.Since(start) < 65*time.Minute { // (never on a minute: 7 s apart, past the second a burst waits)
			time.Sleep(7*time.Second + 13*time.Millisecond)
			kick <- struct{}{}
			kicks++
		}
		synctest.Wait()
		cancel()
		synctest.Wait()
		if len(probes) != 7 {
			t.Fatalf("probes at %v", probes)
		}
		for i, p := range probes {
			if d := p - time.Duration(i)*10*time.Minute; d < 0 || d > 2*time.Second {
				t.Errorf("probe %d at %v", i, p)
			}
		}
		if sent < kicks-1 || sent > kicks+65 {
			t.Errorf("%d reports for %d kicks and 65 ticks", sent, kicks)
		}
	})
}

// One report makes one list of the VMs, and counts the image's users from it.
func TestReportListsOnce(t *testing.T) {
	defer chatvm.SetProbeForTests(chatvm.Capability{Tier: chatvm.TierVM})()
	dir, err := os.MkdirTemp("", "mvm") // (a short folder: the sockets' paths must fit)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	var reads atomic.Int64
	f := chatvmtest.New()
	m, err := chatvm.New(chatvm.Config{Dir: filepath.Join(dir, "vm"), Program: "/bin/true", Units: f, Dial: f.Dial, MemMB: 4096, CPUs: 2,
		Memory: func(string) int64 { reads.Add(1); return 1 << 20 }})
	if err != nil {
		t.Fatal(err)
	}
	if err := chatvmtest.Image(filepath.Join(dir, "vm")); err != nil {
		t.Fatal(err)
	}
	for _, th := range []string{"t1", "t2"} {
		sock, work := filepath.Join(dir, th), filepath.Join(dir, th+"w")
		_, _ = os.MkdirAll(sock, 0o700), os.MkdirAll(work, 0o700)
		if err := m.Attach(th, "p1", sock, work, chatvm.Owner{UID: os.Getuid(), GID: os.Getgid()}); err != nil {
			t.Fatal(err)
		}
		c := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(sock, "docker.sock"))
		}}}
		resp, err := c.Get("http://docker/_ping")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	a := &Agent{vms: m}
	reads.Store(0)
	rep := a.resourceReport()
	if len(rep.Resources) != 2 || len(rep.Shared) == 0 || rep.Shared[0].UsedBy != 2 || reads.Load() != 2 {
		t.Fatalf("%d memory reads for a report of 2 VMs: %+v", reads.Load(), rep)
	}
}

// A machine's report carries everything its capability says: the offer of Docker without a
// VM included (the control plane shows it, and the switch, from the report).
func TestReportCarriesOffer(t *testing.T) {
	defer chatvm.SetProbeForTests(chatvm.Capability{Tier: chatvm.TierNone, Reason: "no KVM", Offer: chatvm.TierCompose,
		Docs: chatvm.DocsURL + "#docker-without-a-vm"})()
	m, err := chatvm.New(chatvm.Config{Dir: t.TempDir(), Program: "/bin/true", Units: chatvmtest.New()})
	if err != nil {
		t.Fatal(err)
	}
	a := &Agent{vms: m}
	if d := a.resourceReport().Capability.Docker; d.Tier != chatvm.TierNone || d.Offer != chatvm.TierCompose || d.Docs == "" {
		t.Fatalf("%+v", d)
	}
}

// A report's first act probes both managers, so the reports start only once Run has set both
// (startVMs, startDevices, then startReports): started with the VMs, the first report read
// a.devs while startDevices was still writing it, which -race caught in the goodbye tests.
// Waiting for a report is what makes that ordering visible: the probe has run before the
// agent stops.
func TestTheFirstReportFollowsBothManagers(t *testing.T) {
	hello, reported := make(chan struct{}, 1), make(chan struct{}, 1)
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/machine/v1/hello":
			_ = json.NewEncoder(w).Encode(map[string]string{"machine_id": "mc_0123456789", "name": "box"})
			select {
			case hello <- struct{}{}:
			default:
			}
		case "/machine/v1/resources":
			select {
			case reported <- struct{}{}:
			default:
			}
			w.WriteHeader(http.StatusNoContent)
		default: // (the session's next steps need Docker, which this test has none of)
			http.Error(w, "no", http.StatusNotFound)
		}
	}))
	defer cp.Close()
	t.Setenv("DOCKER_HOST", "unix:///nonexistent")
	a := &Agent{Server: cp.URL, Token: testTokOld, DataDir: t.TempDir(), RunDir: t.TempDir()}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	select {
	case <-hello:
	case <-time.After(30 * time.Second):
		t.Fatal("no hello")
	}
	a.kickReport() // (a report waits for a change or the minute's tick)
	select {
	case <-reported:
	case <-time.After(30 * time.Second):
		t.Fatal("no resource report")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
