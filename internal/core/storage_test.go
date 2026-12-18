package core

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func writeFile(t *testing.T, path string, size int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The walk counts blocks as du does: hard links once, links never followed, and each file in
// its bucket (a chat's regenerable scratch, its renders, its work, its home).
func TestStorageWalkCountsLikeDu(t *testing.T) {
	dir := t.TempDir()
	chat := filepath.Join(dir, "threads", "t_one")
	writeFile(t, filepath.Join(chat, "work", "repo", "main.go"), 64<<10)
	writeFile(t, filepath.Join(chat, "work", ".scratch", "motion", "promo", "video.js"), 8<<10)
	writeFile(t, filepath.Join(chat, "work", ".scratch", "motion", "promo", ".cache", "clip-a", "00001.jpg"), 256<<10)
	writeFile(t, filepath.Join(chat, "work", ".scratch", "motion", "promo", "stills", "at-1.00.png"), 128<<10)
	writeFile(t, filepath.Join(chat, "work", ".scratch", "motion", ".cache", "music-x.wav"), 512<<10)
	writeFile(t, filepath.Join(chat, "work", ".scratch", "motion", "promo", "out", "promo.mp4"), 1<<20)
	writeFile(t, filepath.Join(chat, "work", ".scratch", "recordings", "flow.mp4"), 300<<10)
	writeFile(t, filepath.Join(chat, "work", ".scratch", "recordings", ".look", "sheet.png"), 40<<10)
	writeFile(t, filepath.Join(chat, "home", ".cache", "go-build", "x"), 200<<10)
	// a hard link counts once; a link to a big file elsewhere isn't followed
	if err := os.Link(filepath.Join(chat, "work", "repo", "main.go"), filepath.Join(chat, "work", "repo", "copy.go")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "outside", "big"), 4<<20)
	if err := os.Symlink(filepath.Join(dir, "outside"), filepath.Join(chat, "work", "link")); err != nil {
		t.Fatal(err)
	}
	z := newSizer(time.Now().Add(time.Minute), dir, "")
	parts := make([]int64, 4)
	if !z.walk(chat, chatBucket, parts) {
		t.Fatal("the walk should be complete")
	}
	near := func(got, want int64, what string) {
		t.Helper()
		if got < want || got > want+64<<10 { // (directories and links take a few blocks)
			t.Errorf("%s: %d, want about %d", what, got, want)
		}
	}
	near(parts[0], 64<<10+8<<10, "work") // main.go once, video.js
	near(parts[1], (256+128+512+40)<<10, "scratch cache")
	near(parts[2], 1<<20+300<<10, "renders")
	near(parts[3], 200<<10, "home")

	// out of time: partial
	late := newSizer(time.Now().Add(-time.Second), dir, "")
	for i := 0; i < 300; i++ {
		writeFile(t, filepath.Join(chat, "home", "many", strings.Repeat("f", 3)+string(rune('a'+i%26))+string(rune('a'+i/26))), 1)
	}
	if late.walk(chat, chatBucket, make([]int64, 4)) || !late.partial {
		t.Error("a walk past its deadline must be partial")
	}
}

func TestScratchClassification(t *testing.T) {
	for rel, want := range map[string]int{
		"work/src/a.go":                              0,
		"work/.scratch/x.log":                        0,
		"work/.scratch/motion/promo/video.js":        0,
		"work/.scratch/motion/promo/.cache/clip-1/1": 1,
		"work/.scratch/motion/promo/stills/at-1.png": 1,
		"work/.scratch/motion/.cache/music-k.json":   1,
		"work/.scratch/recordings/.look/sheet.png":   1,
		"work/.scratch/motion/promo/out/promo.mp4":   2,
		"work/.scratch/recordings/flow.mp4":          2,
		"work/demo.mp4":                              0, // (outside the scratch: the user's work)
		"home/.npm/x":                                3,
		"cfg/start.sh":                               3,
		"":                                           0,
	} {
		if got := chatBucket(rel); got != want {
			t.Errorf("%q: bucket %d, want %d", rel, got, want)
		}
	}
	if scratchRegenerable("motion/.hidden/.cache/x") {
		t.Error("only a video's own folder counts")
	}
}

// A chat's cache clean-up removes only the regenerable directories, never through a link an
// agent planted, and keeps compositions, recordings and renders.
func TestCleanChatScratch(t *testing.T) {
	dir := t.TempDir()
	work := filepath.Join(dir, "work")
	keep := []string{
		filepath.Join(work, ".scratch", "motion", "promo", "video.js"),
		filepath.Join(work, ".scratch", "motion", "promo", "out", "promo.mp4"),
		filepath.Join(work, ".scratch", "recordings", "flow.mp4"),
		filepath.Join(work, ".scratch", "video", "talk", "project.json"),
		filepath.Join(work, ".scratch", "video", "talk", "out", "talk.mp4"),
		filepath.Join(work, ".scratch", "video", "talk", "versions", "v1.json"),
		filepath.Join(work, ".scratch", "video", "talk", "src", "A", "speech.json"),
		filepath.Join(work, "repo", "a.go"),
	}
	for _, f := range keep {
		writeFile(t, f, 1000)
	}
	gone := []string{
		filepath.Join(work, ".scratch", "motion", "promo", ".cache", "clip-a", "00001.jpg"),
		filepath.Join(work, ".scratch", "motion", "promo", "stills", "at-1.png"),
		filepath.Join(work, ".scratch", "motion", ".cache", "music.wav"),
		filepath.Join(work, ".scratch", "recordings", ".look", "sheet.png"),
		filepath.Join(work, ".scratch", "video", "talk", "parts", "abc-def.mp4"),
		filepath.Join(work, ".scratch", "video", "talk", "rparts", "abc-def.mp4"),
		filepath.Join(work, ".scratch", "video", "talk", "look", "look.png"),
	}
	for _, f := range gone {
		writeFile(t, f, 50000)
	}
	// a video folder that's a link to somewhere else: its "cache" there is never touched
	outside := filepath.Join(dir, "outside")
	writeFile(t, filepath.Join(outside, ".cache", "precious"), 10)
	if err := os.Symlink(outside, filepath.Join(work, ".scratch", "motion", "evil")); err != nil {
		t.Fatal(err)
	}
	freed, err := CleanChatScratch(work, "")
	if err != nil {
		t.Fatal(err)
	}
	if freed < 4*50000 {
		t.Errorf("freed %d", freed)
	}
	for _, f := range keep {
		if _, err := os.Stat(f); err != nil {
			t.Errorf("%s should stay: %v", f, err)
		}
	}
	for _, f := range gone {
		if _, err := os.Stat(f); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s should be gone", f)
		}
	}
	if _, err := os.Stat(filepath.Join(outside, ".cache", "precious")); err != nil {
		t.Error("a link's target must never be cleaned")
	}
	// the scratch itself a link: nothing at all
	dir2 := t.TempDir()
	writeFile(t, filepath.Join(dir2, "elsewhere", "motion", ".cache", "x"), 10)
	_ = os.MkdirAll(filepath.Join(dir2, "work"), 0o755)
	_ = os.Symlink(filepath.Join(dir2, "elsewhere"), filepath.Join(dir2, "work", ".scratch"))
	if p := scratchCachePaths(filepath.Join(dir2, "work")); len(p) != 0 {
		t.Errorf("paths through a linked scratch: %v", p)
	}
}

func TestImageRepo(t *testing.T) {
	for ref, want := range map[string][3]string{
		"switchboard/base:abc":                   {"", "switchboard/base", "abc"},
		"127.0.0.1:5000/sb/p-pj_x:0123456789ab":  {"127.0.0.1:5000", "sb/p-pj_x", "0123456789ab"},
		"127.0.0.1:5000/sb/p-pj_x@sha256:ffff":   {"127.0.0.1:5000", "sb/p-pj_x", "sha256:ffff"},
		"moby/buildkit:buildx-stable-1":          {"", "moby/buildkit", "buildx-stable-1"},
		"localhost/x":                            {"localhost", "x", ""},
		"ghcr.io/owner/img@sha256:0011":          {"ghcr.io", "owner/img", "sha256:0011"},
		"switchboard/p-pj_x@sha256:abcdef012345": {"", "switchboard/p-pj_x", "sha256:abcdef012345"},
	} {
		h, r, tag := imageRepo(ref)
		if [3]string{h, r, tag} != want {
			t.Errorf("%s: %q %q %q", ref, h, r, tag)
		}
	}
}

// A build cache record counts toward Tidy once it went unused buildCacheAge (Docker's times).
func TestCacheUnusedFor(t *testing.T) {
	now := time.Date(2026, 12, 18, 17, 0, 0, 0, time.UTC)
	if d := cacheUnusedFor("2026-12-17 16:54:59.15419645 +0000 UTC", "", now); d < buildCacheAge {
		t.Errorf("used a day ago: %v", d)
	}
	if d := cacheUnusedFor("", "2026-12-18 18:30:00 +0200 EET", now); d != 30*time.Minute {
		t.Errorf("never used, created half an hour ago: %v", d)
	}
	if d := cacheUnusedFor("", "", now); d != 0 {
		t.Errorf("no times: %v", d)
	}
}

func TestParseDFAndInspect(t *testing.T) {
	out := `{"Images":[{"Containers":"0","CreatedAt":"2026-12-08 10:19:05 +0200 EET","ID":"sha256:aa","Repository":"127.0.0.1:5555/sb/p-pj_test1","SharedSize":"4.066GB","Size":"4.1GB","Tag":"bbbb","UniqueSize":"31.5MB"},` +
		`{"Containers":"2","ID":"sha256:bb","Repository":"switchboard/base","Size":"4.07GB","Tag":"b6188966a61b","UniqueSize":"N/A"}],` +
		`"BuildCache":[{"Description":"[2/2] RUN /bin/sh -c bash /sb/bootstrap.sh","Size":"1GB","InUse":"false"},{"Description":"pulled from docker.io","Size":"5GB","InUse":"false"},` +
		`{"Description":"RUN npm install -g opencode-ai@1.2","Size":"200MB","InUse":"true"}]}`
	df, err := parseDF(out)
	if err != nil || len(df.Images) != 2 || len(df.BuildCache) != 3 {
		t.Fatalf("%v %+v", err, df)
	}
	if !buildStepsRe.MatchString(df.BuildCache[0].Description) || buildStepsRe.MatchString(df.BuildCache[1].Description) ||
		!buildStepsRe.MatchString(df.BuildCache[2].Description) {
		t.Error("Switchboard's build steps are told from others by their description")
	}
	byID := map[string]*rawImage{"sha256:aa": {ID: "sha256:aa"}}
	parseInspect("sha256:aa\t[\"a:1\",\"b:2\"]\t[\"a@sha256:01\"]\t{\"switchboard\":\"1\",\"switchboard.project\":\"pj_test1\"}\t2026-12-08T08:19:05.522Z\t4097838116\n", byID)
	r := byID["sha256:aa"]
	if len(r.Tags) != 2 || r.Labels["switchboard.project"] != "pj_test1" || r.Size != 4097838116 || rfc3339(r.Created) != "2026-12-08T08:19:05Z" {
		t.Errorf("%+v", r)
	}
	if parseDockerSize("31.5MB") != 31500000 {
		t.Error("df's sizes are decimal")
	}
}

// Images are Switchboard's by name or label; this host's by its label, its pulls' registry
// names, or being a base image; current as the control plane (or the pull) says, else a
// machine's newest build.
func TestClassifyImages(t *testing.T) {
	reg := "127.0.0.1:41000"
	host := "machine:mc_1@abcd"
	imgs := []rawImage{
		{ID: "sha256:base1", Tags: []string{"switchboard/base:c0c000000000"}, Labels: map[string]string{"switchboard": "1", "switchboard.host": host}, Size: 2e9, Unique: 1e6, Containers: 1},
		{ID: "sha256:base0", Tags: []string{"switchboard/base:0d0000000000"}, Labels: map[string]string{"switchboard": "1", "switchboard.host": host}, Size: 2e9, Unique: 3e8},
		{ID: "sha256:pull1", Tags: []string{reg + "/sb/p-pj_a:0123456789ab", reg + "/sb/p-pj_a@sha256:d1"}, Digests: []string{reg + "/sb/p-pj_a@sha256:d1"},
			Labels: map[string]string{"switchboard": "1", "switchboard.host": "local@cp", "switchboard.project": "pj_a"}, Size: 5e9, Unique: 3e9},
		{ID: "sha256:pull0", Digests: []string{reg + "/sb/p-pj_a@sha256:d0"}, Labels: map[string]string{"switchboard": "1", "switchboard.project": "pj_a"}, Size: 5e9, Unique: 2e9},
		{ID: "sha256:built2", Tags: []string{"switchboard/p-pj_b:aaaaaaaaaaaa"}, Labels: map[string]string{"switchboard": "1", "switchboard.host": host, "switchboard.project": "pj_b"},
			Created: "2026-12-08T10:00:00Z", Size: 3e9, Unique: 1e9},
		{ID: "sha256:built1", Tags: []string{"switchboard/p-pj_b:bbbbbbbbbbbb"}, Labels: map[string]string{"switchboard": "1", "switchboard.host": host, "switchboard.project": "pj_b"},
			Created: "2026-12-07T10:00:00Z", Size: 3e9, Unique: 1e9},
		{ID: "sha256:other", Tags: []string{"switchboard/p-pj_b:cccccccccccc"}, Labels: map[string]string{"switchboard": "1", "switchboard.host": "machine:mc_9@ffff", "switchboard.project": "pj_b"},
			Created: "2026-12-09T10:00:00Z", Size: 3e9, Unique: 1e9},
		{ID: "sha256:dangle", Labels: map[string]string{"switchboard": "1", "switchboard.host": host, "switchboard.project": "pj_b"}, Size: 3e9, Unique: 5e8},
		{ID: "sha256:moby", Tags: []string{"moby/buildkit:buildx-stable-1"}, Size: 2e8, Unique: -1},
		// a base another Switchboard built here (a test server), one from before bases were
		// labelled with their host, one pulled here (it carries the control plane's label)
		{ID: "sha256:baseX", Tags: []string{"switchboard/base:e0e000000000"}, Labels: map[string]string{"switchboard": "1", "switchboard.host": "local@test"}, Size: 2e9, Unique: 3e8},
		{ID: "sha256:baseU", Tags: []string{"switchboard/base:f0f000000000"}, Labels: map[string]string{"switchboard": "1"}, Size: 2e9, Unique: 3e8},
		{ID: "sha256:baseP", Tags: []string{"switchboard/base:a0a000000000", reg + "/sb/base:a0a000000000"}, Digests: []string{reg + "/sb/base@sha256:b1"},
			Labels: map[string]string{"switchboard": "1", "switchboard.host": "local@cp"}, Size: 2e9, Unique: 3e8},
		// named like Switchboard's but not by it (a hand-made tag; an unlabelled one)
		{ID: "sha256:handmade", Tags: []string{"switchboard/base:dev"}, Labels: map[string]string{"switchboard": "1", "switchboard.host": host}, Size: 2e9, Unique: 1e8},
		{ID: "sha256:nolabel", Tags: []string{"switchboard/p-pj_b:dddddddddddd"}, Size: 2e9, Unique: 1e8},
		// an untagged base build of this host's (a rebuild under the same tag left it)
		{ID: "sha256:oldbase", Labels: map[string]string{"switchboard": "1", "switchboard.host": host}, Size: 2e9, Unique: 4e8},
		// pulled here, and the control plane on the same Docker has it under its own tag
		{ID: "sha256:both", Tags: []string{reg + "/sb/p-pj_c:0123456789ab", "switchboard/p-pj_c:aaaaaaaaaaaa"}, Digests: []string{reg + "/sb/p-pj_c@sha256:d9"},
			Labels: map[string]string{"switchboard": "1", "switchboard.host": "local@cp", "switchboard.project": "pj_c"}, Size: 5e9, Unique: 1e9},
	}
	o := &StorageOpts{BaseTag: "switchboard/base:c0c000000000", Host: host, Registry: map[string]bool{reg: true}, Pulled: map[string]string{"sb/p-pj_a": "sha256:d1"}}
	sb, foreign := classifyImages(imgs, o)
	by := map[string]ScanImage{}
	for _, im := range sb {
		by[im.ID] = im
	}
	if len(foreign) != 3 || !slices.ContainsFunc(foreign, func(f StorageForeign) bool { return f.Names[0] == "moby/buildkit:buildx-stable-1" && f.Size == 2e8 }) ||
		!slices.ContainsFunc(foreign, func(f StorageForeign) bool { return f.Names[0] == "switchboard/base:dev" }) ||
		!slices.ContainsFunc(foreign, func(f StorageForeign) bool { return f.Names[0] == "switchboard/p-pj_b:dddddddddddd" }) {
		t.Errorf("foreign: %+v", foreign)
	}
	check := func(id, kind, project string, own, pulled, current bool) {
		t.Helper()
		im, ok := by[id]
		if !ok {
			t.Fatalf("%s missing", id)
		}
		if im.Kind != kind || im.Project != project || im.Own != own || im.Pulled != pulled || im.Current != current {
			t.Errorf("%s: %+v", id, im)
		}
	}
	check("sha256:base1", "base", "", true, false, true)
	check("sha256:base0", "base", "", true, false, false)
	check("sha256:pull1", "project", "pj_a", true, true, true)
	check("sha256:pull0", "project", "pj_a", true, true, false)
	check("sha256:built2", "project", "pj_b", true, false, true) // the newest it built
	check("sha256:built1", "project", "pj_b", true, false, false)
	check("sha256:other", "project", "pj_b", false, false, false) // another agent's, though newer
	check("sha256:dangle", "project", "pj_b", true, false, false)
	for _, im := range sb {
		if im.ID == "sha256:pull1" && len(im.Names) != 2 {
			t.Errorf("a name twice: %v", im.Names)
		}
	}
	check("sha256:both", "project", "pj_c", false, true, false) // (removing it would take the control plane's tag)
	check("sha256:baseX", "base", "", false, false, false)
	check("sha256:baseU", "base", "", false, false, false)
	check("sha256:baseP", "base", "", true, true, false)
	check("sha256:oldbase", "base", "", true, false, false)
	if n := by["sha256:oldbase"].Names; len(n) != 0 {
		t.Errorf("untagged: %v", n)
	}
	if n := by["sha256:pull1"].Names; !slices.Contains(n, reg+"/sb/p-pj_a@sha256:d1") || !slices.Contains(n, reg+"/sb/p-pj_a:0123456789ab") {
		t.Errorf("a pull is named by its tag and its digest: %v", n)
	}
	if sb[0].ID != "sha256:pull1" {
		t.Errorf("largest first: %s", sb[0].ID)
	}

	// the control plane says which is current
	cp := &StorageOpts{BaseTag: o.BaseTag, Host: host, ControlPlane: true, Current: map[string]string{"pj_b": "switchboard/p-pj_b:bbbbbbbbbbbb"}}
	sb, _ = classifyImages(imgs[4:6], cp)
	if sb[0].Current == sb[1].Current || !slices.ContainsFunc(sb, func(im ScanImage) bool { return im.ID == "sha256:built1" && im.Current }) {
		t.Errorf("the control plane's current: %+v", sb)
	}
	// a pulled-looking base on the control plane is never its own; its built one is, but an
	// earlier one gets no button there (another Switchboard on this Docker may use it)
	pick := func(ids ...string) (out []rawImage) {
		for _, r := range imgs {
			if slices.Contains(ids, r.ID) {
				out = append(out, r)
			}
		}
		return out
	}
	sb, _ = classifyImages(pick("sha256:base0", "sha256:baseP"), cp)
	if len(sb) != 2 {
		t.Fatalf("control plane bases: %+v", sb)
	}
	for _, im := range sb {
		why := ImageCleanRefusal(&im, true)
		if im.ID == "sha256:base0" && (!im.Own || !strings.Contains(why, "may use it")) || im.ID == "sha256:baseP" && im.Own {
			t.Errorf("control plane base %s: own %v, %q", im.ID, im.Own, why)
		}
	}
	// the base image's id unreadable: whether a project image is current isn't known
	cp.CurrentUnknown = true
	sb, _ = classifyImages(imgs[4:6], cp)
	for _, im := range sb {
		if im.Current || !im.CurrentUnknown || !strings.Contains(ImageCleanRefusal(&im, true), "can't tell") {
			t.Errorf("unknown: %+v", im)
		}
	}
}

func TestImageCleanRefusal(t *testing.T) {
	for _, c := range []struct {
		im   *ScanImage
		want string
	}{
		{nil, "gone"},
		{&ScanImage{Kind: "project", Own: false}, "another Switchboard"},
		{&ScanImage{Kind: "base", Own: true, Current: true}, "current base"},
		{&ScanImage{Kind: "project", Own: true, Containers: 1}, "container uses it"},
		{&ScanImage{Kind: "base", Own: true}, ""},
		{&ScanImage{Kind: "project", Own: true, Current: true}, ""},
		{&ScanImage{Kind: "project", Own: true, CurrentUnknown: true}, "can't tell"},
	} {
		got := ImageCleanRefusal(c.im, false)
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%+v: %q, want %q", c.im, got, c.want)
		}
	}
}

// A machine keeps a project for the chats that hold a workspace there (or run, or are on their
// way), and for three days after its last chat there was active; a fully freed, older project
// goes with its image.
func TestGCKeepRules(t *testing.T) {
	now := time.Now()
	ms := func(d time.Duration) int64 { return now.Add(-d).UnixMilli() }
	threads := []store.Thread{
		{ID: "t_hold", ProjectID: "pj_hold", MachineID: "mc_1", Updated: ms(30 * 24 * time.Hour)},
		{ID: "t_recent", ProjectID: "pj_recent", MachineID: "mc_1", Updated: ms(2 * 24 * time.Hour)},
		{ID: "t_old", ProjectID: "pj_old", MachineID: "mc_1", Updated: ms(4 * 24 * time.Hour)},
		{ID: "t_coming", ProjectID: "pj_coming", MachineID: "mc_2", Updated: ms(9 * 24 * time.Hour)},
		{ID: "t_else", ProjectID: "pj_else", MachineID: "mc_2", Updated: ms(time.Hour)},
	}
	keeps := func(t *store.Thread) bool { return t.ID == "t_hold" } // (the others finished and freed)
	tk, pk := gcKeep("mc_1", threads, keeps, map[string]bool{"t_coming": true}, now)
	slices.Sort(tk)
	if !slices.Equal(tk, []string{"t_coming", "t_hold"}) {
		t.Errorf("threads kept: %v", tk)
	}
	for p, want := range map[string]bool{"pj_hold": true, "pj_recent": true, "pj_old": false, "pj_coming": true, "pj_else": false} {
		if pk[p] != want {
			t.Errorf("%s kept: %v, want %v", p, pk[p], want)
		}
	}
}

// The keep lists as a machine's gc is told them, from the chats as they are: machineKeeps
// (a chat not finished, or whose disk isn't freed, keeps its copy), the grace for its project,
// and a chat on its way there.
func TestGCKeepListsFromChats(t *testing.T) {
	e := newTestEngine(t)
	m, _, err := e.CreateMachine("worker", nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(e.cfg.DataDir, "db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	type want struct{ thread, project bool }
	cases := map[string]want{}
	ids := map[string]*store.Thread{}
	mk := func(name string, archived, done bool, disk string, age time.Duration, machine string, w want) {
		p := &store.Project{Name: name}
		if err := e.st.CreateProject(p); err != nil {
			t.Fatal(err)
		}
		th := &store.Thread{ProjectID: p.ID, Kind: "chat", Title: name}
		if err := e.st.CreateThread(th); err != nil {
			t.Fatal(err)
		}
		_ = e.st.SetThreadMachine(th.ID, machine)
		if archived {
			_ = e.st.SetArchived(th.ID, true)
		}
		if done {
			_, _ = e.st.SetThreadDone(th.ID, "user")
		}
		if disk != "" {
			_, _ = e.st.SetThreadDisk(th.ID, disk)
		}
		if _, err := db.Exec(`UPDATE threads SET updated=? WHERE id=?`, time.Now().Add(-age).UnixMilli(), th.ID); err != nil {
			t.Fatal(err)
		}
		cases[name], ids[name] = w, th
	}
	day := 24 * time.Hour
	mk("open, long idle", false, false, "", 30*day, m.ID, want{true, true})
	mk("done, freed, 2 days", true, true, "freed", 2*day, m.ID, want{false, true}) // (the grace)
	mk("done, freed, 4 days", true, true, "freed", 4*day, m.ID, want{false, false})
	mk("done, kept", true, true, "kept", 40*day, m.ID, want{true, true})
	mk("archived 5 minutes ago (not finished yet)", true, false, "freed", 5*time.Minute, m.ID, want{true, true})
	mk("elsewhere", false, false, "", time.Hour, "mc_other", want{false, false})
	mk("on its way here", false, false, "", 9*day, "mc_other", want{true, true})
	_ = e.st.SetThreadStatus(ids["on its way here"].ID, "starting")
	e.reserve(ids["on its way here"].ID, m.ID)

	threads, projects := e.gcKeepLists(m.ID)
	for name, w := range cases {
		th := ids[name]
		if got := slices.Contains(threads, th.ID); got != w.thread {
			t.Errorf("%s: thread kept %v, want %v", name, got, w.thread)
		}
		if got := slices.Contains(projects, th.ProjectID); got != w.project {
			t.Errorf("%s: project kept %v, want %v", name, got, w.project)
		}
	}
}

// Clean-ups on the control plane's own storage: a chat's regenerable caches (not while it
// runs), a project's package cache, never its copy; an image only by a valid id it can find;
// a tidy needs no report (it works while a scan can't be read: here, without Docker).
func TestCleanLocal(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "Local"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	th := &store.Thread{ProjectID: p.ID, Kind: "chat", Title: "idle"}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(e.threadDir(th.ID), "work")
	writeFile(t, filepath.Join(work, ".scratch", "motion", ".cache", "music.wav"), 1<<20)
	writeFile(t, filepath.Join(work, ".scratch", "motion", "intro", "video.js"), 100)
	writeFile(t, filepath.Join(e.projectDir(p.ID), "cache", "npm", "x"), 1<<20)
	writeFile(t, filepath.Join(e.projectDir(p.ID), "repos", "r.git", "HEAD"), 10)

	res, err := e.cleanLocal(t.Context(), "chat_cache", th.ID) // (CleanStorage checks the report first: that needs Docker)
	if err != nil || res.Freed < 1<<20 {
		t.Fatalf("chat cache: %+v %v", res, err)
	}
	if _, err := os.Stat(filepath.Join(work, ".scratch", "motion", ".cache")); !errors.Is(err, os.ErrNotExist) {
		t.Error("the motion cache goes")
	}
	if _, err := os.Stat(filepath.Join(work, ".scratch", "motion", "intro", "video.js")); err != nil {
		t.Error("the composition stays")
	}
	if res, err := e.cleanLocal(t.Context(), "project_cache", p.ID); err != nil || res.Freed < 1<<20 {
		t.Errorf("project cache: %+v %v", res, err)
	}
	var refused *CleanRefused
	if _, err := e.cleanLocal(t.Context(), "project", p.ID); !errors.As(err, &refused) {
		t.Errorf("the server's own copy: %v", err)
	}
	if _, err := os.Stat(filepath.Join(e.projectDir(p.ID), "repos", "r.git", "HEAD")); err != nil {
		t.Error("the project's repositories stay")
	}
	if _, err := e.cleanLocal(t.Context(), "image", "../../x"); err == nil {
		t.Error("a bad image id")
	}
	if _, err := e.cleanLocal(t.Context(), "chat_cache", "../x"); err == nil {
		t.Error("a bad chat id")
	}
	if _, err := e.CleanStorage(t.Context(), store.LocalMachine, "everything", ""); err == nil {
		t.Error("an unknown kind")
	}
	if _, err := e.MachineStorage(t.Context(), store.LocalMachine, true); err == nil {
		t.Skip("Docker is reachable: the no-report tidy needs a failing scan")
	}
	if res, err := e.CleanStorage(t.Context(), store.LocalMachine, "tidy", ""); err != nil || res.Done == "" {
		t.Errorf("a tidy without a report: %+v %v", res, err)
	}
}

// The report joins a machine's scan with the chats: a project or image with a running chat,
// a project whose chats keep a workspace there, the control plane's own copy, a running
// chat's caches are never offered; the rest say what cleaning them means.
func TestStorageReportGuards(t *testing.T) {
	e := newTestEngine(t)
	m, _, err := e.CreateMachine("worker", nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	mk := func(name string) *store.Project {
		p := &store.Project{Name: name}
		if err := e.st.CreateProject(p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	pRun, pHeld, pFree, pAway := mk("Running"), mk("Held"), mk("Harbor Lights"), mk("Elsewhere")
	chat := func(p *store.Project, finishedFreed bool) *store.Thread {
		th := &store.Thread{ProjectID: p.ID, Kind: "chat", Title: "chat of " + p.Name}
		if err := e.st.CreateThread(th); err != nil {
			t.Fatal(err)
		}
		_ = e.st.SetThreadMachine(th.ID, m.ID)
		if finishedFreed {
			_ = e.st.SetArchived(th.ID, true)
			_, _ = e.st.SetThreadDone(th.ID, "user")
		}
		return th
	}
	tRun, tHeld := chat(pRun, false), chat(pHeld, false)
	chat(pFree, true)
	img := func(id, pid string, current bool) ScanImage {
		return ScanImage{ID: "sha256:" + strings.Repeat(id, 64), Names: []string{"127.0.0.1:1/sb/p-" + pid + ":x"}, Kind: "project", Project: pid,
			Own: true, Pulled: true, Current: current, Size: 5 << 30, Unique: 3 << 30}
	}
	scan := &StorageScan{Taken: time.Now().UnixMilli(), Running: []string{tRun.ID},
		Images: []ScanImage{img("a", pRun.ID, true), img("b", pHeld.ID, true), img("c", pFree.ID, true), img("f", pAway.ID, true),
			{ID: "sha256:" + strings.Repeat("d", 64), Names: []string{"switchboard/base:cur"}, Kind: "base", Own: true, Current: true, Size: 2 << 30, Unique: 1 << 20},
			{ID: "sha256:" + strings.Repeat("e", 64), Names: []string{"switchboard/p-pj_zz:x"}, Kind: "project", Project: "pj_zz", Size: 1 << 30, Unique: 1 << 30}},
		Projects: []ScanProject{{ID: pRun.ID, Parts: ProjectParts{Repos: 1 << 30, Cache: 1 << 20}}, {ID: pHeld.ID, Parts: ProjectParts{Repos: 1 << 30}},
			{ID: pFree.ID, Parts: ProjectParts{Repos: 13 << 30, Cache: 2 << 30}}},
		Chats: []ScanChat{{ID: tRun.ID, Parts: ChatParts{Work: 1 << 20, ScratchCache: 1 << 20}}, {ID: tHeld.ID, Parts: ChatParts{Work: 1 << 20, ScratchCache: 5 << 20}},
			{ID: "t_orphan", Parts: ChatParts{Work: 1 << 20}}},
	}
	r := e.storageReport(m.ID, scan)
	img2 := map[string]StorageImage{}
	for _, im := range r.Images {
		img2[im.Project+"/"+im.Kind] = im
	}
	if c := img2[pRun.ID+"/project"].Clean; c.OK || !strings.Contains(c.WhyNot, "running") {
		t.Errorf("running project's image: %+v", c)
	}
	if c := img2[pHeld.ID+"/project"].Clean; !c.OK || !strings.Contains(c.Note, "built here next time") {
		t.Errorf("a held project's image may go (built here again): %+v", c)
	}
	if c := img2["/base"].Clean; c.OK {
		t.Error("the current base is never offered")
	}
	if c := img2["pj_zz/project"].Clean; c.OK || !strings.Contains(c.WhyNot, "another Switchboard") {
		t.Errorf("another's image: %+v", c)
	}
	if img2[pFree.ID+"/project"].ProjectName != "Harbor Lights" {
		t.Error("project names come from the control plane")
	}
	proj := map[string]StorageProject{}
	for _, p := range r.Projects {
		proj[p.ID] = p
	}
	if c := proj[pRun.ID].Clean; c.OK || !strings.Contains(c.WhyNot, "running") {
		t.Errorf("running: %+v", c)
	}
	if c := proj[pHeld.ID].Clean; c.OK || !strings.Contains(c.WhyNot, "keeps its workspace") {
		t.Errorf("held: %+v", c)
	}
	if p := proj[pFree.ID]; !p.Clean.OK || p.ChatsHere.Freed != 1 || p.LastActive == "" || !p.CleanCache.OK {
		t.Errorf("a fully freed project may go: %+v", p)
	}
	if c := proj[pHeld.ID].CleanCache; c.OK {
		t.Error("an empty cache has nothing to clear")
	}
	chats := map[string]StorageChat{}
	for _, c := range r.Chats {
		chats[c.ID] = c
	}
	if c := chats[tRun.ID]; c.State != "running" || c.CleanCache.OK {
		t.Errorf("a running chat's caches stay: %+v", c)
	}
	if c := chats[tHeld.ID]; c.State != "idle" || !c.CleanCache.OK || c.Title != "chat of Held" {
		t.Errorf("idle chat: %+v", c)
	}
	if chats["t_orphan"].State != "deleted" {
		t.Error("a chat the control plane doesn't know is deleted")
	}
	// current images and package caches aren't counted (chats start from them), but for a
	// project no chat keeps here (Tidy takes its image); the freed project's copy, the idle
	// chat's scratch cache and the deleted chat's copy are
	if want := int64(3<<30) + 13<<30 + 5<<20 + 1<<20; r.Totals.Reclaimable != want {
		t.Errorf("reclaimable %d, want %d", r.Totals.Reclaimable, want)
	}
	// Tidy keeps the project its chat used within keepGrace, and the chats that keep a copy
	if want := int64(3<<30) + 1<<20; r.Totals.Tidy != want {
		t.Errorf("tidy %d, want %d", r.Totals.Tidy, want)
	}

	// the control plane's own copy is never offered
	local := e.storageReport(store.LocalMachine, &StorageScan{Projects: []ScanProject{{ID: pFree.ID, Parts: ProjectParts{Repos: 1}}}})
	if c := local.Projects[0].Clean; c.OK || !strings.Contains(c.WhyNot, "server's own copy") {
		t.Errorf("local project: %+v", c)
	}
	// here too, Tidy takes the current image of a project no chat runs here
	away := ScanImage{ID: "sha256:" + strings.Repeat("g", 64), Names: []string{"switchboard/p-" + pAway.ID + ":x"}, Kind: "project", Project: pAway.ID,
		Own: true, Current: true, Size: 5 << 30, Unique: 3 << 30}
	if local := e.storageReport(store.LocalMachine, &StorageScan{Images: []ScanImage{away}}); local.Totals.Tidy != 3<<30 {
		t.Errorf("local unused project image: tidy %d", local.Totals.Tidy)
	}
	// a deleted chat's folder counts here once Tidy would remove it (orphanAfter)
	old := filepath.Join(e.cfg.DataDir, "threads", "t_oldgone")
	if err := os.MkdirAll(filepath.Join(e.cfg.DataDir, "threads", "t_newgone"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(old, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(old, time.Now().Add(-2*orphanAfter), time.Now().Add(-2*orphanAfter)); err != nil {
		t.Fatal(err)
	}
	local = e.storageReport(store.LocalMachine, &StorageScan{Chats: []ScanChat{
		{ID: "t_oldgone", Parts: ChatParts{Work: 3 << 20}}, {ID: "t_newgone", Parts: ChatParts{Work: 7 << 20}}}})
	if local.Totals.Tidy != 3<<20 || local.Totals.Reclaimable != 3<<20 {
		t.Errorf("local deleted chats: tidy %d, reclaimable %d", local.Totals.Tidy, local.Totals.Reclaimable)
	}

	// a clean-up the report doesn't offer is refused before anything runs (409)
	e.storageReads.Store(m.ID, &storageRead{s: scan, at: time.Now()})
	_, err = e.CleanStorage(t.Context(), m.ID, "project", pHeld.ID)
	var refused *CleanRefused
	if !errors.As(err, &refused) || !strings.Contains(refused.Why, "workspace") {
		t.Errorf("held project clean: %v", err)
	}
	if _, err := e.CleanStorage(t.Context(), m.ID, "chat_cache", tRun.ID); !errors.As(err, &refused) {
		t.Errorf("running chat clean: %v", err)
	}
	if _, err := e.CleanStorage(t.Context(), m.ID, "image", "sha256:"+strings.Repeat("9", 64)); !errors.As(err, &refused) {
		t.Errorf("unknown image: %v", err)
	}
	if _, err := e.CleanStorage(t.Context(), m.ID, "everything", ""); err == nil || errors.As(err, &refused) {
		t.Errorf("unknown kind: %v", err)
	}
}

// A machine's scan is bounded before it's used: bad ids and kinds are dropped.
func TestStorageScanTidy(t *testing.T) {
	s := &StorageScan{
		Images:   []ScanImage{{ID: "sha256:" + strings.Repeat("a", 64), Kind: "project", Project: "../x"}, {ID: "nope", Kind: "base"}, {ID: "sha256:" + strings.Repeat("b", 64), Kind: "base", Unique: 9, Size: 5}},
		Projects: []ScanProject{{ID: "../../etc"}, {ID: "pj_ok"}},
		Chats:    []ScanChat{{ID: "t ok"}, {ID: "t_ok"}},
		Disk:     StorageDisk{Total: 10, Free: 20, Used: 30},
	}
	s.tidy()
	if len(s.Images) != 1 || s.Images[0].Unique != 5 || len(s.Projects) != 1 || len(s.Chats) != 1 || s.Disk.Free != 10 {
		t.Errorf("%+v", s)
	}
}
