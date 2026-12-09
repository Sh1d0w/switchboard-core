package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The control plane's render for real: LibreOffice in a throwaway container from the chat image
// (images/base, built here under its tag; skipped where it isn't), under the limits it runs with:
// a Word file and a deck made by sbdoc become PDFs with their pages, a damaged file is refused in
// words for the user, and inside the container the memory, process and network limits hold and
// the root is read-only.
func TestRenderPreviewForReal(t *testing.T) {
	needDocker(t)
	e := newTestEngine(t)
	ctx := context.Background()
	tag := e.images.BaseTag()
	if imageID(ctx, tag) == "" {
		t.Skipf("skipped: the chat image %s isn't built here (docker build -t %s images/base)", tag, tag)
	}
	runner, err := filepath.Abs("../../runner")
	if err != nil {
		t.Fatal(err)
	}
	e.cfg.RunnerDir = runner
	sbdoc := filepath.Join(runner, "bin", "sbdoc")

	// a report and a 3-slide deck, made by sbdoc in the image
	dir := t.TempDir()
	_ = os.Chmod(dir, 0o777)
	_ = os.WriteFile(filepath.Join(dir, "report.md"), []byte("# Quarterly report\n\n## Summary\n\nSales grew in every region.\n\n- North: 2.4M\n- South: 1.1M\n\n---\n\n## Next\n\nHire two people.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "deck.md"), []byte("# Launch plan\nQ3 2026\n\n## Why now\n- Customers asked for it\n- Two competitors shipped\n\n## Revenue\n- North 2.4M\n- South 1.1M\n"), 0o644)
	if out, err := testDocker(t, "run", "--rm", "--network", "none", "--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		"-e", "HOME=/tmp", "-e", "SB_WORK_DIR=/out", "-v", sbdoc+":/opt/sbdoc:ro", "-v", dir+":/out", tag, "sh", "-c",
		"python3 -I /opt/sbdoc docx /out/report.md -o /out/report.docx && python3 -I /opt/sbdoc pptx /out/deck.md -o /out/deck.pptx"); err != nil {
		t.Fatalf("making the fixtures: %v\n%s", err, out)
	}
	for _, c := range []struct {
		file  string
		pages int // 0: at least one
	}{{"report.docx", 2}, {"deck.pptx", 3}} {
		data, err := os.ReadFile(filepath.Join(dir, c.file))
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		m, err := e.renderPreview(ctx, filepath.Ext(c.file), data)
		if err != nil {
			t.Fatalf("%s: %v", c.file, err)
		}
		t.Logf("%s: %d pages, %d bytes, in %s", c.file, m.Pages, len(m.PDF), time.Since(start).Round(time.Millisecond))
		if !bytes.HasPrefix(m.PDF, []byte("%PDF")) || m.Pages != c.pages || checkPreviewPDF(m.PDF, m.Pages, "page") != nil {
			t.Errorf("%s: %d pages, starts %q", c.file, m.Pages, m.PDF[:min(len(m.PDF), 8)])
		}
	}

	// damaged: refused, said for the user
	_, err = e.renderPreview(ctx, ".docx", []byte("PK\x03\x04 not really a document"))
	var pf previewFailure
	if !errors.As(err, &pf) || !strings.Contains(pf.msg, "damaged") || strings.Contains(pf.msg, "document.docx") {
		t.Errorf("a damaged file: %v", err)
	}
	t.Logf("a damaged file: %v", err)

	// the container's limits, read inside it
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	out, err := checkContainer(ctx, time.Minute, "sb-preview-"+hex.EncodeToString(b), "", 1<<20, append(e.previewFlags(sbdoc), tag, "sh", "-c",
		`cat /sys/fs/cgroup/memory.max /sys/fs/cgroup/pids.max; ls /sys/class/net | tr '\n' ' '; echo; touch /x 2>/dev/null && echo writable || echo read-only; touch /tmp/x && echo tmp-ok; id -u; test -f /opt/sbdoc && echo sbdoc`)...)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	want := []string{"1073741824", "256", "lo", "read-only", "tmp-ok", fmt.Sprint(os.Getuid()), "sbdoc"}
	if len(lines) != len(want) {
		t.Fatalf("inside the container: %q", lines)
	}
	for i, w := range want {
		if strings.TrimSpace(lines[i]) != w {
			t.Errorf("inside the container, line %d: %q, want %q", i+1, lines[i], w)
		}
	}
}
