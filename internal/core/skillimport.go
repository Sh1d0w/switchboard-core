package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Importing a skill from GitHub. Only the skill's own folder is fetched (the one holding its
// SKILL.md), at one commit, never the repository: the tree is listed once, its limits are
// checked from that list, then each file of the folder is downloaded. What was fetched waits
// in the project's staging (skill-imports/<id>/) until the user installs it, or an agent's
// request is approved; nothing in it is a skill before that.

var (
	skillGitHubAPI    = "https://api.github.com"
	skillGitHubRaw    = "https://raw.githubusercontent.com"
	skillGitHubClient = &http.Client{Timeout: 60 * time.Second, CheckRedirect: githubRedirect}
)

// githubRedirect follows a redirect only to GitHub's own https hosts (no credentials are ever
// sent; this keeps a fetch where it was meant to go).
func githubRedirect(req *http.Request, via []*http.Request) error {
	h := strings.ToLower(req.URL.Hostname())
	if len(via) >= 5 || req.URL.Scheme != "https" || !(h == "github.com" || h == "api.github.com" || strings.HasSuffix(h, ".githubusercontent.com")) {
		return fmt.Errorf("GitHub sent the fetch elsewhere (%s)", clip(req.URL.Host, 80))
	}
	return nil
}

// SkillImport is a skill fetched and waiting to be installed.
type SkillImport struct {
	ID          string      `json:"id"`
	Name        string      `json:"name"`
	Description string      `json:"description"`
	Arguments   string      `json:"arguments,omitempty"`
	Body        string      `json:"body"`
	Raw         string      `json:"raw,omitempty"` // the whole SKILL.md, when it holds more than the fields above (other keys, comments): what agents read
	Origin      string      `json:"origin"`        // "github.com/<owner>/<repo>/<path>@<commit>"
	URL         string      `json:"url"`           // the folder at that commit, for people
	Files       []SkillFile `json:"files"`
	Skipped     []string    `json:"skipped,omitempty"` // hidden files the folder had (never installed)
	Size        int64       `json:"size"`              // bytes, SKILL.md and files
	Scripts     bool        `json:"scripts"`           // it has files that run
	Exists      bool        `json:"exists"`            // installing replaces the project's skill of that name
	Overrides   bool        `json:"overrides"`         // it replaces a built-in skill
	Base        string      `json:"base,omitempty"`    // the project's skill's version when fetched ("" none)
	Created     int64       `json:"created"`
	// automatic checks of what would be installed (patterns: prompt injection, risky scripts);
	// run again on an agent's changes
	Findings     []SkillFinding `json:"findings"`
	FindingsMore int            `json:"findings_more,omitempty"` // found but not listed (the list holds 40)
	Flagged      []string       `json:"flagged,omitempty"`       // every file with a finding (an agent reads them all)
	// an agent's import: the chat that fetched it (only it reads and proposes it), the files it
	// read, and once proposed (frozen) its review and what it changed from the original
	Thread   string           `json:"thread,omitempty"`
	Read     []string         `json:"read,omitempty"`
	ReadTo   map[string]int64 `json:"read_to,omitempty"` // how far into a long file the agent has read
	Digest   string           `json:"digest,omitempty"`  // once proposed: what it froze (install checks it)
	Proposed bool             `json:"proposed,omitempty"`
	Review   string           `json:"review,omitempty"`
	Changed  []string         `json:"changed,omitempty"` // paths the agent wrote (SKILL.md: its instructions or fields)
	Removed  []string         `json:"removed,omitempty"` // the original's files the agent left out
}

var ghRepoRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}$`)

// parseGitHubURL reads github.com/<owner>/<repo>[/tree|blob/<ref and path>].
func parseGitHubURL(raw string) (owner, repo, rest string, err error) {
	raw = strings.TrimSpace(raw)
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || !strings.EqualFold(strings.TrimPrefix(u.Host, "www."), "github.com") {
		return "", "", "", fmt.Errorf("give a github.com link to the skill's folder (or its SKILL.md), e.g. https://github.com/owner/repo/tree/main/skills/name")
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 2 || !ghRepoRe.MatchString(parts[0]) || !ghRepoRe.MatchString(parts[1]) || strings.Trim(parts[0], ".") == "" || strings.Trim(parts[1], ".") == "" {
		return "", "", "", fmt.Errorf("that link names no GitHub repository")
	}
	owner, repo = parts[0], strings.TrimSuffix(parts[1], ".git")
	if len(parts) > 3 && (parts[2] == "tree" || parts[2] == "blob") {
		rest = strings.Join(parts[3:], "/")
	} else if len(parts) > 2 {
		return "", "", "", fmt.Errorf("use the folder's link from GitHub (…/tree/<branch>/<path>)")
	}
	return owner, repo, rest, nil
}

func ghGet(ctx context.Context, u string, accept string, max int64) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return nil, 0, err
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	req.Header.Set("User-Agent", "switchboard-skill-import")
	resp, err := skillGitHubClient.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("GitHub: %v", err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if int64(len(b)) > max {
		return nil, resp.StatusCode, fmt.Errorf("GitHub sent more than expected")
	}
	if resp.StatusCode == 403 || resp.StatusCode == 429 {
		return nil, resp.StatusCode, fmt.Errorf("GitHub refused (rate limit, try again later)")
	}
	return b, resp.StatusCode, nil
}

func escPath(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

type ghEntry struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
	Type string `json:"type"`
	Size int64  `json:"size"`
}

// resolveGitHub finds the commit and the path inside the repository. A branch may contain
// slashes, so each split of rest is tried as ref/path, the shortest ref first.
func resolveGitHub(ctx context.Context, owner, repo, rest string) (commit, dir string, err error) {
	base := skillGitHubAPI + "/repos/" + owner + "/" + repo
	try := func(ref string) (string, error) {
		b, st, err := ghGet(ctx, base+"/commits/"+url.PathEscape(ref), "application/vnd.github.sha", 4096)
		if err != nil {
			return "", err
		}
		if st != 200 {
			return "", store.ErrNotFound
		}
		sha := strings.TrimSpace(string(b))
		if !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(sha) {
			return "", fmt.Errorf("GitHub answered no commit for %q", ref)
		}
		return sha, nil
	}
	if rest == "" {
		b, st, err := ghGet(ctx, base, "application/vnd.github+json", 1<<20)
		if err != nil {
			return "", "", err
		}
		if st != 200 {
			return "", "", fmt.Errorf("no public GitHub repository %s/%s", owner, repo)
		}
		var info struct {
			DefaultBranch string `json:"default_branch"`
		}
		if json.Unmarshal(b, &info) != nil || info.DefaultBranch == "" {
			return "", "", fmt.Errorf("couldn't read %s/%s on GitHub", owner, repo)
		}
		sha, err := try(info.DefaultBranch)
		return sha, "", err
	}
	segs := strings.Split(rest, "/")
	for i := 1; i <= len(segs); i++ {
		sha, err := try(strings.Join(segs[:i], "/"))
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return "", "", err
		}
		return sha, strings.Join(segs[i:], "/"), nil
	}
	return "", "", fmt.Errorf("no branch, tag or commit of %s/%s matches that link", owner, repo)
}

// StageSkillImport fetches the skill a GitHub link points at and keeps it for installing.
func (e *Engine) StageSkillImport(ctx context.Context, projectID, link string) (*SkillImport, error) {
	return e.stageSkillImport(ctx, projectID, link, "")
}

// stageSkillImport: thread is the agent's chat that asks ("" the user).
func (e *Engine) stageSkillImport(ctx context.Context, projectID, link, thread string) (*SkillImport, error) {
	owner, repo, rest, err := parseGitHubURL(link)
	if err != nil {
		return nil, err
	}
	commit, dir, err := resolveGitHub(ctx, owner, repo, rest)
	if err != nil {
		return nil, err
	}
	dir = strings.Trim(dir, "/")
	if strings.HasSuffix(dir, "/"+skillMain) || dir == skillMain {
		dir = strings.Trim(strings.TrimSuffix(dir, skillMain), "/")
	}
	b, st, err := ghGet(ctx, skillGitHubAPI+"/repos/"+owner+"/"+repo+"/git/trees/"+commit+"?recursive=1", "application/vnd.github+json", 64<<20)
	if err != nil {
		return nil, err
	}
	if st != 200 {
		return nil, fmt.Errorf("couldn't list %s/%s on GitHub (HTTP %d)", owner, repo, st)
	}
	var tree struct {
		Tree      []ghEntry `json:"tree"`
		Truncated bool      `json:"truncated"`
	}
	if err := json.Unmarshal(b, &tree); err != nil {
		return nil, fmt.Errorf("couldn't read the repository's file list")
	}
	// the folder holding SKILL.md: the one named, else the only one under it
	has := map[string]bool{}
	var found []string
	for _, en := range tree.Tree {
		if en.Type == "blob" && path.Base(en.Path) == skillMain {
			has[path.Dir(en.Path)] = true
			if d := path.Dir(en.Path); dir == "" || d == dir || strings.HasPrefix(d, dir+"/") {
				found = append(found, d)
			}
		}
	}
	key := dir
	if key == "" {
		key = "."
	}
	if !has[key] {
		switch {
		case tree.Truncated:
			return nil, fmt.Errorf("the repository is too large for GitHub to list in one go: link the skill's folder itself")
		case len(found) == 1:
			dir = found[0]
		case len(found) == 0:
			return nil, fmt.Errorf("there's no %s at %s", skillMain, map[bool]string{true: "the top of the repository", false: dir}[dir == ""])
		default:
			if one := sameSkillCopies(found); one != "" { // one skill, copied for each agent tool: the generic copy
				dir = one
				break
			}
			sort.Strings(found)
			n := len(found)
			if n > 12 {
				found = append(found[:12], fmt.Sprintf("…and %d more", n-12))
			}
			return nil, fmt.Errorf("that holds %d skills; link one of their folders: %s", n, strings.Join(found, ", "))
		}
	}
	if dir == "." {
		dir = ""
	}
	if tree.Truncated { // (GitHub cut the list short: the folder's files may be missing from it)
		return nil, fmt.Errorf("the repository is too large for GitHub to list in one go, so its files can't all be seen; a skill from it can't be imported")
	}
	if h := hiddenIn(dir); h != "" || strings.ContainsAny(dir, "\n\r\t") {
		return nil, fmt.Errorf("the folder's name has a control or invisible character")
	}
	prefix := ""
	if dir != "" {
		prefix = dir + "/"
	}
	imp := &SkillImport{ID: "si_" + randTag(), Created: time.Now().UnixMilli(),
		Origin: "github.com/" + owner + "/" + repo + "/" + dir + "@" + commit,
		URL:    "https://github.com/" + owner + "/" + repo + "/tree/" + commit + "/" + escPath(dir)}
	imp.Origin = strings.Replace(imp.Origin, "/@", "@", 1)
	type want struct {
		rel  string
		exec bool
	}
	var wants []want
	var total int64
	for _, en := range tree.Tree {
		if !strings.HasPrefix(en.Path, prefix) || en.Path == prefix {
			continue
		}
		rel := strings.TrimPrefix(en.Path, prefix)
		hidden := false
		for _, seg := range strings.Split(rel, "/") {
			hidden = hidden || strings.HasPrefix(seg, ".")
		}
		switch {
		case hidden:
			if en.Type != "tree" {
				imp.Skipped = append(imp.Skipped, rel)
			}
			continue
		case en.Type == "tree":
			continue
		case en.Mode == "120000":
			return nil, fmt.Errorf("%s is a link: a skill holds plain files only", rel)
		case en.Type == "commit" || en.Mode == "160000":
			return nil, fmt.Errorf("%s is another repository (a submodule): a skill holds plain files only", rel)
		case en.Type != "blob":
			continue
		}
		if rel != skillMain {
			if err := ValidSkillFilePath(rel); err != nil {
				return nil, err
			}
		}
		if en.Size > maxSkillFileBytes {
			return nil, fmt.Errorf("%s is %d MB, more than a skill file may be (%d MB)", rel, en.Size>>20, maxSkillFileBytes>>20)
		}
		total += en.Size
		wants = append(wants, want{rel, en.Mode == "100755"})
	}
	if len(wants) > maxSkillFiles+1 {
		return nil, fmt.Errorf("the skill has %d files; a skill holds at most %d", len(wants), maxSkillFiles)
	}
	if total > maxSkillBytes {
		return nil, fmt.Errorf("the skill's files come to %.1f MB; a skill holds at most %d MB", float64(total)/(1<<20), maxSkillBytes>>20)
	}
	stage := e.skillImportDir(projectID, imp.ID)
	e.sweepSkillImports(projectID)
	if err := os.MkdirAll(filepath.Join(stage, "files"), 0o700); err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(stage)
		}
	}()
	var main []byte
	texts := map[string]string{}
	var binaries []string
	for _, w := range wants {
		data, st, err := ghGet(ctx, skillGitHubRaw+"/"+owner+"/"+repo+"/"+commit+"/"+escPath(prefix+w.rel), "", maxSkillFileBytes)
		if err != nil {
			return nil, fmt.Errorf("%s: %v", w.rel, err)
		}
		if st != 200 {
			return nil, fmt.Errorf("couldn't download %s (HTTP %d)", w.rel, st)
		}
		if w.rel == skillMain {
			main = data
			continue
		}
		if err := e.checkSkillFile(projectID, w.rel, data); err != nil {
			return nil, err
		}
		dst := filepath.Join(stage, "files", filepath.FromSlash(w.rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return nil, err
		}
		mode := os.FileMode(0o600)
		if w.exec {
			mode = 0o700
		}
		if err := os.WriteFile(dst, data, mode); err != nil {
			return nil, err
		}
		imp.Files = append(imp.Files, SkillFile{Path: w.rel, Size: int64(len(data)), Exec: w.exec, Text: isText(data)})
		if isText(data) {
			texts[w.rel] = string(data)
		} else {
			binaries = append(binaries, w.rel)
		}
		imp.Scripts = imp.Scripts || w.exec
		imp.Size += int64(len(data))
	}
	if main == nil {
		return nil, fmt.Errorf("the folder has no %s", skillMain)
	}
	if err := checkSkillMain(main); err != nil {
		return nil, err
	}
	s, err := ParseSkill(string(main))
	if err != nil {
		return nil, fmt.Errorf("its %s: %v", skillMain, err)
	}
	if s.file() != string(main) {
		imp.Raw = string(main)
	}
	if err := newSkillName(s.Name); err != nil {
		return nil, err
	}
	if name := e.secretIn(projectID, string(main)); name != "" {
		return nil, fmt.Errorf("its %s contains the value of the secret %s", skillMain, name)
	}
	imp.Size += int64(len(main))
	imp.Name, imp.Description, imp.Arguments, imp.Body = s.Name, s.Description, s.Arguments, s.Body
	sort.Slice(imp.Files, func(i, j int) bool { return imp.Files[i].Path < imp.Files[j].Path })
	if cur, err := e.readProjectSkill(projectID, s.Name); err == nil {
		imp.Exists, imp.Base = true, cur.Version
	}
	_, system := systemSkills[s.Name]
	imp.Overrides = system && !imp.Exists
	sort.Strings(binaries)
	imp.setFindings(scanSkill(string(main), texts, binaries))
	imp.Thread = thread
	if thread != "" {
		e.capChatImports(projectID, thread)
	}
	if err := os.WriteFile(filepath.Join(stage, skillMain), main, 0o600); err != nil {
		return nil, err
	}
	if err := e.writeSkillImport(projectID, imp); err != nil {
		return nil, err
	}
	ok = true
	return imp, nil
}

func (imp *SkillImport) setFindings(all []SkillFinding) {
	imp.Findings, imp.FindingsMore = capFindings(all)
	imp.Flagged = flaggedFiles(all)
}

// writeSkillImport records a staged import's state (import.json).
func (e *Engine) writeSkillImport(projectID string, imp *SkillImport) error {
	return writeSkillImportIn(e.skillImportDir(projectID, imp.ID), imp)
}

func writeSkillImportIn(dir string, imp *SkillImport) error {
	if imp.Findings == nil {
		imp.Findings = []SkillFinding{}
	}
	if imp.Files == nil {
		imp.Files = []SkillFile{}
	}
	meta, _ := json.Marshal(imp)
	return os.WriteFile(filepath.Join(dir, "import.json"), meta, 0o600)
}

// stageDigest: a hash of what a staged import would install (SKILL.md, then every file:
// path, whether it runs, content), so install can tell the proposed copy from a changed one.
func stageDigest(main []byte, files map[string]SkillData) string {
	h := sha256.New()
	fmt.Fprintf(h, "%d\n", len(main))
	h.Write(main)
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		fmt.Fprintf(h, "\n%q %v %d\n", p, files[p].Exec, len(files[p].Data))
		h.Write(files[p].Data)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// readStage reads what a staged import would install.
func readStage(dir string, imp *SkillImport) ([]byte, map[string]SkillData, error) {
	main, err := os.ReadFile(filepath.Join(dir, skillMain))
	if err != nil {
		return nil, nil, err
	}
	files := map[string]SkillData{}
	for _, f := range imp.Files {
		b, err := os.ReadFile(filepath.Join(dir, "files", filepath.FromSlash(f.Path)))
		if err != nil {
			return nil, nil, err
		}
		files[f.Path] = SkillData{Data: b, Exec: f.Exec}
	}
	return main, files, nil
}

// capChatImports keeps a chat's waiting imports (fetched, not proposed) to the newest few.
func (e *Engine) capChatImports(projectID, thread string) {
	const keep = 5
	root := filepath.Join(e.projectDir(projectID), "skill-imports")
	entries, _ := os.ReadDir(root)
	var mine []*SkillImport
	for _, en := range entries {
		if imp, err := e.SkillImportOf(projectID, en.Name()); err == nil && imp.Thread == thread && !imp.Proposed {
			mine = append(mine, imp)
		}
	}
	if len(mine) <= keep {
		return
	}
	sort.Slice(mine, func(i, j int) bool { return mine[i].Created > mine[j].Created })
	for _, imp := range mine[keep:] {
		_ = e.DropSkillImport(projectID, imp.ID)
	}
}

// sameSkillCopies: when the skill folders near the top of a repository (at most three deep:
// skills/x, .claude/skills/x, .cursor/skills/x…) are all one skill (the same last name), its
// generic copy: skills/x, else .agents/skills/x, else .agent/skills/x. Deeper folders (test
// fixtures, examples) don't count. "" when they differ or none is generic.
func sameSkillCopies(all []string) string {
	var found []string
	for _, f := range all {
		parts := strings.Split(f, "/")
		n := len(parts)
		if n > 3 {
			continue
		}
		found = append(found, f)
	}
	if len(found) == 0 {
		return ""
	}
	name := path.Base(found[0])
	for _, f := range found {
		if path.Base(f) != name {
			return ""
		}
	}
	for _, want := range []string{"skills/" + name, ".agents/skills/" + name, ".agent/skills/" + name} {
		for _, f := range found {
			if f == want {
				return f
			}
		}
	}
	return ""
}

func (e *Engine) skillImportDir(projectID, id string) string {
	return filepath.Join(e.projectDir(projectID), "skill-imports", id)
}

var skillImportIDRe = regexp.MustCompile(`^si_[0-9a-f]{12}$`)

// SkillImportOf reads a staged import.
func (e *Engine) SkillImportOf(projectID, id string) (*SkillImport, error) {
	if !skillImportIDRe.MatchString(id) {
		return nil, store.ErrNotFound
	}
	b, err := os.ReadFile(filepath.Join(e.skillImportDir(projectID, id), "import.json"))
	if err != nil {
		return nil, store.ErrNotFound
	}
	var imp SkillImport
	if err := json.Unmarshal(b, &imp); err != nil {
		return nil, err
	}
	if imp.Findings == nil {
		imp.Findings = []SkillFinding{}
	}
	if imp.Files == nil {
		imp.Files = []SkillFile{}
	}
	return &imp, nil
}

// SkillImportFile reads one file of a staged import (for the apps to show before installing).
func (e *Engine) SkillImportFile(projectID, id, rel string) ([]byte, error) {
	imp, err := e.SkillImportOf(projectID, id)
	if err != nil {
		return nil, err
	}
	if rel == skillMain {
		return os.ReadFile(filepath.Join(e.skillImportDir(projectID, id), skillMain))
	}
	for _, f := range imp.Files {
		if f.Path == rel {
			return os.ReadFile(filepath.Join(e.skillImportDir(projectID, id), "files", filepath.FromSlash(rel)))
		}
	}
	return nil, store.ErrNotFound
}

// InstallSkillImport saves a staged import as the project's skill (replacing all of one of
// that name) and drops the staging. by: "" the user, else the agent's chat that asked. With
// checkBase, the project's skill must still be the one it was when the import was fetched.
// An agent's import installs only as it proposed it, and only from its own chat's approval.
func (e *Engine) InstallSkillImport(projectID, id, by string, checkBase bool) (*SkillImport, error) {
	if !skillImportIDRe.MatchString(id) {
		return nil, store.ErrNotFound
	}
	l := e.lock("skill-import:" + id)
	l.Lock()
	defer l.Unlock()
	imp, err := e.SkillImportOf(projectID, id)
	if err != nil {
		return nil, err
	}
	if imp.Thread != "" && (!imp.Proposed || by != imp.Thread) {
		return nil, fmt.Errorf("an agent's import is installed by approving its card")
	}
	stage := e.skillImportDir(projectID, id)
	main, files, err := readStage(stage, imp)
	if err != nil {
		return nil, err
	}
	if imp.Proposed && stageDigest(main, files) != imp.Digest {
		return nil, fmt.Errorf("the fetched copy changed after it was proposed; nothing was installed")
	}
	s := Skill{Name: imp.Name, Description: imp.Description, Arguments: imp.Arguments, Body: imp.Body, raw: main}
	var base *string
	if checkBase {
		base = &imp.Base
	}
	origin := imp.Origin
	if len(imp.Changed) > 0 || len(imp.Removed) > 0 {
		origin += "\n" + originAdapted
	}
	if _, err := e.SaveSkillFiles(projectID, by, s, files, true, &origin, "import skill "+imp.Name+" from "+imp.Origin, base); err != nil {
		return nil, err
	}
	_ = os.RemoveAll(stage)
	return imp, nil
}

// DropSkillImport forgets a staged import.
func (e *Engine) DropSkillImport(projectID, id string) error {
	if !skillImportIDRe.MatchString(id) {
		return store.ErrNotFound
	}
	l := e.lock("skill-import:" + id)
	l.Lock()
	defer l.Unlock()
	return os.RemoveAll(e.skillImportDir(projectID, id))
}

// sweepSkillImports drops imports staged more than a week ago (fetched, never installed).
func (e *Engine) sweepSkillImports(projectID string) {
	root := filepath.Join(e.projectDir(projectID), "skill-imports")
	entries, _ := os.ReadDir(root)
	for _, en := range entries {
		if fi, err := en.Info(); err == nil && time.Since(fi.ModTime()) > 7*24*time.Hour {
			_ = os.RemoveAll(filepath.Join(root, en.Name()))
		}
	}
}
