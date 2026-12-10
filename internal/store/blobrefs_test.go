package store

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func testSHA(i int) string {
	s := sha256.Sum256([]byte(fmt.Sprint("blob ", i)))
	return hex.EncodeToString(s[:])
}

func TestBlobTokens(t *testing.T) {
	a, b := testSHA(1), testSHA(2)
	for _, c := range []struct {
		in   string
		want []string
	}{
		{`{"sha":"` + a + `"}`, []string{a}},
		{`![x](/api/v1/blobs/` + a + `) and ` + b + ` and ` + a, []string{a, b}},
		{strings.ToUpper(a), []string{a}},                 // (the old LIKE ignored case)
		{a[:63], nil},                                     // too short
		{"\\u003c" + a + "\\u003e", nil},                  // checked below: glued to an escape's digits
		{strings.Repeat("ab", 50) + a + "cd", []string{}}, // data, not ids: its ends only (checked below)
	} {
		got := blobTokens(c.in)
		switch {
		case strings.HasPrefix(c.in, "\\u003c"):
			if !slices.Contains(got, a) || len(got) != 5 { // windows of "003c"+a
				t.Errorf("glued: %d tokens, has the id %v", len(got), slices.Contains(got, a))
			}
		case strings.HasPrefix(c.in, "abab"):
			if len(got) != 2 || got[0] != strings.Repeat("ab", 32) || got[1] != a[2:]+"cd" {
				t.Errorf("long run: %d tokens, want its first and last", len(got))
			}
		default:
			if fmt.Sprint(got) != fmt.Sprint(c.want) && !(len(got) == 0 && len(c.want) == 0) {
				t.Errorf("blobTokens(%.40q) = %v, want %v", c.in, got, c.want)
			}
		}
	}
	if got := blobTokens("x", a, b+" "+a); fmt.Sprint(got) != fmt.Sprint([]string{a, b}) {
		t.Errorf("several texts: %v", got)
	}
}

// refsNow is blob_refs as stored; refsRebuilt what reading every row afresh gives.
func refsNow(t *testing.T, s *Store) []string {
	t.Helper()
	return queryStrings(t, s, `SELECT src || ' ' || owner || ' ' || sha FROM blob_refs ORDER BY 1`)
}

func refsRebuilt(t *testing.T, s *Store) []string {
	t.Helper()
	var out []string
	add := func(src, owner string, texts ...string) {
		for _, sha := range blobTokens(texts...) {
			out = append(out, src+" "+owner+" "+sha)
		}
	}
	rows, err := s.db.Query(`SELECT 'e', CAST(id AS TEXT), payload, '' FROM events
		UNION ALL SELECT 'm', CAST(id AS TEXT), body, attachments FROM mailbox
		UNION ALL SELECT 'i', id, body, '' FROM inbox
		UNION ALL SELECT 'a', artifact_id || '/' || version, content, '' FROM artifact_versions`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var src, owner, x, y string
		if err := rows.Scan(&src, &owner, &x, &y); err != nil {
			t.Fatal(err)
		}
		add(src, owner, x, y)
	}
	slices.Sort(out)
	return out
}

func queryStrings(t *testing.T, s *Store, q string, args ...any) []string {
	t.Helper()
	rows, err := s.db.Query(q, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	return out
}

// likeReferenced is the check blob_refs replaced (a scan of every text), kept as the oracle.
func likeReferenced(t *testing.T, s *Store, sha string) bool {
	t.Helper()
	like := "%" + sha + "%"
	var one int
	return s.db.QueryRow(`SELECT 1 FROM uploads WHERE sha=? LIMIT 1`, sha).Scan(&one) == nil ||
		s.db.QueryRow(`SELECT 1 FROM events WHERE payload LIKE ? LIMIT 1`, like).Scan(&one) == nil ||
		s.db.QueryRow(`SELECT 1 FROM artifact_versions WHERE content LIKE ? LIMIT 1`, like).Scan(&one) == nil ||
		s.db.QueryRow(`SELECT 1 FROM mailbox WHERE body LIKE ? OR attachments LIKE ? LIMIT 1`, like, like).Scan(&one) == nil ||
		s.db.QueryRow(`SELECT 1 FROM inbox WHERE body LIKE ? LIMIT 1`, like).Scan(&one) == nil
}

// Random writes and deletes of everything that can mention a blob: the references kept as
// rows are written always equal a rebuild from the rows, no blob goes while the old full
// check still finds a reference, and once nothing refers to them they all go. (A mention
// written after its blob went keeps nothing: the file is gone, as before.)
func TestBlobRefsFollowTheRows(t *testing.T) {
	s := openTest(t)
	r := rand.New(rand.NewSource(7))
	const nBlobs = 12
	for i := 0; i < nBlobs; i++ {
		if err := s.PutBlob(&Blob{SHA: testSHA(i), Mime: "image/png", Size: 1, Name: "f.png", ProjectID: "p" + strconv.Itoa(i%3)}); err != nil {
			t.Fatal(err)
		}
	}
	mention := func() string {
		switch r.Intn(4) {
		case 0:
			return "nothing here"
		case 1:
			return `{"attachments":[{"sha":"` + testSHA(r.Intn(nBlobs)) + `","name":"f.png"}]}`
		case 2:
			return "see /api/v1/blobs/" + testSHA(r.Intn(nBlobs)) + " and " + testSHA(r.Intn(nBlobs))
		default:
			return "sha256sum: " + testSHA(1000+r.Intn(5)) // (an id that's no blob)
		}
	}
	threads := []string{"t0", "t1", "t2", "t3"}
	var artifacts []string
	var mail []int64
	for step := 0; step < 400; step++ {
		th := threads[r.Intn(len(threads))]
		p := "p" + th[1:]
		var err error
		had := map[int]bool{}
		for i := 0; i < nBlobs; i++ {
			_, err := s.Blob(testSHA(i))
			had[i] = err == nil
		}
		switch r.Intn(9) {
		case 0, 1:
			err = s.AppendEvent(&Event{ProjectID: p, ThreadID: th, Type: "user_message", Payload: []byte(fmt.Sprintf(`{"text":%q}`, mention()))})
		case 2:
			m := &Mail{ThreadID: th, FromThread: "user", Kind: "user", Body: mention()}
			if r.Intn(2) == 0 {
				m.Attachments = []Attachment{{SHA: testSHA(r.Intn(nBlobs)), Name: "f.png"}}
			}
			if err = s.PutMail(m); err == nil {
				mail = append(mail, m.ID)
			}
		case 3:
			err = s.PutInbox(&InboxItem{ProjectID: p, ThreadID: th, Kind: "question", Body: mention()})
		case 4:
			if len(artifacts) > 0 && r.Intn(2) == 0 {
				id := artifacts[r.Intn(len(artifacts))]
				cur, _ := s.Artifact(id, 0)
				if cur != nil {
					_, err = s.UpdateArtifact(id, cur.Version, mention(), "user", "")
				}
			} else {
				a := &Artifact{ProjectID: p, ThreadID: th, Kind: "markdown", Title: "a", Content: mention(), Author: th}
				if err = s.CreateArtifact(a); err == nil {
					artifacts = append(artifacts, a.ID)
				}
			}
		case 5:
			sha := testSHA(r.Intn(nBlobs))
			if err = s.PutUpload(th, sha, "f.png"); err == nil && r.Intn(2) == 0 {
				_, err = s.DropUpload(th, sha)
			}
		case 6:
			if len(mail) > 0 { // a stopped turn's message, reworded (StopMail)
				id := mail[r.Intn(len(mail))]
				var thread string
				_ = s.db.QueryRow(`SELECT thread_id FROM mailbox WHERE id=?`, id).Scan(&thread)
				_, _ = s.db.Exec(`UPDATE mailbox SET delivered=0 WHERE id=?`, id)
				err = s.StopMail(thread, map[int64]string{id: mention()}, 0)
			}
		case 7:
			if len(artifacts) > 0 {
				i := r.Intn(len(artifacts))
				var proj string
				if s.db.QueryRow(`SELECT project_id FROM artifacts WHERE id=?`, artifacts[i]).Scan(&proj) == nil { // (not gone with its chat)
					_, _, err = s.DeleteArtifacts(proj, artifacts[i:i+1])
				}
				artifacts = slices.Delete(artifacts, i, i+1)
			}
		case 8:
			if r.Intn(4) == 0 {
				_, err = s.DeleteThreads([]string{th})
			}
		}
		if err != nil {
			t.Fatalf("step %d: %v", step, err)
		}
		if got, want := refsNow(t, s), refsRebuilt(t, s); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("step %d: blob_refs\n%v\nwant (rebuilt)\n%v", step, got, want)
		}
		for i := 0; i < nBlobs; i++ {
			if _, err := s.Blob(testSHA(i)); had[i] && err != nil && likeReferenced(t, s, testSHA(i)) {
				t.Fatalf("step %d: blob %d went while still referenced", step, i)
			}
		}
	}
	if n := queryStrings(t, s, `SELECT sha FROM blob_unref`); len(n) != 0 {
		t.Fatalf("queue left: %v", n)
	}
	// every chat gone: nothing refers to any blob, and every one of them goes
	gone, err := s.DeleteThreads(threads)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range artifacts {
		var proj string
		_ = s.db.QueryRow(`SELECT project_id FROM artifacts WHERE id=?`, id).Scan(&proj)
		more, err := s.DeleteProject(proj)
		if err != nil {
			t.Fatal(err)
		}
		gone = append(gone, more...)
	}
	for _, p := range []string{"p0", "p1", "p2", "p3"} {
		more, _ := s.DeleteProject(p)
		gone = append(gone, more...)
	}
	if left := queryStrings(t, s, `SELECT sha FROM blobs`); len(left) != 0 {
		t.Fatalf("blobs left once nothing refers to them: %d (removed %d)", len(left), len(gone))
	}
	if left := refsNow(t, s); len(left) != 0 {
		t.Fatalf("references left: %v", left)
	}
}

// A project's own file goes with it; one another project still uses stays, owned by none;
// another project's file only its rows used goes too.
func TestDeleteProjectBlobs(t *testing.T) {
	s := openTest(t)
	own, shared, theirs := testSHA(1), testSHA(2), testSHA(3)
	for sha, p := range map[string]string{own: "p1", shared: "p1", theirs: "p2"} {
		if err := s.PutBlob(&Blob{SHA: sha, Mime: "image/png", Size: 1, Name: "f", ProjectID: p}); err != nil {
			t.Fatal(err)
		}
	}
	for _, e := range []*Event{
		{ProjectID: "p1", ThreadID: "a", Type: "user_message", Payload: []byte(`{"sha":"` + own + `","x":"` + shared + `","y":"` + theirs + `"}`)},
		{ProjectID: "p2", ThreadID: "b", Type: "user_message", Payload: []byte(`{"sha":"` + shared + `"}`)},
	} {
		if err := s.AppendEvent(e); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.CreateThread(&Thread{ID: "a", ProjectID: "p1", Kind: "main"}); err != nil {
		t.Fatal(err)
	}
	gone, err := s.DeleteProject("p1")
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(gone)
	want := []string{own, theirs}
	slices.Sort(want)
	if fmt.Sprint(gone) != fmt.Sprint(want) {
		t.Fatalf("removed %v, want %v", gone, want)
	}
	b, err := s.Blob(shared)
	if err != nil || b.ProjectID != "" {
		t.Fatalf("the shared file: %+v, %v (want kept, owned by none)", b, err)
	}
}

// An existing database gets blob_refs and the artifacts' sizes from its rows once, on open;
// a second open changes nothing.
func TestBlobRefsBackfill(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	a := testSHA(1)
	_ = s.PutBlob(&Blob{SHA: a, Mime: "image/png", Size: 1, Name: "f", ProjectID: "p"})
	_ = s.AppendEvent(&Event{ProjectID: "p", ThreadID: "t", Type: "user_message", Payload: []byte(`{"sha":"` + a + `"}`)})
	_ = s.PutMail(&Mail{ThreadID: "t", FromThread: "user", Kind: "user", Body: "x", Attachments: []Attachment{{SHA: a, Name: "f"}}})
	_ = s.PutInbox(&InboxItem{ProjectID: "p", ThreadID: "t", Kind: "question", Body: "look: /blobs/" + a})
	ar := &Artifact{ProjectID: "p", ThreadID: "t", Kind: "html", Title: "a", Content: `<img src="/api/v1/blobs/` + a + `">é`, Author: "t"}
	_ = s.CreateArtifact(ar)
	want := refsNow(t, s)
	if len(want) != 4 {
		t.Fatalf("refs as written: %v", want)
	}
	// the database as the build before these migrations left it
	for _, q := range []string{
		`DROP TRIGGER blob_refs_events`, `DROP TRIGGER blob_refs_artifacts`, `DROP TRIGGER blob_refs_mailbox`,
		`DROP TRIGGER blob_refs_inbox`, `DROP TRIGGER blob_unref_uploads`, `DROP INDEX uploads_sha`,
		`DROP TRIGGER blob_unref_holds`, `DROP TABLE blob_holds`, `DROP TABLE pending_uploads`,
		`DROP TABLE blob_unref`, `DROP TABLE blob_refs`, `ALTER TABLE artifacts DROP COLUMN size`,
		fmt.Sprintf(`PRAGMA user_version = %d`, SchemaVersion()-2),
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	s.Close()
	for i := 0; i < 2; i++ {
		s, err = Open(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := refsNow(t, s); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("open %d: refs %v, want %v", i+1, got, want)
		}
		var size int64
		if err := s.db.QueryRow(`SELECT size FROM artifacts WHERE id=?`, ar.ID).Scan(&size); err != nil || size != int64(len(ar.Content)) {
			t.Fatalf("open %d: size %d (%v), want %d bytes", i+1, size, err, len(ar.Content))
		}
		var trig int
		_ = s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='trigger' AND name LIKE 'blob_%'`).Scan(&trig)
		if trig != 6 { // (and the holds': bigfiles.go)
			t.Fatalf("open %d: %d triggers", i+1, trig)
		}
		s.Close()
	}
}
