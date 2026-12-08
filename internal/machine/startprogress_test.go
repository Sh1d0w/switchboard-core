package machine

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// docker pull's plain output, layer by layer: layers already here count as done.
func TestPullLayers(t *testing.T) {
	out := `sha256:faa6c3d6: Pulling from sb/p-pj_x
25f1d6b1951a: Already exists
0a1b2c3d4e5f: Pulling fs layer
6a7b8c9d0e1f: Pulling fs layer
0a1b2c3d4e5f: Waiting
0a1b2c3d4e5f: Downloading
0a1b2c3d4e5f: Verifying Checksum
0a1b2c3d4e5f: Download complete
0a1b2c3d4e5f: Extracting
0a1b2c3d4e5f: Pull complete
6a7b8c9d0e1f: Download complete
6a7b8c9d0e1f: Pull complete
Digest: sha256:faa6c3d6b0628f296a9d84a923b05228812c3b71e179350b4d1b064d3e43df4e
Status: Downloaded newer image
`
	var seen []string
	note := func(done, total int) { seen = append(seen, fmt.Sprintf("%d/%d", done, total)) }
	l := &layerCount{}
	last := pullLayers(strings.NewReader(out), l, note)
	if got := strings.Join(seen, " "); got != "1/1 1/2 1/3 2/3 3/3" {
		t.Errorf("progress: %s", got)
	}
	if last != "Status: Downloaded newer image" {
		t.Errorf("last line: %q", last)
	}

	// the project's image after the base's: its shared layers aren't counted twice, and a
	// finished download counts every layer it saw (whatever its last line said)
	seen = nil
	pullLayers(strings.NewReader("25f1d6b1951a: Already exists\n0a1b2c3d4e5f: Already exists\nfedcba987654: Downloading\n"), l, note)
	if got := strings.Join(seen, " "); got != "3/4" {
		t.Errorf("second download: %s", got)
	}
	l.pulled()
	if len(l.done) != 4 || len(l.seen) != 4 {
		t.Errorf("after the download: %d/%d", len(l.done), len(l.seen))
	}
}

// A line past the scanner's limit ends the count, but the output is still read to its end:
// docker would otherwise block on a full pipe.
func TestPullLayersDrains(t *testing.T) {
	r, w := io.Pipe()
	go func() {
		fmt.Fprintf(w, "0a1b2c3d4e5f: Downloading\n%s\n", strings.Repeat("x", 2<<20))
		for range 1000 {
			fmt.Fprintf(w, "6a7b8c9d0e1f: Downloading\n")
		}
		w.Close()
	}()
	done := make(chan struct{})
	go func() { pullLayers(r, &layerCount{}, func(int, int) {}); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the output wasn't read to its end")
	}
}

// A start's reports are nil-safe outside a start.
func TestProgressNil(t *testing.T) {
	var p *startProgress
	p.report("pulling", 1, 2)
}

// A build of the image here is the start's "building" step; a check that found it is nothing.
func TestReportBuilds(t *testing.T) {
	p := &startProgress{sending: true} // (nothing goes out: the queued report is looked at)
	ctx := reportBuilds(withProgress(context.Background(), p))
	core.ReportPhase(ctx, core.PhaseImage, nil)
	if p.next != nil {
		t.Fatalf("a check reported: %+v", p.next)
	}
	core.ReportPhase(ctx, core.PhaseImage, func(s *core.StartPhase) { s.Built = true })
	if p.next == nil || p.next.Phase != core.PhaseBuilding {
		t.Fatalf("a build: %+v", p.next)
	}
	if reportBuilds(context.Background()) == nil {
		t.Fatal("outside a start")
	}
}

// A real docker pull's plain output (Docker 29, classic overlay2 store; testdata): each
// layer ends at "Pull complete".
func TestPullLayersRealOutput(t *testing.T) {
	f, err := os.Open("testdata/pull-classic.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var seen []string
	l := &layerCount{}
	last := pullLayers(f, l, func(done, total int) { seen = append(seen, fmt.Sprintf("%d/%d", done, total)) })
	if got := strings.Join(seen, " "); got != "0/1 0/2 0/3 0/4 1/4 2/4 3/4 4/4" {
		t.Errorf("progress: %s", got)
	}
	if !strings.HasPrefix(last, "Status: Downloaded newer image") {
		t.Errorf("last line: %q", last)
	}
}
