package release

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Review L7: a server's update keeps the build that ran before as .prev while the new one is on
// trial; .old (the last known-good) changes only once the new build passed its /health. An
// update while the trial is open is refused until the new build passed (ErrTrialOpen).
func TestReplaceTrial(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "swbctl")
	write := func(p, b string) { os.WriteFile(p, []byte(b), 0o755) }
	read := func(p string) string { b, _ := os.ReadFile(p); return string(b) }
	sumOf := func(b string) (string, int64) {
		s := sha256.Sum256([]byte(b))
		return hex.EncodeToString(s[:]), int64(len(b))
	}
	write(exe, "A")
	write(exe+".old", "Z")
	running := filepath.Join(dir, "running") // (the server's /proc/self/exe)
	write(running, "A")
	src := filepath.Join(dir, "upload")
	write(src, "B")
	sum, size := sumOf("B")
	if err := (Replace{Exe: exe, Running: running, RunningSig: []byte("sigA"), Trial: "0.3.0"}).Do(src, sum, size, []byte("sigB")); err != nil {
		t.Fatal(err)
	}
	if read(exe) != "B" || read(exe+".sig") != "sigB" || read(exe+".prev") != "A" || read(exe+".prev.sig") != "sigA" || read(exe+".old") != "Z" {
		t.Errorf("after the update: exe %q sig %q prev %q old %q", read(exe), read(exe+".sig"), read(exe+".prev"), read(exe+".old"))
	}
	// B didn't prove itself yet, and another update (C) comes: refused, nothing touched
	// (residual 1: it would overwrite B's only signature before anything proved B)
	write(running, "B")
	write(src, "C")
	sum, size = sumOf("C")
	err := (Replace{Exe: exe, Running: running, RunningSig: []byte("sigB"), Trial: "0.3.1"}).Do(src, sum, size, []byte("sigC"))
	if !errors.Is(err, ErrTrialOpen) {
		t.Fatalf("an update during an open trial: %v", err)
	}
	if read(exe) != "B" || read(exe+".sig") != "sigB" || read(exe+".prev") != "A" || read(exe+".prev.sig") != "sigA" || read(exe+".trial") == "" {
		t.Errorf("a refused update changed files: exe %q sig %q prev %q", read(exe), read(exe+".sig"), read(exe+".prev"))
	}
	// another build's PassTrial (put back by hand) only ends the trial: B isn't A, so .prev stays
	if passed, err := PassTrial(exe, "0.2.9"); err != nil || passed || read(exe+".old") != "Z" {
		t.Errorf("PassTrial of another build: %v %v old %q", passed, err, read(exe+".old"))
	}
	// B passes (its trial again, as left by its update); then C installs, with B as .prev
	write(exe+".trial", `{"version":"0.3.0"}`)
	if passed, err := PassTrial(exe, "0.3.0"); err != nil || !passed {
		t.Fatalf("PassTrial: %v %v", passed, err)
	}
	if read(exe+".old") != "A" || read(exe+".old.sig") != "sigA" {
		t.Errorf(".old after passing: %q %q", read(exe+".old"), read(exe+".old.sig"))
	}
	if err := (Replace{Exe: exe, Running: running, RunningSig: []byte("sigB"), Trial: "0.3.1"}).Do(src, sum, size, []byte("sigC")); err != nil {
		t.Fatal(err)
	}
	if passed, err := PassTrial(exe, "0.3.1"); err != nil || !passed {
		t.Fatalf("PassTrial of C: %v %v", passed, err)
	}
	if read(exe) != "C" || read(exe+".sig") != "sigC" || read(exe+".old") != "B" || read(exe+".old.sig") != "sigB" {
		t.Errorf("after C: exe %q sig %q old %q %q", read(exe), read(exe+".sig"), read(exe+".old"), read(exe+".old.sig"))
	}
	for _, f := range []string{".trial", ".prev", ".prev.sig"} {
		if _, err := os.Stat(exe + f); !os.IsNotExist(err) {
			t.Errorf("%s left", f)
		}
	}
	if passed, err := PassTrial(exe, "0.3.1"); passed || err != nil {
		t.Errorf("no trial: %v %v", passed, err)
	}
}

// Review M3: the signature a server serves is the one for the build it runs, found among the
// kept ones; a signature for another build, or by a key not trusted, is none.
func TestSigFor(t *testing.T) {
	cur := newKey(t)
	trust(t, cur)
	dir := t.TempDir()
	exe := filepath.Join(dir, "swbctl")
	r1 := makeRelease(t, cur, "0.3.0")
	r2 := makeRelease(t, cur, "0.3.1")
	os.WriteFile(exe, r2.files["swbctl-linux-amd64"], 0o755) // the file now: 0.3.1
	running := filepath.Join(dir, "running")
	os.WriteFile(running, r1.files["swbctl-linux-amd64"], 0o755) // what runs: 0.3.0
	os.WriteFile(exe+".sig", MarshalUpdateSig(r2.files[ManifestName], r2.files[SignatureName]), 0o644)
	if SigFor(running, exe, Linux("amd64")) != nil {
		t.Error("served 0.3.1's signature for 0.3.0")
	}
	sig1 := MarshalUpdateSig(r1.files[ManifestName], r1.files[SignatureName])
	os.WriteFile(exe+".old.sig", sig1, 0o644)
	if string(SigFor(running, exe, Linux("amd64"))) != string(sig1) {
		t.Error("didn't find the running build's signature")
	}
	if SigFor(running, exe, Linux("arm64")) != nil {
		t.Error("a signature for another CPU")
	}
	trust(t, newKey(t))
	if SigFor(running, exe, Linux("amd64")) != nil {
		t.Error("a signature by a key not trusted")
	}
}

// Review N2 and N4: a crash at any step of an update, or of its trial's end, leaves files the
// next start (PassTrial) makes consistent: the build that runs with its signature beside it, the
// known-good .old with its own signature (or none), nothing half-done. A crash is simulated by
// stopping at the step (crashAt), then "restarting" the build exe holds.
func TestUpdateCrashPoints(t *testing.T) {
	read := func(p string) (string, bool) {
		b, err := os.ReadFile(p)
		return string(b), err == nil
	}
	sumOf := func(b string) (string, int64) {
		s := sha256.Sum256([]byte(b))
		return hex.EncodeToString(s[:]), int64(len(b))
	}
	builds := map[string]string{"A": "0.3.0", "B": "0.3.1"}
	t.Cleanup(func() { crashAt = nil })
	for _, signedA := range []bool{true, false} {
		for _, point := range []string{"trial written", "trial noted", "keeping", "prev sig written", "kept", "sig staged", "sig placed", "placing", "", "prev renamed", "before trial removed"} {
			name := fmt.Sprintf("A signed %v, crash at %q", signedA, point)
			dir := t.TempDir()
			exe := filepath.Join(dir, "swbctl")
			os.WriteFile(exe, []byte("A"), 0o755)
			os.WriteFile(exe+".old", []byte("O"), 0o755)
			os.WriteFile(exe+".old.sig", []byte("sigO"), 0o644)
			var sigA []byte
			if signedA {
				sigA = []byte("sigA")
				os.WriteFile(exe+".sig", sigA, 0o644)
			}
			src := filepath.Join(dir, "upload")
			os.WriteFile(src, []byte("B"), 0o644)
			sum, size := sumOf("B")
			crashAt = func(p string) bool { return p == point }
			err := Replace{Exe: exe, RunningSig: sigA, Trial: "0.3.1"}.Do(src, sum, size, []byte("sigB"))
			if errors.Is(err, errCrash) {
				// stopped in the update: the next start runs whatever exe holds now
			} else if err != nil {
				t.Fatalf("%s: %v", name, err)
			} else if _, err := PassTrial(exe, "0.3.1"); err != nil && !errors.Is(err, errCrash) {
				t.Fatalf("%s: %v", name, err)
			}
			// the restart, with no crash
			crashAt = nil
			running, _ := read(exe)
			if _, err := PassTrial(exe, builds[running]); err != nil {
				t.Fatalf("%s: restart: %v", name, err)
			}
			var want map[string]string // file → content ("" absent)
			switch running {
			case "A": // the update never took: as before it
				want = map[string]string{"": "A", ".sig": string(sigA), ".old": "O", ".old.sig": "sigO"}
			case "B": // it took and passed: A is the known-good .old, with its signature or none
				want = map[string]string{"": "B", ".sig": "sigB", ".old": "A", ".old.sig": string(sigA)}
			default:
				t.Fatalf("%s: exe holds %q", name, running)
			}
			for _, f := range []string{"", ".sig", ".old", ".old.sig", ".prev", ".prev.sig", ".trial"} {
				got, ok := read(exe + f)
				if !ok {
					got = ""
				}
				if got != want[f] {
					t.Errorf("%s: running %s, swbctl%s is %q, want %q", name, running, f, got, want[f])
				}
			}
			ents, _ := os.ReadDir(dir)
			for _, e := range ents {
				if strings.HasSuffix(e.Name(), ".new") {
					t.Errorf("%s: left %s", name, e.Name())
				}
			}
		}
	}
}

// Residual 1, as part of the crash points: an update while the last one is still on trial
// (its server crashed, or hasn't answered its /health yet) is refused before any step, at
// whatever point it would have crashed, so the trial's .prev and the running build's only
// signature stay as they were.
func TestUpdateCrashPointsOpenTrial(t *testing.T) {
	t.Cleanup(func() { crashAt = nil })
	for _, point := range []string{"trial written", "kept", "sig staged", "sig placed", ""} {
		dir := t.TempDir()
		exe := filepath.Join(dir, "swbctl")
		files := map[string]string{"": "B", ".sig": "sigB", ".prev": "A", ".prev.sig": "sigA", ".trial": `{"version":"0.3.1"}`}
		for f, c := range files {
			os.WriteFile(exe+f, []byte(c), 0o644)
		}
		os.WriteFile(filepath.Join(dir, "new"), []byte("C"), 0o644)
		s := sha256.Sum256([]byte("C"))
		crashAt = func(p string) bool { return p == point }
		err := Replace{Exe: exe, RunningSig: []byte("sigB"), Trial: "0.3.2"}.Do(filepath.Join(dir, "new"), hex.EncodeToString(s[:]), 1, []byte("sigC"))
		if !errors.Is(err, ErrTrialOpen) {
			t.Errorf("%q: %v", point, err)
		}
		for f, c := range files {
			if b, _ := os.ReadFile(exe + f); string(b) != c {
				t.Errorf("%q: swbctl%s is %q, want %q", point, f, b, c)
			}
		}
		// B then passes its trial at its start, and the update goes through
		crashAt = nil
		if passed, err := PassTrial(exe, "0.3.1"); !passed || err != nil {
			t.Errorf("%q: PassTrial %v %v", point, passed, err)
		}
		if err := (Replace{Exe: exe, RunningSig: []byte("sigB"), Trial: "0.3.2"}).Do(filepath.Join(dir, "new"), hex.EncodeToString(s[:]), 1, []byte("sigC")); err != nil {
			t.Errorf("%q: after the trial passed: %v", point, err)
		}
	}
}

// Residual 2: swbctl updated as a CLI (no trial): a crash at any step never leaves a signature
// beside a binary it isn't for. The build before is .old with its signature from the start.
func TestSelfUpdateCrashPoints(t *testing.T) {
	sumOf := func(b string) (string, int64) {
		s := sha256.Sum256([]byte(b))
		return hex.EncodeToString(s[:]), int64(len(b))
	}
	t.Cleanup(func() { crashAt = nil })
	for _, point := range []string{"kept", "sig staged", "sig removed", "binary placed", ""} {
		dir := t.TempDir()
		exe := filepath.Join(dir, "swbctl")
		os.WriteFile(exe, []byte("A"), 0o755)
		os.WriteFile(exe+".sig", []byte("sigA"), 0o644)
		src := filepath.Join(dir, "new")
		os.WriteFile(src, []byte("B"), 0o644)
		sum, size := sumOf("B")
		crashAt = func(p string) bool { return p == point }
		err := Replace{Exe: exe, RunningSig: []byte("sigA")}.Do(src, sum, size, []byte("sigB"))
		if err != nil && !errors.Is(err, errCrash) {
			t.Fatalf("%q: %v", point, err)
		}
		bin, _ := os.ReadFile(exe)
		sig, sigErr := os.ReadFile(exe + ".sig")
		if sigErr == nil && string(sig) != "sig"+string(bin) {
			t.Errorf("crash at %q: swbctl is %s beside %s's signature", point, bin, string(sig)[3:])
		}
		if point == "" && (string(bin) != "B" || string(sig) != "sigB") {
			t.Errorf("no crash: %s %q", bin, sig)
		}
		if point != "kept" && point != "" {
			if b, _ := os.ReadFile(exe + ".old.sig"); string(b) != "sigA" {
				t.Errorf("crash at %q: .old.sig is %q", point, b)
			}
		}
	}
}

// Review R1: an update that fails (an error, not a crash) before its binary is placed puts back
// everything it changed, the trial marker included, so the server that is still running takes
// the next update; a retry then succeeds. Both a server's update (on trial) and a CLI's.
func TestUpdateFailurePoints(t *testing.T) {
	snapshot := func(dir string) map[string]string {
		m := map[string]string{}
		ents, _ := os.ReadDir(dir)
		for _, e := range ents {
			if e.Name() == "swbctl.lock" {
				continue // (stays: Do's lock)
			}
			b, _ := os.ReadFile(filepath.Join(dir, e.Name()))
			m[e.Name()] = string(b)
		}
		return m
	}
	t.Cleanup(func() { failAt = nil })
	for _, trialVersion := range []string{"0.3.1", ""} {
		for _, point := range []string{"trial written", "trial noted", "keeping", "prev sig written", "kept", "sig staged", "sig placed", "sig removed", "placing"} {
			name := fmt.Sprintf("trial %q, failing at %q", trialVersion, point)
			dir := t.TempDir()
			exe := filepath.Join(dir, "swbctl")
			os.WriteFile(exe, []byte("A"), 0o755)
			os.WriteFile(exe+".sig", []byte("sigA"), 0o644)
			os.WriteFile(exe+".old", []byte("O"), 0o755)
			os.WriteFile(exe+".old.sig", []byte("sigO"), 0o644)
			src := filepath.Join(dir, "upload")
			os.WriteFile(src, []byte("B"), 0o644)
			sb := sha256.Sum256([]byte("B"))
			sum := hex.EncodeToString(sb[:])
			before := snapshot(dir)
			reached := false
			failAt = func(p string) bool {
				if p == point {
					reached = true
				}
				return p == point
			}
			r := Replace{Exe: exe, RunningSig: []byte("sigA"), Trial: trialVersion}
			err := r.Do(src, sum, 1, []byte("sigB"))
			if !reached {
				if err != nil {
					t.Errorf("%s: %v", name, err)
				}
				continue // (a step of the other path)
			}
			if !errors.Is(err, errFail) {
				t.Fatalf("%s: %v", name, err)
			}
			if after := snapshot(dir); fmt.Sprint(after) != fmt.Sprint(before) {
				t.Errorf("%s: files changed:\n before %v\n after  %v", name, before, after)
			}
			failAt = nil
			if err := r.Do(src, sum, 1, []byte("sigB")); err != nil {
				t.Errorf("%s: the retry: %v", name, err)
			}
			got := snapshot(dir)
			if got["swbctl"] != "B" || got["swbctl.sig"] != "sigB" {
				t.Errorf("%s: after the retry: %v", name, got)
			}
			for f := range got {
				if strings.HasSuffix(f, ".new") || strings.HasSuffix(f, ".undo") {
					t.Errorf("%s: left %s", name, f)
				}
			}
		}
	}
}

// Review S2: where a hard link can't be made (protected_hardlinks, vfat, FUSE), the backups that
// put files back on failure are copies, and a failing update still leaves everything as it was.
func TestUpdateUndoWithoutLinks(t *testing.T) {
	old := linkFile
	linkFile = func(string, string) error { return &os.LinkError{Op: "link", Err: syscall.EPERM} }
	t.Cleanup(func() { linkFile = old; failAt = nil })
	for _, trialVersion := range []string{"0.3.1", ""} {
		dir := t.TempDir()
		exe := filepath.Join(dir, "swbctl")
		files := map[string]string{"": "A", ".sig": "sigA", ".old": "O", ".old.sig": "sigO"}
		for f, c := range files {
			os.WriteFile(exe+f, []byte(c), 0o755)
		}
		os.WriteFile(filepath.Join(dir, "up"), []byte("B"), 0o644)
		sb := sha256.Sum256([]byte("B"))
		failAt = func(p string) bool { return p == "placing" }
		r := Replace{Exe: exe, RunningSig: []byte("sigA"), Trial: trialVersion}
		if err := r.Do(filepath.Join(dir, "up"), hex.EncodeToString(sb[:]), 1, []byte("sigB")); !errors.Is(err, errFail) {
			t.Fatalf("trial %q: %v", trialVersion, err)
		}
		for f, c := range files {
			if b, _ := os.ReadFile(exe + f); string(b) != c {
				t.Errorf("trial %q: swbctl%s is %q, want %q", trialVersion, f, b, c)
			}
		}
		ents, _ := os.ReadDir(dir)
		for _, e := range ents {
			if strings.HasSuffix(e.Name(), ".undo") || e.Name() == "swbctl.trial" || e.Name() == "swbctl.prev" {
				t.Errorf("trial %q: left %s", trialVersion, e.Name())
			}
		}
		failAt = nil
		if err := r.Do(filepath.Join(dir, "up"), hex.EncodeToString(sb[:]), 1, []byte("sigB")); err != nil {
			t.Errorf("trial %q: the retry: %v", trialVersion, err)
		}
	}
}

// Review S3: only a crashed run's own backups are swept, by their exact names and once they are
// a minute old, whatever characters the path holds; and one update of a file runs at a time.
func TestSweepUndoAndLock(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a[b]*?")
	os.MkdirAll(dir, 0o755)
	exe := filepath.Join(dir, "swbctl")
	old := time.Now().Add(-2 * time.Minute)
	swept := []string{"swbctl.123.undo", "swbctl.sig.123.undo", "swbctl.prev.4.undo", "swbctl.prev.sig.5.undo", "swbctl.old.6.undo", "swbctl.old.sig.7.undo"}
	kept := []string{"swbctl.x.undo", "swbctl.12a.undo", "swbctl.undo", "swbctl.trial.1.undo", "swbctl2.1.undo", "other.1.undo", "swbctl.1.undo.bak", "swbctl.1.undo2"}
	for _, n := range append(append([]string{}, swept...), kept...) {
		os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o644)
		os.Chtimes(filepath.Join(dir, n), old, old)
	}
	young := filepath.Join(dir, "swbctl.999.undo") // a running Do's
	os.WriteFile(young, []byte("x"), 0o644)
	sweepUndo(exe, time.Minute)
	for _, n := range swept {
		if _, err := os.Stat(filepath.Join(dir, n)); !os.IsNotExist(err) {
			t.Errorf("%s kept", n)
		}
	}
	for _, n := range append(kept, filepath.Base(young)) {
		if _, err := os.Stat(filepath.Join(dir, n)); err != nil {
			t.Errorf("%s swept", n)
		}
	}
	// the lock: a second Do of the same file is refused while one holds it
	unlock, err := lockUpdate(exe)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(exe, []byte("A"), 0o755)
	os.WriteFile(filepath.Join(dir, "up"), []byte("B"), 0o644)
	sb := sha256.Sum256([]byte("B"))
	if err := (Replace{Exe: exe}).Do(filepath.Join(dir, "up"), hex.EncodeToString(sb[:]), 1, nil); !errors.Is(err, ErrUpdateRunning) {
		t.Errorf("while locked: %v", err)
	}
	unlock()
	if err := (Replace{Exe: exe}).Do(filepath.Join(dir, "up"), hex.EncodeToString(sb[:]), 1, nil); err != nil {
		t.Errorf("once unlocked: %v", err)
	}
}
