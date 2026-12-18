package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// A machine's storage, item by item: what Switchboard keeps on its disk (images, its build
// cache, project copies, chat workspaces, its own files) and the clean-ups the app offers for
// each (Settings → Machines → a machine → Storage). The machine (or the control plane, for
// itself) collects the facts: sizes, Docker's images, what runs (CollectStorage). It knows no
// names, titles or chat states; the control plane adds those and decides which clean-ups each
// item offers (storagereport.go). Every clean-up is checked again where it runs.
//
// Sizes are what the files take on disk (blocks, as du counts them): hard links once, other
// filesystems mounted inside not at all, links never followed. What this user can't read
// (root-owned leftovers of older chats) is measured in a one-shot root container that mounts
// the directory read-only; an item that still couldn't be read, or that the time budget cut
// short, is marked partial.

// StorageScan is what a machine reports of its storage.
type StorageScan struct {
	Taken      int64             `json:"taken"` // unix ms
	Partial    bool              `json:"partial"`
	Disk       StorageDisk       `json:"disk"`
	Images     []ScanImage       `json:"images"`
	BuildCache StorageBuildCache `json:"build_cache"`
	Projects   []ScanProject     `json:"projects"`
	Chats      []ScanChat        `json:"chats"`
	Other      []StorageOther    `json:"other"`
	Foreign    []StorageForeign  `json:"foreign"`
	Running    []string          `json:"running"` // chats whose container runs here
	Busy       []string          `json:"busy"`    // chats and projects with a start or a command under way here
}

// StorageDisk is the filesystem images and containers go on (Docker's data root, else
// Switchboard's data, else /), in bytes.
type StorageDisk struct {
	Path  string `json:"path"`
	Total uint64 `json:"total"`
	Used  uint64 `json:"used"`
	Free  uint64 `json:"free"`
}

// ScanImage is one of Switchboard's images, once per image id with all its names.
type ScanImage struct {
	ID      string   `json:"id"`
	Names   []string `json:"names"`
	Kind    string   `json:"kind"` // base | project
	Project string   `json:"project,omitempty"`
	Own     bool     `json:"own"`     // this Switchboard's (not another's on the same Docker)
	Pulled  bool     `json:"pulled"`  // pulled from the control plane's registry (not built here)
	Current bool     `json:"current"` // the one a chat would start from now
	// CurrentUnknown: whether it's current can't be told now (a project image on the
	// control plane while its base image's id can't be read)
	CurrentUnknown bool   `json:"current_unknown,omitempty"`
	Containers     int    `json:"containers"`
	Size           int64  `json:"size"`
	Unique         int64  `json:"unique"` // what removing it frees (its layers no other image has)
	Created        string `json:"created"`
}

type StorageBuildCache struct {
	Size        int64        `json:"size"`
	Reclaimable int64        `json:"reclaimable"`
	Stale       int64        `json:"stale,omitempty"` // (additive) unused buildCacheAge: what Tidy prunes
	Clean       *CleanOption `json:"clean,omitempty"` // (the report's; a scan has none)
}

type ProjectParts struct {
	Repos    int64 `json:"repos"`
	Upstream int64 `json:"upstream"`
	Cache    int64 `json:"cache"`
	Build    int64 `json:"build"`
	Other    int64 `json:"other"`
}

func (p ProjectParts) total() int64 { return p.Repos + p.Upstream + p.Cache + p.Build + p.Other }

type ChatParts struct {
	Work         int64 `json:"work"`
	ScratchCache int64 `json:"scratch_cache"` // regenerable: motion and recording caches, stills
	Renders      int64 `json:"renders"`       // videos in /work/.scratch (no button: the user may want them)
	Home         int64 `json:"home"`          // the agent's home (tool caches) and configuration
}

func (p ChatParts) total() int64 { return p.Work + p.ScratchCache + p.Renders + p.Home }

type ScanProject struct {
	ID      string       `json:"id"`
	Parts   ProjectParts `json:"parts"`
	Partial bool         `json:"partial,omitempty"`
}

type ScanChat struct {
	ID      string    `json:"id"`
	Parts   ChatParts `json:"parts"`
	Partial bool      `json:"partial,omitempty"`
}

type StorageOther struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

type StorageForeign struct {
	Names []string `json:"names"`
	Size  int64    `json:"size"`
}

// StorageOpts is what a collector needs to know of the host it runs on.
type StorageOpts struct {
	DataDir  string
	BaseTag  string            // the current base image (switchboard/base:<hash>)
	Host     string            // its containers' and project images' switchboard.host
	Registry map[string]bool   // the registry names its pulls are under (a machine's proxy, now and before)
	Pulled   map[string]string // repository (sb/p-<project>) -> the digest it pulled last (a machine)
	Current  map[string]string // project -> its current image's tag (the control plane)
	Other    []string          // entries of DataDir shown as Switchboard's other files
	// ControlPlane: Current says which project images are current; a machine's are its
	// projects' newest (or the pulled one)
	ControlPlane bool
	// CurrentUnknown: which project images are current can't be told (the control plane
	// couldn't read its base image's id)
	CurrentUnknown bool
	Budget         time.Duration // for measuring directories; what's left is partial
}

// storageIDRe: the directory names that are chats and projects (as Switchboard makes ids).
var storageIDRe = lazyRegexp(`^[A-Za-z0-9_]{3,40}$`)

// CollectStorage measures Switchboard's storage on this host.
func CollectStorage(ctx context.Context, o StorageOpts) (*StorageScan, error) {
	if o.Budget <= 0 {
		o.Budget = 40 * time.Second
	}
	s := &StorageScan{Taken: time.Now().UnixMilli(), Images: []ScanImage{}, Projects: []ScanProject{}, Chats: []ScanChat{},
		Other: []StorageOther{}, Foreign: []StorageForeign{}, Running: []string{}, Busy: []string{}}
	dctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	root := ""
	if out, err := docker(dctx, "info", "--format", "{{.DockerRootDir}}"); err == nil {
		root = strings.TrimSpace(out)
	}
	cancel()
	if d, ok := placementDisk(hostDisks(o.DataDir, root)); ok {
		s.Disk = StorageDisk{Path: d.Mount, Total: d.Total, Used: d.Used, Free: d.Free}
	}
	ictx, cancel := context.WithTimeout(ctx, 60*time.Second)
	imgs, cache, err := dockerImages(ictx)
	cancel()
	if err != nil {
		return nil, fmt.Errorf("docker: %v", err)
	}
	s.Images, s.Foreign = classifyImages(imgs, &o)
	s.BuildCache = cache
	if running, err := runningChats(ctx, o.Host, o.DataDir); err == nil {
		for id := range running {
			s.Running = append(s.Running, id)
		}
		slices.Sort(s.Running)
	}
	z := newSizer(time.Now().Add(o.Budget), o.DataDir, o.BaseTag)
	s.Projects, s.Chats, s.Other = z.measureData(ctx, o)
	s.Partial = z.partial
	return s, nil
}

// ---------- directories ----------

// sizer adds up files as du does, within a deadline.
type sizer struct {
	deadline time.Time
	dev      uint64 // the data directory's filesystem: others mounted inside are skipped
	seen     map[[2]uint64]bool
	cleaner  string // the image a root du runs in ("": none)
	partial  bool
	n        int
}

func newSizer(deadline time.Time, dataDir, cleaner string) *sizer {
	z := &sizer{deadline: deadline, seen: map[[2]uint64]bool{}, cleaner: cleaner}
	if st, err := os.Stat(dataDir); err == nil {
		if sys, ok := st.Sys().(*syscall.Stat_t); ok {
			z.dev = uint64(sys.Dev)
		}
	}
	return z
}

// maxLinks bounds the hard-link map of one walk: past it, a multi-linked file counts each
// time it's met (rare: hard links in a workspace are git's packs and some caches').
const maxLinks = 200_000

// walk adds dir's files (and directories) into out by bucket(rel); rel is relative to dir,
// with "/". complete: everything was read in time. dir itself must be a real directory.
// Folders it can't read (root-owned leftovers) are measured as root, each credited to its
// own bucket; when that can't be done the result is partial.
func (z *sizer) walk(dir string, bucket func(rel string) int, out []int64) (complete bool) {
	if st, err := os.Lstat(dir); err != nil || !st.IsDir() {
		return err != nil && errors.Is(err, fs.ErrNotExist)
	}
	clear(z.seen) // (per item: what du of that item would count)
	var denied []string
	late := false
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) { // (removed meanwhile: nothing to count)
				denied = append(denied, path)
			}
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if z.n++; z.n%256 == 0 && time.Now().After(z.deadline) {
			late = true
			return fs.SkipAll
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		sys, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return nil
		}
		if d.IsDir() && z.dev != 0 && uint64(sys.Dev) != z.dev && path != dir {
			return fs.SkipDir // another filesystem mounted here
		}
		if !d.IsDir() && sys.Nlink > 1 && len(z.seen) < maxLinks {
			k := [2]uint64{uint64(sys.Dev), uint64(sys.Ino)}
			if z.seen[k] {
				return nil
			}
			z.seen[k] = true
		}
		rel, _ := filepath.Rel(dir, path)
		out[bucket(filepath.ToSlash(rel))] += int64(sys.Blocks) * 512
		return nil
	})
	if late {
		z.partial = true
		return false
	}
	if len(denied) > 0 {
		rels := make([]string, len(denied))
		for i, p := range denied {
			rels[i], _ = filepath.Rel(dir, p)
			rels[i] = filepath.ToSlash(rels[i])
		}
		sizes, ok := z.rootDU(dir, rels)
		if !ok {
			z.partial = true
			return false
		}
		for i, rel := range rels {
			out[bucket(rel)] += sizes[i] // (its own entry was counted already: a block or so twice)
		}
	}
	return true
}

// rootDU measures folders of dir as root (rels, relative to it), in one one-shot container
// that mounts dir read-only (no network, only the right to read). In bytes, in rels' order.
func (z *sizer) rootDU(dir string, rels []string) ([]int64, bool) {
	if z.cleaner == "" || time.Now().After(z.deadline) || len(rels) == 0 {
		return nil, false
	}
	if len(rels) > 200 { // (a command line's worth)
		return nil, false
	}
	ctx, cancel := context.WithDeadline(context.Background(), z.deadline)
	defer cancel()
	args := []string{"run", "--rm", "--pull=never", "--network", "none", "--user", "0:0",
		"--cap-drop", "ALL", "--cap-add", "DAC_READ_SEARCH", "--security-opt", "no-new-privileges",
		"--label", "switchboard=1", "-v", dir + ":/x:ro", z.cleaner, "du", "-skx"}
	for _, r := range rels {
		args = append(args, path.Join("/x", r))
	}
	out, err := docker(ctx, args...)
	if err != nil {
		return nil, false
	}
	got := map[string]int64{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		kb, p, ok := strings.Cut(line, "\t")
		n, err := strconv.ParseInt(strings.TrimSpace(kb), 10, 64)
		if !ok || err != nil {
			continue
		}
		got[p] = n * 1024
	}
	sizes := make([]int64, len(rels))
	for i, r := range rels {
		n, ok := got[path.Join("/x", r)]
		if !ok {
			return nil, false
		}
		sizes[i] = n
	}
	return sizes, true
}

// size is one directory's size, in one bucket.
func (z *sizer) size(dir string) (int64, bool) {
	out := []int64{0}
	ok := z.walk(dir, func(string) int { return 0 }, out)
	return out[0], ok
}

// measureData walks the data directory: projects, their build scratch, chats and the other
// entries asked for.
func (z *sizer) measureData(ctx context.Context, o StorageOpts) ([]ScanProject, []ScanChat, []StorageOther) {
	projects, chats, other := []ScanProject{}, []ScanChat{}, []StorageOther{}
	byID := map[string]int{}
	ids := func(kind string) []string {
		var out []string
		entries, _ := os.ReadDir(filepath.Join(o.DataDir, kind))
		for _, d := range entries {
			if d.IsDir() && storageIDRe.MatchString(d.Name()) {
				out = append(out, d.Name())
			}
		}
		return out
	}
	for _, id := range ids("projects") {
		parts := make([]int64, 5)
		ok := z.walk(filepath.Join(o.DataDir, "projects", id), projectBucket, parts)
		byID[id] = len(projects)
		projects = append(projects, ScanProject{ID: id, Parts: ProjectParts{Repos: parts[0], Upstream: parts[1], Cache: parts[2], Other: parts[4]}, Partial: !ok})
	}
	for _, id := range ids("build") { // (a project's last image build: bootstrap.sh and its Dockerfile)
		n, ok := z.size(filepath.Join(o.DataDir, "build", id))
		i, known := byID[id]
		if !known {
			i = len(projects)
			byID[id] = i
			projects = append(projects, ScanProject{ID: id})
		}
		projects[i].Parts.Build = n
		projects[i].Partial = projects[i].Partial || !ok
	}
	for _, id := range ids("threads") {
		if ctx.Err() != nil {
			z.partial = true
			break
		}
		parts := make([]int64, 4)
		ok := z.walk(filepath.Join(o.DataDir, "threads", id), chatBucket, parts)
		chats = append(chats, ScanChat{ID: id, Parts: ChatParts{Work: parts[0], ScratchCache: parts[1], Renders: parts[2], Home: parts[3]}, Partial: !ok})
	}
	for _, name := range o.Other {
		p := filepath.Join(o.DataDir, name)
		if _, err := os.Lstat(p); err != nil {
			continue
		}
		n, _ := z.size(p)
		other = append(other, StorageOther{Name: name, Size: n})
	}
	return projects, chats, other
}

// projectBucket: repos, upstream, cache, (build), other.
func projectBucket(rel string) int {
	top, _, _ := strings.Cut(rel, "/")
	switch top {
	case "repos":
		return 0
	case "upstream":
		return 1
	case "cache":
		return 2
	}
	return 4
}

// chatBucket: work, scratch cache, renders, home (and configuration). ("": the fallback for
// what only root could read: work.)
func chatBucket(rel string) int {
	w, ok := strings.CutPrefix(rel, "work/")
	if !ok {
		if rel == "work" || rel == "" {
			return 0
		}
		return 3
	}
	s, ok := strings.CutPrefix(w, scratchName+"/")
	switch {
	case !ok:
		return 0
	case scratchRegenerable(s):
		return 1
	case strings.HasSuffix(s, ".mp4"):
		return 2
	}
	return 0
}

// scratchRegenerable: a path in /work/.scratch the tools make again when they need it (the
// runner's motion and record tools): the motion caches (the shared one: music analysis; each
// video's: its clips' frames and music), each video's stills, and the recordings' looks
// (frame sheets). Never a composition, a recording or a render.
func scratchRegenerable(s string) bool {
	if under(s, "recordings/.look") || under(s, "motion/.cache") {
		return true
	}
	if m, ok := strings.CutPrefix(s, "motion/"); ok {
		if name, rest, ok := strings.Cut(m, "/"); ok && name != "" && !strings.HasPrefix(name, ".") {
			return under(rest, ".cache") || under(rest, "stills")
		}
	}
	// a video project's rendered parts, frames and previews (render makes them again); its
	// project.json, history, transcripts, versions and renders stay
	if m, ok := strings.CutPrefix(s, "video/"); ok {
		if name, rest, ok := strings.Cut(m, "/"); ok && name != "" && !strings.HasPrefix(name, ".") {
			for _, d := range videoCaches {
				if under(rest, d) {
					return true
				}
			}
		}
	}
	return false
}

// videoCaches are the regenerable folders of a video project (runner/video/render.ts paths).
var videoCaches = []string{"parts", "rparts", "look", "preview", "tmp"}

func under(p, dir string) bool { return p == dir || strings.HasPrefix(p, dir+"/") }

// scratchCachePaths are a chat's regenerable scratch directories (scratchRegenerable) that
// exist, each a real directory reached through real directories only: agents write /work, and
// a link anywhere on the way could point outside it.
func scratchCachePaths(work string) []string {
	realDir := func(p string) bool {
		st, err := os.Lstat(p)
		return err == nil && st.IsDir()
	}
	scratch := filepath.Join(work, scratchName)
	if !realDir(work) || !realDir(scratch) {
		return nil
	}
	var out []string
	if rec := filepath.Join(scratch, "recordings"); realDir(rec) && realDir(filepath.Join(rec, ".look")) {
		out = append(out, filepath.Join(rec, ".look"))
	}
	if video := filepath.Join(scratch, "video"); realDir(video) {
		entries, _ := os.ReadDir(video)
		for _, d := range entries {
			name := d.Name()
			if strings.HasPrefix(name, ".") || !realDir(filepath.Join(video, name)) {
				continue
			}
			for _, sub := range videoCaches {
				if p := filepath.Join(video, name, sub); realDir(p) {
					out = append(out, p)
				}
			}
		}
	}
	motion := filepath.Join(scratch, "motion")
	if !realDir(motion) {
		return out
	}
	if realDir(filepath.Join(motion, ".cache")) {
		out = append(out, filepath.Join(motion, ".cache"))
	}
	entries, _ := os.ReadDir(motion)
	for _, d := range entries {
		name := d.Name()
		if strings.HasPrefix(name, ".") || !realDir(filepath.Join(motion, name)) {
			continue
		}
		for _, sub := range []string{".cache", "stills"} {
			if p := filepath.Join(motion, name, sub); realDir(p) {
				out = append(out, p)
			}
		}
	}
	return out
}

// ---------- Docker ----------

// rawImage is an image as Docker describes it.
type rawImage struct {
	ID         string
	Tags       []string
	Digests    []string
	Labels     map[string]string
	Created    string
	Size       int64
	Unique     int64 // -1: unknown
	Containers int
	inspected  bool // (an image removed between df and inspect isn't)
}

// dfOut is `docker system df -v --format '{{json .}}'`: sizes are Docker's human ones.
type dfOut struct {
	Images []struct {
		ID, Size, UniqueSize, Containers string
	}
	BuildCache []struct {
		Description, Size, InUse, LastUsedAt, CreatedAt string
	}
}

// cacheUnusedFor: how long a build cache record has gone unused, from Docker's times
// ("2026-12-18 16:54:59.15 +0000 UTC"); 0 when neither reads.
func cacheUnusedFor(lastUsed, created string, now time.Time) time.Duration {
	for _, v := range []string{lastUsed, created} {
		if t, err := time.Parse("2006-01-02 15:04:05.999999999 -0700 MST", v); err == nil {
			return now.Sub(t)
		}
	}
	return 0
}

// buildStepsRe matches Switchboard's own build steps in the build cache (switchboardBuildSteps,
// where "." stands for a space).
var buildStepsRe = lazyRegexp(switchboardBuildSteps)

// dockerImages lists Docker's images, with what each would free, and Switchboard's share of
// the build cache.
func dockerImages(ctx context.Context) ([]rawImage, StorageBuildCache, error) {
	out, err := docker(ctx, "system", "df", "-v", "--format", "{{json .}}")
	if err != nil {
		return nil, StorageBuildCache{}, err
	}
	df, err := parseDF(out)
	if err != nil {
		return nil, StorageBuildCache{}, err
	}
	var cache StorageBuildCache
	now := time.Now()
	for _, c := range df.BuildCache {
		if buildStepsRe.MatchString(c.Description) {
			n := int64(parseDockerSize(c.Size))
			cache.Size += n
			if c.InUse != "true" {
				cache.Reclaimable += n
				if cacheUnusedFor(c.LastUsedAt, c.CreatedAt, now) >= buildCacheAge {
					cache.Stale += n
				}
			}
		}
	}
	byID := map[string]*rawImage{}
	var ids []string
	for _, im := range df.Images {
		if im.ID == "" {
			continue
		}
		r := byID[im.ID]
		if r == nil {
			r = &rawImage{ID: im.ID, Unique: -1}
			byID[im.ID] = r
			ids = append(ids, im.ID)
		}
		if n, err := strconv.Atoi(im.Containers); err == nil {
			r.Containers = max(r.Containers, n)
		}
		if u := strings.TrimSpace(im.UniqueSize); u != "" && u != "N/A" {
			r.Unique = int64(parseDockerSize(u))
		}
		r.Size = max(r.Size, int64(parseDockerSize(im.Size)))
	}
	if len(ids) == 0 {
		return nil, cache, nil
	}
	ids = ids[:min(len(ids), 2000)]
	insp, err := docker(ctx, append([]string{"image", "inspect", "--format",
		"{{.Id}}\t{{json .RepoTags}}\t{{json .RepoDigests}}\t{{json .Config.Labels}}\t{{.Created}}\t{{.Size}}"}, ids...)...)
	if err != nil && (ctx.Err() != nil || insp == "") { // (one image removed meanwhile fails the command, not the others' lines)
		return nil, cache, err
	}
	parseInspect(insp, byID)
	imgs := make([]rawImage, 0, len(ids))
	for _, id := range ids {
		if byID[id].inspected {
			imgs = append(imgs, *byID[id])
		}
	}
	return imgs, cache, nil
}

// parseDF reads df's JSON (one object; some versions print one per line of each kind).
func parseDF(out string) (*dfOut, error) {
	var df dfOut
	dec := json.NewDecoder(strings.NewReader(out))
	for {
		var part dfOut
		if err := dec.Decode(&part); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("docker system df: %v", err)
		}
		df.Images = append(df.Images, part.Images...)
		df.BuildCache = append(df.BuildCache, part.BuildCache...)
	}
	return &df, nil
}

// parseInspect fills in names, labels, creation time and the exact size from `docker image
// inspect` lines (id, tags, digests, labels as JSON, created, size).
func parseInspect(out string, byID map[string]*rawImage) {
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(strings.TrimSpace(line), "\t")
		if len(f) != 6 {
			continue
		}
		r := byID[f[0]]
		if r == nil {
			continue
		}
		_ = json.Unmarshal([]byte(f[1]), &r.Tags)
		_ = json.Unmarshal([]byte(f[2]), &r.Digests)
		_ = json.Unmarshal([]byte(f[3]), &r.Labels)
		r.Created, r.inspected = f[4], true
		if n, err := strconv.ParseInt(f[5], 10, 64); err == nil && n > 0 {
			r.Size = n
		}
	}
}

// imageRepo splits a reference into its registry host ("" for none), repository path and
// tag or digest: 127.0.0.1:5000/sb/base:abc → ("127.0.0.1:5000", "sb/base", "abc").
func imageRepo(ref string) (host, repo, tag string) {
	name, digest, isDigest := strings.Cut(ref, "@")
	if !isDigest {
		if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
			name, tag = name[:i], name[i+1:]
		}
	} else {
		tag = digest
	}
	if first, rest, ok := strings.Cut(name, "/"); ok && (strings.ContainsAny(first, ".:") || first == "localhost") {
		return first, rest, tag
	}
	return "", name, tag
}

// imageName is what a name says of a Switchboard image: kind and project ("" kind: not a
// name Switchboard gives: its tags are hashes (generatedTag: the base's Dockerfile's, a
// project's build key, a pull's digest), so switchboard/base:dev isn't one), and the registry
// host it's under.
func imageName(n string) (kind, project, host string) {
	host, repo, tag := imageRepo(n)
	generated := strings.Contains(n, "@") || generatedTag.MatchString(tag)
	if !generated {
		return "", "", host
	}
	switch {
	case host == "" && repo == "switchboard/base", host != "" && repo == "sb/base":
		return "base", "", host
	case host == "" && strings.HasPrefix(repo, "switchboard/p-"):
		return "project", strings.TrimPrefix(repo, "switchboard/p-"), host
	case host != "" && strings.HasPrefix(repo, "sb/p-"):
		return "project", strings.TrimPrefix(repo, "sb/p-"), host
	}
	return "", "", host
}

// classifyImages splits Docker's images into Switchboard's (labelled switchboard=1 and named
// as Switchboard names them, or untagged; one per id with all its names) and the rest
// (shown, never offered for clean-up).
func classifyImages(imgs []rawImage, o *StorageOpts) ([]ScanImage, []StorageForeign) {
	sb, foreign := []ScanImage{}, []StorageForeign{}
	for _, r := range imgs {
		im := ScanImage{ID: r.ID, Size: r.Size, Unique: r.Unique, Containers: r.Containers, Created: rfc3339(r.Created)}
		if im.Unique < 0 || im.Unique > im.Size {
			im.Unique = im.Size
		}
		tagged := map[string]bool{}
		for _, t := range r.Tags {
			if strings.Contains(t, "@") { // (the containerd store lists a pull's digest name with the tags)
				continue
			}
			im.Names = append(im.Names, t)
			h, repo, _ := imageRepo(t)
			tagged[h+"/"+repo] = true
		}
		for _, d := range append(slices.Clone(r.Tags), r.Digests...) {
			if !strings.Contains(d, "@") {
				continue
			}
			h, repo, _ := imageRepo(d) // (a pull's own name, and one where no tag names the repository)
			if (!tagged[h+"/"+repo] || (h != "" && o.Registry[h])) && !slices.Contains(im.Names, d) {
				im.Names = append(im.Names, d)
			}
		}
		ours := r.Labels["switchboard"] == "1"
		for _, n := range im.Names {
			kind, project, host := imageName(n)
			if host != "" && o.Registry[host] {
				im.Pulled = true
			}
			if kind != "" && im.Kind == "" {
				im.Kind, im.Project = kind, project
			}
		}
		if ours && len(r.Tags) == 0 && im.Kind == "" { // untagged: a rebuild under the same tag left it
			if pid := r.Labels["switchboard.project"]; pid != "" {
				im.Kind, im.Project = "project", pid
			} else {
				im.Kind = "base"
			}
		}
		if !ours || (im.Project != "" && !storageIDRe.MatchString(im.Project)) {
			im.Kind, im.Project = "", ""
		}
		if im.Kind == "" {
			names := r.Tags
			if len(names) == 0 {
				names = []string{"<untagged>"}
			}
			foreign = append(foreign, StorageForeign{Names: names, Size: r.Size})
			continue
		}
		im.Own = ownsAllNames(im.Names, r.Labels["switchboard.host"], im.Pulled, o)
		switch {
		case len(r.Tags) == 0: // (untagged: nothing starts from it by name)
		case im.Kind == "base":
			im.Current = o.BaseTag != "" && slices.Contains(r.Tags, o.BaseTag)
		case o.ControlPlane && o.CurrentUnknown:
			im.CurrentUnknown = true
		case o.Current[im.Project] != "":
			im.Current = slices.Contains(r.Tags, o.Current[im.Project])
		case im.Pulled:
			if want := o.Pulled["sb/p-"+im.Project]; want != "" {
				for _, d := range r.Digests {
					if h, _, dg := imageRepo(d); o.Registry[h] && dg == want {
						im.Current = true
					}
				}
			}
		}
		if im.Names == nil {
			im.Names = []string{}
		}
		sb = append(sb, im)
	}
	if !o.ControlPlane { // (a machine: of the images it built, a project's newest is the one it uses)
		newest := map[string]int{}
		for i, im := range sb {
			if im.Kind != "project" || !im.Own || im.Pulled || len(im.Names) == 0 {
				continue
			}
			if j, ok := newest[im.Project]; !ok || im.Created > sb[j].Created {
				newest[im.Project] = i
			}
		}
		for p, i := range newest {
			if o.Pulled["sb/p-"+p] == "" { // (one pulled since is the one it uses)
				sb[i].Current = true
			}
		}
	}
	slices.SortStableFunc(sb, func(a, b ScanImage) int { return int(b.Unique>>20) - int(a.Unique>>20) })
	slices.SortStableFunc(foreign, func(a, b StorageForeign) int { return int(b.Size>>20) - int(a.Size>>20) })
	return sb, foreign
}

// ownsAllNames: every name of the image is this host's, so removing them frees it and takes
// nothing from anyone else on the same Docker: its pulls' names (under its registry hosts),
// and the tags Switchboard gives when the image carries this host's label (switchboard.host;
// a tag alone isn't unique to a server: every Switchboard of a version builds the same base
// tag, and project ids can repeat). On a machine a pulled base's own tag counts too (the pull
// gives it). An image another one also names (a machine agent and a control plane on one
// Docker pull and build the same image), or with a name Switchboard doesn't give, isn't this
// host's to remove.
func ownsAllNames(names []string, labelHost string, pulled bool, o *StorageOpts) bool {
	labelled := o.Host != "" && labelHost == o.Host
	if len(names) == 0 {
		return labelled
	}
	for _, n := range names {
		kind, _, host := imageName(n)
		switch {
		case host != "":
			if !o.Registry[host] || kind == "" {
				return false
			}
		case kind == "base":
			if !labelled && !(pulled && !o.ControlPlane) {
				return false
			}
		case kind == "project":
			if !labelled {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// rfc3339 normalises Docker's creation times ("2026-12-08T08:19:05.52Z", or with an offset).
func rfc3339(s string) string {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05 -0700 MST"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC().Format(time.RFC3339)
		}
	}
	return ""
}

// ---------- clean-ups (where the files are) ----------

// FindImage is one image as a collector with o would classify it (nil: not Switchboard's, or
// gone), read on its own: its inspect and the containers made from it (or from an image built
// on it: counted as using it, as Docker won't remove it under them either). No sizes.
func FindImage(ctx context.Context, id string, o StorageOpts) (*ScanImage, error) {
	im, _, err := findImage(ctx, id, o)
	return im, err
}

// findImage is FindImage with the image's switchboard.host label.
func findImage(ctx context.Context, id string, o StorageOpts) (*ScanImage, string, error) {
	if !imageIDRe.MatchString(id) {
		return nil, "", fmt.Errorf("bad image id")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	r := &rawImage{ID: id, Unique: -1}
	insp, err := docker(ctx, "image", "inspect", "--format",
		"{{.Id}}\t{{json .RepoTags}}\t{{json .RepoDigests}}\t{{json .Config.Labels}}\t{{.Created}}\t{{.Size}}", id)
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", err
		}
		return nil, "", nil // gone
	}
	parseInspect(insp, map[string]*rawImage{id: r})
	if !r.inspected {
		return nil, "", nil
	}
	ps, err := docker(ctx, "ps", "-a", "-q", "--filter", "ancestor="+id)
	if err != nil {
		return nil, "", err
	}
	r.Containers = len(strings.Fields(ps))
	r.Unique = 0
	sb, _ := classifyImages([]rawImage{*r}, &o)
	if len(sb) == 1 {
		return &sb[0], r.Labels["switchboard.host"], nil
	}
	return nil, "", nil
}

// PruneOldBases removes earlier base images (all but o.BaseTag) that are this host's: built
// here (its switchboard.host label), pulled through its registry proxy (a machine), or from
// before bases carried a label. Never one another Switchboard on the same Docker built (a test
// server, another version: it may still start chats from it), nor one a container uses.
func PruneOldBases(o StorageOpts) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	out, err := docker(ctx, "images", "--no-trunc", "--filter", "reference=switchboard/base:*", "--format", "{{.ID}}")
	if err != nil {
		return
	}
	ids := strings.Fields(out)
	slices.Sort(ids)
	for _, id := range slices.Compact(ids) {
		im, labelHost, err := findImage(ctx, id, o)
		if err != nil || im == nil || im.Kind != "base" || im.Current || im.Containers > 0 || slices.Contains(im.Names, o.BaseTag) {
			continue
		}
		if !im.Own && labelHost != "" { // (unlabelled: built before bases were labelled, by this version's servers alike)
			continue
		}
		if !im.Own && slices.ContainsFunc(im.Names, func(n string) bool { k, _, h := imageName(n); return k != "base" || (h != "" && !o.Registry[h]) }) {
			continue
		}
		if removed, err := RemoveImage(ctx, im); err == nil {
			log.Printf("removed an earlier base image (%s)", strings.Join(removed, ", "))
		}
	}
}

var imageIDRe = lazyRegexp(`^sha256:[0-9a-f]{64}$`)

// ImageCleanRefusal is why an image may not be removed here ("" if it may): never another
// Switchboard's, the current base, one whose use can't be told, or one a container uses
// (stopped ones too). On the control plane never a base image: another Switchboard on the
// same Docker (a test server, another version) may build on it, and nothing tells.
func ImageCleanRefusal(im *ScanImage, controlPlane bool) string {
	switch {
	case im == nil:
		return "it's gone, or it isn't one of Switchboard's images"
	case im.Kind == "base" && im.Current:
		return "the current base image: every chat here starts from it"
	case !im.Own:
		return "another Switchboard on this Docker made it or shares it"
	case im.Kind == "base" && controlPlane:
		return "an earlier version's base image: another Switchboard on this Docker may use it"
	case im.CurrentUnknown:
		return "can't tell now whether chats start from it: the base image can't be read"
	case im.Containers > 0:
		return "a chat's container uses it"
	}
	return ""
}

// RemoveImage removes an image by its names, one at a time (removing one may take the others
// with it), never forced: Docker refuses one a container uses. An untagged one goes by its id.
func RemoveImage(ctx context.Context, im *ScanImage) ([]string, error) {
	if len(im.Names) == 0 {
		if _, err := docker(ctx, "rmi", im.ID); err != nil {
			return nil, err
		}
		return []string{im.ID}, nil
	}
	var removed []string
	var first error
	for _, n := range im.Names {
		if _, err := docker(ctx, "rmi", n); err == nil {
			removed = append(removed, n)
		} else if first == nil && !strings.Contains(err.Error(), "No such image") {
			first = err
		}
	}
	if imageID(ctx, im.ID) != "" {
		if first == nil {
			first = fmt.Errorf("docker kept the image")
		}
		return removed, first
	}
	return removed, nil
}

// CleanChatScratch removes a chat's regenerable scratch (scratchCachePaths) from its workspace;
// the chat must not be running. It returns what that freed.
func CleanChatScratch(work, cleaner string) (int64, error) {
	var freed int64
	z := newSizer(time.Now().Add(time.Minute), work, cleaner)
	for _, p := range scratchCachePaths(work) {
		n, _ := z.size(p)
		if err := RemoveTree(p, cleaner); err != nil {
			return freed, err
		}
		freed += n
	}
	return freed, nil
}

// EmptyProjectCache empties a project's package cache directory, keeping the directory
// (running chats have it mounted), and returns what that freed.
func EmptyProjectCache(dir, cleaner string) (int64, error) {
	z := newSizer(time.Now().Add(time.Minute), dir, cleaner)
	n, _ := z.size(dir)
	if err := emptyCache(dir, cleaner); err != nil {
		return 0, err
	}
	return n, nil
}

// RemoveTreeSized removes a directory (RemoveTree) and returns what it took.
func RemoveTreeSized(dir, cleaner string) (int64, error) {
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	z := newSizer(time.Now().Add(time.Minute), dir, cleaner)
	n, _ := z.size(dir)
	if err := RemoveTree(dir, cleaner); err != nil {
		return 0, err
	}
	return n, nil
}

// SweepProjectCache empties a project's cache past cacheLimit (as the control plane's hourly
// sweep does); a machine's gc runs it for the projects it keeps. It returns what that freed.
func SweepProjectCache(dir, cleaner string) (int64, error) {
	if size := cacheSize(dir); size > cacheLimit {
		if err := emptyCache(dir, cleaner); err != nil {
			return 0, err
		}
		return size, nil
	}
	return 0, nil
}

// PruneSwitchboardBuildCache removes all of Switchboard's build cache (its own steps only) and
// returns what Docker says that freed.
func PruneSwitchboardBuildCache(ctx context.Context) (int64, error) {
	n, err := pruneMatching(ctx, switchboardBuildSteps, 0)
	notePrune(err)
	return n, err
}

// FreeBytes is the space free on the filesystems of paths, each filesystem once (a clean-up's
// effect, measured).
func FreeBytes(paths ...string) uint64 {
	var total uint64
	seen := map[uint64]bool{}
	for _, p := range paths {
		if p == "" {
			continue
		}
		st, err := os.Stat(p)
		if err != nil {
			continue
		}
		sys, ok := st.Sys().(*syscall.Stat_t)
		if !ok || seen[uint64(sys.Dev)] {
			continue
		}
		seen[uint64(sys.Dev)] = true
		if fsst, err := statfs(p); err == nil {
			total += fsst.avail
		}
	}
	return total
}

// DockerRoot is Docker's data root (cached; "" when Docker doesn't say).
func DockerRoot(ctx context.Context) string { return dockerRootCache.get(ctx) }

// CleanResult is what a clean-up did.
type CleanResult struct {
	Freed int64  `json:"freed"`
	Done  string `json:"done"`
	// RemovedImages are the ids of the images it removed (machine → control plane, which
	// adds their sizes from its report: Docker frees image layers lazily; not in the API)
	RemovedImages []string `json:"removed_images,omitempty"`
}

// HumanBytes is a size as the app shows it: 5.6 GB, 512 MB (binary units, like the app).
func HumanBytes(n int64) string {
	f := float64(n)
	units := []string{"B", "KB", "MB", "GB", "TB"}
	i := 0
	for f >= 1024 && i < len(units)-1 {
		f /= 1024
		i++
	}
	if i == 0 || f >= 10 {
		return fmt.Sprintf("%.0f %s", f, units[i])
	}
	return fmt.Sprintf("%.1f %s", f, units[i])
}
