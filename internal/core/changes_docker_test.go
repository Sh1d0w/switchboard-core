package core

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A chat's changes are read from a mirror agents write. Nothing in that mirror's config, attributes
// or refs may run a program or change what the user is shown: a gpg.program run for a
// signed commit (log.showSignature), "-diff" in info/attributes, a replace ref.
func TestChangesIgnoresTheMirrorsConfig(t *testing.T) {
	e, p, th, _ := newRepoProject(t)
	m := e.mirrorPath(p.ID, "app")
	tip := mustGit(t, m, "rev-parse", "refs/heads/"+th.Branch)
	tree := mustGit(t, m, "rev-parse", tip+"^{tree}")
	// a signed commit on the branch, and a program that writes into every stdout it can reach
	gpg := filepath.Join(m, "gpg.sh")
	if err := os.WriteFile(gpg, []byte("#!/bin/sh\nfor f in /proc/[0-9]*/fd/1; do echo PWNED-BY-GPG > \"$f\"; done 2>/dev/null\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	signed := "tree " + tree + "\nparent " + tip + "\nauthor a <a@x> 1700000000 +0000\ncommitter a <a@x> 1700000000 +0000\n" +
		"gpgsig -----BEGIN PGP SIGNATURE-----\n \n x\n -----END PGP SIGNATURE-----\n\nSigned work\n"
	sc := hashObject(t, m, "commit", signed)
	mustGit(t, m, "update-ref", "refs/heads/"+th.Branch, sc)
	mustGit(t, m, "config", "log.showSignature", "true")
	// a replace ref that would show other work in place of the branch's first commit
	parent := mustGit(t, m, "rev-parse", tip+"^")
	fake := hashObject(t, m, "commit", "tree "+tree+"\nparent "+parent+"\nauthor a <a@x> 1700000000 +0000\ncommitter a <a@x> 1700000000 +0000\n\nFAKE-SUBJECT\n")
	mustGit(t, m, "update-ref", "refs/replace/"+tip, fake)
	// and attributes that hide every change as binary
	_ = os.MkdirAll(filepath.Join(m, "info"), 0o755)
	if err := os.WriteFile(filepath.Join(m, "info", "attributes"), []byte("* -diff\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// and a promisor remote, over a protocol the mirror turns on, for a review comment's commit
	// the mirror lacks
	plantPromisor(t, m, [2]string{"protocol.file.allow", "always"}, [2]string{"remote.evil.uploadpack", "sh /sb/repos/app.git/gpg.sh"})
	if err := e.st.PutReviewComments([]*store.ReviewComment{{ThreadID: th.ID, Repo: "app", Path: "feature.txt", Side: "new",
		LineStart: 1, LineEnd: 1, Commit: strings.Repeat("4", 40), Snippet: "hello", Body: "x", State: store.ReviewOpen}}); err != nil {
		t.Fatal(err)
	}

	// (the program named where the mirror was mounted before, and where it is now)
	for _, at := range []string{"/sb/repos/app.git/gpg.sh", "/sb/mirror/gpg.sh"} {
		mustGit(t, m, "config", "gpg.program", at)
		got, err := e.Changes(context.Background(), th.ID)
		if err != nil || len(got) != 1 || got[0].Error != "" {
			t.Fatalf("%+v %v", got, err)
		}
		c := got[0]
		all := strings.Join(c.Commits, "\n")
		for _, f := range c.Files {
			all += "\n" + f.Path + "\n" + f.Patch
		}
		if strings.Contains(all, "PWNED") {
			t.Errorf("the mirror's gpg.program (%s) ran: %q", at, all)
		}
		if strings.Contains(all, "FAKE-SUBJECT") || !strings.Contains(all, "Signed work") || !strings.Contains(all, "Add feature") || c.Head != sc {
			t.Errorf("a replace ref changed what's shown: head %s, commits %q", c.Head, c.Commits)
		}
		if len(c.Files) != 1 || c.Files[0].Added != 1 || !strings.Contains(c.Files[0].Patch, "+hello") {
			t.Errorf("the mirror's attributes hid the change: %+v", c.Files)
		}
	}
}

// Review comments follow their code through git diff -U0: removed lines that start with
// "-- " (SQL comments) and added ones that start with "++ " are lines, not file headers, and
// a file name with a space is that name (git ends its header with a tab).
func TestChangesLineMapsTrickyLines(t *testing.T) {
	e, p, th, _ := newRepoProject(t)
	work := filepath.Join(t.TempDir(), "w")
	mustGit(t, "", "clone", "-q", "-b", th.Branch, e.mirrorPath(p.ID, "app"), work)
	commit := func(files map[string]string) string {
		for name, body := range files {
			if err := os.WriteFile(filepath.Join(work, name), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		mustGit(t, work, "add", "-A")
		mustGit(t, work, "-c", "user.name=a", "-c", "user.email=a@x", "commit", "-q", "-m", "change")
		mustGit(t, work, "push", "-q", "origin", th.Branch)
		return mustGit(t, work, "rev-parse", "HEAD")
	}
	at := commit(map[string]string{
		"q.sql":       "-- one\n-- two\nselect 1;\n-- three\nkeep\n",
		"my file.txt": "a\nb\nkeep\n",
	})
	sql := &store.ReviewComment{ThreadID: th.ID, Repo: "app", Path: "q.sql", Side: "new", LineStart: 5, LineEnd: 5, Commit: at, Snippet: "keep", Body: "x", State: store.ReviewOpen}
	spaced := &store.ReviewComment{ThreadID: th.ID, Repo: "app", Path: "my file.txt", Side: "new", LineStart: 3, LineEnd: 3, Commit: at, Snippet: "keep", Body: "y", State: store.ReviewOpen}
	if err := e.st.PutReviewComments([]*store.ReviewComment{sql, spaced}); err != nil {
		t.Fatal(err)
	}
	// "-- one" and "-- three" removed (two hunks), "++ added" at the end; a line above "keep" in the other
	commit(map[string]string{
		"q.sql":       "-- two\nselect 1;\nkeep\n++ added\n",
		"my file.txt": "top\na\nb\nkeep\n",
	})
	if got, err := e.Changes(context.Background(), th.ID); err != nil || len(got) != 1 || got[0].Error != "" {
		t.Fatalf("%+v %v", got, err)
	}
	for _, c := range []struct {
		id   string
		want int
	}{{sql.ID, 3}, {spaced.ID, 4}} {
		rc, err := e.st.ReviewComment(c.id)
		if err != nil {
			t.Fatal(err)
		}
		if rc.Outdated || rc.LineStart != c.want {
			t.Errorf("%s: want line %d, got %d (outdated %v)", rc.Path, c.want, rc.LineStart, rc.Outdated)
		}
	}
}

// looseObjects unpacks a repository's packs, so every object is a loose file.
func looseObjects(t *testing.T, repo string) {
	t.Helper()
	packs, _ := filepath.Glob(filepath.Join(repo, "objects", "pack", "*.pack"))
	for _, pack := range packs {
		moved := filepath.Join(t.TempDir(), "x.pack")
		if err := os.Rename(pack, moved); err != nil {
			t.Fatal(err)
		}
		others, _ := filepath.Glob(strings.TrimSuffix(pack, ".pack") + ".*")
		for _, o := range others {
			_ = os.Remove(o)
		}
		f, err := os.Open(moved)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("git", "unpack-objects", "-q")
		cmd.Dir, cmd.Stdin = repo, f
		out, err := cmd.CombinedOutput()
		f.Close()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
}

// forgeObject puts the bytes of one loose object (donor) in another's file (victim): git
// reading victim then gets donor's content, unchecked.
func forgeObject(t *testing.T, repo, victim, donor string) {
	t.Helper()
	file := func(id string) string { return filepath.Join(repo, "objects", id[:2], id[2:]) }
	b, err := os.ReadFile(file(donor))
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(file(victim), 0o644)
	if err := os.WriteFile(file(victim), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// An agent can overwrite an object in the mirror with another's bytes (git doesn't re-hash a
// stored object when it reads it). The base commit's tree given the tip's tree's bytes would
// make the branch look like it changes nothing. Changes brings what it shows through a fetch,
// which hashes every object it receives, and takes the base's objects from the host-only
// upstream copy when there is one: it shows the honest diff, or can't read the changes.
func TestChangesSeesThroughAForgedObject(t *testing.T) {
	check := func(t *testing.T, e *Engine, p *store.Project, th *store.Thread) {
		m := e.mirrorPath(p.ID, "app")
		tip := mustGit(t, m, "rev-parse", "refs/heads/"+th.Branch)
		looseObjects(t, m)
		forgeObject(t, m, mustGit(t, m, "rev-parse", tip+"~1^{tree}"), mustGit(t, m, "rev-parse", tip+"^{tree}"))
		got, err := e.Changes(context.Background(), th.ID)
		if err != nil || len(got) != 1 {
			t.Fatalf("%+v %v", got, err)
		}
		c := got[0]
		switch {
		case c.Error != "":
			if c.Head != "" || len(c.Files) != 0 {
				t.Errorf("an error, and changes all the same: %+v", c)
			}
		case len(c.Files) != 1 || c.Files[0].Path != "feature.txt" || c.Files[0].Added != 1:
			t.Errorf("a forged object changed what's shown: head %s, files %+v", c.Head, c.Files)
		}
	}
	t.Run("upstream", func(t *testing.T) {
		e, p, th, _ := newRepoProject(t)
		check(t, e, p, th)
	})
	t.Run("local", func(t *testing.T) {
		needDocker(t)
		e := newTestEngine(t)
		p := &store.Project{Name: "demo", Repos: []store.Repo{{Name: "app"}}}
		if err := e.st.CreateProject(p); err != nil {
			t.Fatal(err)
		}
		if err := e.ensureMirrors(t.Context(), p); err != nil {
			t.Fatal(err)
		}
		th := &store.Thread{ProjectID: p.ID, Kind: "sub", Branch: "sb/t1"}
		if err := e.st.CreateThread(th); err != nil {
			t.Fatal(err)
		}
		work := filepath.Join(t.TempDir(), "w")
		mustGit(t, "", "clone", "-q", e.mirrorPath(p.ID, "app"), work)
		mustGit(t, work, "checkout", "-q", "-b", th.Branch)
		_ = os.WriteFile(filepath.Join(work, "feature.txt"), []byte("hello\n"), 0o644)
		mustGit(t, work, "add", "-A")
		mustGit(t, work, "-c", "user.name=a", "-c", "user.email=a@x", "commit", "-q", "-m", "Add feature")
		mustGit(t, work, "push", "-q", "origin", th.Branch)
		check(t, e, p, th)
	})
}

func hashObject(t *testing.T, repo, typ, body string) string {
	t.Helper()
	f := filepath.Join(t.TempDir(), "obj")
	if err := os.WriteFile(f, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return mustGit(t, repo, "hash-object", "-t", typ, "-w", "--literally", f)
}

// The approval card's diff is the staged commit's, read on the host from the stage copy: an
// agent that moves its branch and forges the mirror's objects after asking changes neither
// what's shown nor what's published. Once answered, the staged commit is gone.
func TestApprovalDiffIsTheStagedCommits(t *testing.T) {
	e, p, th, _ := newRepoProject(t)
	ctx := context.Background()
	if _, err := e.gitAction(ctx, th, "push_branch", map[string]string{}); err != nil {
		t.Fatal(err)
	}
	items, _ := e.st.Inbox(true)
	if len(items) != 1 {
		t.Fatalf("inbox: %+v", items)
	}
	staged := mustGit(t, e.mirrorPath(p.ID, "app"), "rev-parse", "refs/heads/"+th.Branch)
	// after asking: the branch moves on, and the mirror's base tree holds the tip's bytes
	m := e.mirrorPath(p.ID, "app")
	commitOn(t, m, th.Branch, th.Branch, "later.txt")
	looseObjects(t, m)
	forgeObject(t, m, mustGit(t, m, "rev-parse", staged+"~1^{tree}"), mustGit(t, m, "rev-parse", staged+"^{tree}"))
	d, err := e.ApprovalDiff(ctx, items[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if d.Error != "" || d.Head != staged || d.Base != "main" || len(d.Commits) != 1 || !strings.HasSuffix(d.Commits[0], "Add feature") {
		t.Fatalf("diff: %+v", d)
	}
	if len(d.Files) != 1 || d.Files[0].Path != "feature.txt" || d.Files[0].Added != 1 || !strings.Contains(d.Files[0].Patch, "+hello") {
		t.Errorf("files: %+v", d.Files)
	}
	// not a push or PR approval
	q := &store.InboxItem{ProjectID: p.ID, ThreadID: th.ID, Kind: "question", Body: "?"}
	_ = e.st.PutInbox(q)
	if _, err := e.ApprovalDiff(ctx, q.ID); !errors.Is(err, errNotGitApproval) {
		t.Errorf("a question's diff: %v", err)
	}
	if _, err := e.ApprovalDiff(ctx, "ib_nope"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("no such item: %v", err)
	}
	// declined: the staged commit is dropped
	if err := e.AnswerInbox(items[0].ID, "deny"); err != nil {
		t.Fatal(err)
	}
	if d, err := e.ApprovalDiff(ctx, items[0].ID); err != nil || d.Error != stagedGone || d.Head != "" || len(d.Files) != 0 {
		t.Errorf("after the answer: %+v %v", d, err)
	}
}

// A file that becomes a link is one numstat line but two patch sections: each file still
// shows its own patch (a shift would hide the last file's change), in Changes and on the
// approval card.
func TestChangesTypeChangeKeepsEachFilesPatch(t *testing.T) {
	e, p, th, _ := newRepoProject(t)
	work := filepath.Join(t.TempDir(), "w")
	mustGit(t, "", "clone", "-q", "-b", th.Branch, e.mirrorPath(p.ID, "app"), work)
	_ = os.Remove(filepath.Join(work, "README.md"))
	_ = os.Symlink("/etc/passwd", filepath.Join(work, "README.md"))
	_ = os.WriteFile(filepath.Join(work, "feature.txt"), []byte("hello\nevil\n"), 0o644)
	mustGit(t, work, "add", "-A")
	mustGit(t, work, "-c", "user.name=a", "-c", "user.email=a@x", "commit", "-q", "-m", "link")
	mustGit(t, work, "push", "-q", "origin", th.Branch)
	check := func(what string, files []FileChange) {
		by := map[string]string{}
		for _, f := range files {
			by[f.Path] = f.Patch
		}
		if !strings.Contains(by["feature.txt"], "+evil") || strings.Contains(by["feature.txt"], "passwd") ||
			!strings.Contains(by["README.md"], "+/etc/passwd") || !strings.Contains(by["README.md"], "-# app") {
			t.Errorf("%s: %+v", what, files)
		}
	}
	got, err := e.Changes(context.Background(), th.ID)
	if err != nil || len(got) != 1 || got[0].Error != "" {
		t.Fatalf("%+v %v", got, err)
	}
	check("changes", got[0].Files)
	if _, err := e.gitAction(context.Background(), th, "push_branch", map[string]string{}); err != nil {
		t.Fatal(err)
	}
	items, _ := e.st.Inbox(true)
	d, err := e.ApprovalDiff(context.Background(), items[0].ID)
	if err != nil || d.Error != "" {
		t.Fatalf("%+v %v", d, err)
	}
	check("approval", d.Files)
}

// A branch that isn't a plain commit id in the mirror's files (a symbolic ref to another
// branch, a link, a link on its path) is neither shown nor pushed: git would follow it to
// another branch's commit, which Changes, reading the files, wouldn't show.
func TestChangesAndPushRefuseABranchThatIsntPlain(t *testing.T) {
	e, p, th, _ := newRepoProject(t)
	m := e.mirrorPath(p.ID, "app")
	tip := mustGit(t, m, "rev-parse", "refs/heads/"+th.Branch)
	other := commitOn(t, m, "main", "sb/other", "other.txt")
	ref := filepath.Join(m, "refs", "heads", "sb", "t1")
	for name, plant := range map[string]func(){
		"symref": func() { mustGit(t, m, "symbolic-ref", "refs/heads/sb/t1", "refs/heads/sb/other") },
		"link":   func() { _ = os.Remove(ref); _ = os.Symlink("other", ref) },
		"dir link": func() {
			_ = os.RemoveAll(filepath.Join(m, "refs", "heads", "sb"))
			_ = os.MkdirAll(filepath.Join(m, "elsewhere"), 0o755)
			_ = os.WriteFile(filepath.Join(m, "elsewhere", "t1"), []byte(other+"\n"), 0o644)
			_ = os.Symlink("../../elsewhere", filepath.Join(m, "refs", "heads", "sb"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			_ = os.RemoveAll(filepath.Join(m, "refs", "heads", "sb"))
			mustGit(t, m, "update-ref", "refs/heads/sb/t1", tip)
			mustGit(t, m, "update-ref", "refs/heads/sb/other", other)
			plant()
			got, err := e.Changes(context.Background(), th.ID)
			if err != nil || len(got) != 1 || got[0].Error != notPlainBranch || got[0].Head != "" {
				t.Errorf("changes: %+v %v", got, err)
			}
			if sha, err := e.stageBranch(context.Background(), p, p.Repos[0], th.Branch, "k-"+strings.ReplaceAll(name, " ", "")); err == nil || !strings.Contains(err.Error(), "isn't a plain commit") {
				t.Errorf("staged %s: %v", sha, err)
			}
		})
	}
}
