package core

import (
	"archive/tar"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Skill folders. A project skill is a folder, skills/<name>/, with its SKILL.md (front matter
// and instructions, the Agent Skills format) and any files it refers to: references, scripts,
// data. A skill saved before folders existed is a single skills/<name>.md; it reads the same,
// and its next save moves it into a folder (one commit).
//
// Agents read a skill's text with the skill tool, and its files either at /sb/skills/<name>/ in
// their container (a read-only copy without the history, synced to the machines that run the
// project's chats: exportSkills) or with the skill tool's file argument (a coordinator has no
// container). Only the server writes skills; nothing an agent writes becomes one.

const (
	maxSkillFiles         = 300       // files besides SKILL.md
	maxSkillFileBytes     = 4 << 20   // one file
	maxSkillBytes         = 16 << 20  // a skill's files together
	maxProjectSkillsBytes = 200 << 20 // all of a project's skills (what chats get at /sb/skills; under the sync's 256 MB)
	maxSkillPath          = 200       // characters of a file's path in its skill
	maxSkillFileRead      = 256 << 10
	skillMain             = "SKILL.md"
)

// SkillFile is one of a skill's files besides its SKILL.md.
type SkillFile struct {
	Path string `json:"path"`           // relative, with /
	Size int64  `json:"size"`           // bytes
	Exec bool   `json:"exec,omitempty"` // a script: runs from /sb/skills/<name>/
	Text bool   `json:"text"`           // UTF-8 text (else data: shown as its size)
}

// SkillData is a file to write into a skill: nil Data removes it.
type SkillData struct {
	Data []byte
	Exec bool
}

// ValidSkillFilePath: a relative path inside a skill folder, nothing hidden, never its SKILL.md.
func ValidSkillFilePath(p string) error {
	switch {
	case p == "" || len(p) > maxSkillPath || !utf8.ValidString(p) || hiddenIn(p) != "" || strings.ContainsAny(p, "\\\x00\n\r\t"):
		return fmt.Errorf("invalid file path %q", clip(p, 80))
	case path.Clean(p) != p || strings.HasPrefix(p, "/") || p == "." || strings.HasPrefix(p, "../"):
		return fmt.Errorf("file path %q must be relative and clean", clip(p, 80))
	case p == skillMain:
		return fmt.Errorf("%s is the skill's instructions, not one of its files", skillMain)
	case strings.Count(p, "/") > 8:
		return fmt.Errorf("file path %q is nested too deep", clip(p, 80))
	}
	for _, seg := range strings.Split(p, "/") {
		if strings.HasPrefix(seg, ".") {
			return fmt.Errorf("file path %q has a hidden part (%s): skills hold no hidden files", clip(p, 80), seg)
		}
	}
	return nil
}

// isText: UTF-8 without NULs (what an editor shows as text).
func isText(b []byte) bool { return utf8.Valid(b) && bytes.IndexByte(b, 0) < 0 }

// checkSkillFile refuses what a user couldn't see when approving it: hidden characters in a
// text file, or one of the project's secrets in any file (data too: agents read it all).
func (e *Engine) checkSkillFile(projectID, p string, b []byte) error {
	if len(b) > maxSkillFileBytes {
		return fmt.Errorf("%s is too large (%d KB; at most %d MB a file)", p, len(b)>>10, maxSkillFileBytes>>20)
	}
	if name := e.secretIn(projectID, string(b)); name != "" {
		return fmt.Errorf("%s contains the value of the secret %s; refer to it by its name instead", p, name)
	}
	if !isText(b) {
		return nil
	}
	if h := hiddenIn(string(b)); h != "" {
		return fmt.Errorf("%s contains a control or invisible character (%s)", p, h)
	}
	return nil
}

// maxSkillMain bounds a SKILL.md as stored (front matter and instructions): what is read back.
const maxSkillMain = maxSkillBody + maxSkillDesc*4 + 8192

// checkSkillMain checks a SKILL.md kept as written (pasted or imported): all of it, front
// matter included, is what agents read at /sb/skills, so none of it may hide anything.
func checkSkillMain(raw []byte) error {
	if len(raw) > maxSkillMain {
		return fmt.Errorf("its %s is too large (%d KB; at most %d KB)", skillMain, len(raw)>>10, maxSkillMain>>10)
	}
	if !utf8.Valid(raw) {
		return fmt.Errorf("its %s isn't UTF-8 text", skillMain)
	}
	if h := hiddenIn(string(raw)); h != "" {
		return fmt.Errorf("its %s contains a control or invisible character (%s)", skillMain, h)
	}
	return nil
}

func (e *Engine) skillFolder(projectID, name string) string {
	return filepath.Join(e.skillsDir(projectID), name)
}

// skillFiles lists a skill folder's files besides SKILL.md (regular files only), by path.
func skillFiles(dir string) ([]SkillFile, error) {
	var out []SkillFile
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() || rel == skillMain || !d.Type().IsRegular() {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		f := SkillFile{Path: rel, Size: fi.Size(), Exec: fi.Mode()&0o111 != 0}
		if fi.Size() <= maxSkillFileBytes {
			if b, err := os.ReadFile(p); err == nil {
				f.Text = isText(b)
			}
		}
		out = append(out, f)
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, err
}

// folderVersion: a hash of everything in a skill folder (its SKILL.md and every file, with
// whether it runs), so an editor's base sees a change to any of them.
func folderVersion(main []byte, dir string, files []SkillFile) string {
	h := sha256.New()
	h.Write(main)
	for _, f := range files {
		b, _ := os.ReadFile(filepath.Join(dir, filepath.FromSlash(f.Path)))
		sum := sha256.Sum256(b)
		fmt.Fprintf(h, "\x00%s\x00%t\x00%x", f.Path, f.Exec, sum)
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// SkillFileContent reads one of a project skill's files.
func (e *Engine) SkillFileContent(projectID, name, rel string) ([]byte, *SkillFile, error) {
	if !ValidSkillName(name) || ValidSkillFilePath(rel) != nil {
		return nil, nil, store.ErrNotFound
	}
	dir := e.skillFolder(projectID, name)
	p := filepath.Join(dir, filepath.FromSlash(rel))
	// every part a real directory or file, never a link (only the server writes here, but a
	// restored backup or a hand edit shouldn't reach outside)
	cur := dir
	for _, seg := range strings.Split(rel, "/") {
		cur = filepath.Join(cur, seg)
		fi, err := os.Lstat(cur)
		if err != nil || fi.Mode()&fs.ModeSymlink != 0 {
			return nil, nil, store.ErrNotFound
		}
	}
	fi, err := os.Lstat(p)
	if err != nil || !fi.Mode().IsRegular() {
		return nil, nil, store.ErrNotFound
	}
	if fi.Size() > maxSkillFileBytes {
		return nil, nil, fmt.Errorf("%s is too large to read", rel)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, nil, err
	}
	return b, &SkillFile{Path: rel, Size: fi.Size(), Exec: fi.Mode()&0o111 != 0, Text: isText(b)}, nil
}

// writeSkillFolder writes skill name: its SKILL.md (main) and files, then commits it with
// the legacy single file it replaces, as one change. With replaceAll the files given are
// all it has; else they change the ones it has (nil Data removes one). base, when set, is
// the version the change was made against. It returns whether the skill is new. The caller
// holds the project's skills lock.
// origin, when set, records where it came from ("" forgets it); nil keeps what it had.
func (e *Engine) writeSkillFolder(projectID, name string, main []byte, files map[string]SkillData, replaceAll bool,
	base *string, origin *string, msg, author string) (bool, error) {
	d := e.skillsDir(projectID)
	folder := filepath.Join(d, name)
	legacy := filepath.Join(d, name+".md")
	cur, curErr := e.readProjectSkill(projectID, name)
	isNew := errors.Is(curErr, store.ErrNotFound)
	if curErr != nil && !isNew {
		return false, curErr
	}
	if base != nil {
		v := ""
		if !isNew {
			v = cur.Version
		}
		if v != *base {
			return false, fmt.Errorf("%w: /%s was changed meanwhile; reload it and apply your edit again", store.ErrConflict, name)
		}
	}
	if fi, err := os.Lstat(folder); err == nil && !fi.IsDir() {
		return false, fmt.Errorf("skill %s can't be written", name)
	}
	// the files it will have
	all := map[string]SkillData{}
	if !replaceAll && !isNew && cur.folder {
		for _, f := range cur.Files {
			b, _, err := e.SkillFileContent(projectID, name, f.Path)
			if err != nil {
				return false, fmt.Errorf("reading %s: %v", f.Path, err)
			}
			all[f.Path] = SkillData{Data: b, Exec: f.Exec}
		}
	}
	for p, f := range files {
		if err := ValidSkillFilePath(p); err != nil {
			return false, err
		}
		if f.Data == nil {
			delete(all, p)
			continue
		}
		if err := e.checkSkillFile(projectID, p, f.Data); err != nil {
			return false, err
		}
		all[p] = f
	}
	var total int64 = int64(len(main))
	for _, f := range all {
		total += int64(len(f.Data))
	}
	if len(all) > maxSkillFiles {
		return false, fmt.Errorf("a skill holds at most %d files besides %s (this one: %d)", maxSkillFiles, skillMain, len(all))
	}
	if total > maxSkillBytes {
		return false, fmt.Errorf("a skill's files come to at most %d MB (this one: %.1f MB)", maxSkillBytes>>20, float64(total)/(1<<20))
	}
	if others := e.skillsBytes(projectID, name); others+total > maxProjectSkillsBytes {
		return false, fmt.Errorf("a project's skills come to at most %d MB together (the others: %.1f MB, this one: %.1f MB)", maxProjectSkillsBytes>>20, float64(others)/(1<<20), float64(total)/(1<<20))
	}
	// a file and a folder of the same name can't both be
	for p := range all {
		for q := p; strings.Contains(q, "/"); {
			q = q[:strings.LastIndex(q, "/")]
			if _, clash := all[q]; clash {
				return false, fmt.Errorf("%s is both a file and a folder", q)
			}
		}
	}
	if err := e.ensureSkillsRepo(projectID); err != nil {
		return false, err
	}
	// written aside, then swapped in: a failure leaves the skill as it was
	tag := randTag()
	stage := filepath.Join(d, ".stage-"+tag)
	_ = os.RemoveAll(stage)
	defer os.RemoveAll(stage)
	if err := os.MkdirAll(stage, 0o700); err != nil {
		return false, err
	}
	if err := os.WriteFile(filepath.Join(stage, skillMain), main, 0o644); err != nil {
		return false, err
	}
	keep := ""
	if origin != nil {
		keep = *origin
	} else if !isNew && cur.Origin != "" {
		keep = cur.Origin + "\n" + originAdapted // changed here since it was imported
	}
	if keep != "" {
		if err := os.WriteFile(filepath.Join(stage, ".origin"), []byte(keep+"\n"), 0o644); err != nil {
			return false, err
		}
	}
	for p, f := range all {
		dst := filepath.Join(stage, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return false, err
		}
		mode := os.FileMode(0o644)
		if f.Exec {
			mode = 0o755
		}
		if err := os.WriteFile(dst, f.Data, mode); err != nil {
			return false, err
		}
		_ = os.Chmod(dst, mode)
	}
	aside := filepath.Join(d, ".old-"+tag)
	hadFolder := false
	if _, err := os.Lstat(folder); err == nil {
		if err := os.Rename(folder, aside); err != nil {
			return false, err
		}
		hadFolder = true
	}
	legacyOld, legacyErr := os.ReadFile(legacy)
	restore := func() {
		_ = os.RemoveAll(folder)
		if hadFolder {
			_ = os.Rename(aside, folder)
		}
		if legacyErr == nil {
			_ = os.WriteFile(legacy, legacyOld, 0o600)
		}
		_, _ = skillGit(d, "reset", "-q", "--", name, name+".md")
	}
	if err := os.Rename(stage, folder); err != nil {
		restore()
		return false, err
	}
	if legacyErr == nil {
		_ = os.Remove(legacy)
	}
	if err := commitSkillPaths(d, []string{name, name + ".md"}, msg, author); err != nil {
		restore()
		return false, err
	}
	_ = os.RemoveAll(aside)
	return isNew, nil
}

// commitSkillPaths commits the changes under the given paths of the skills repository.
func commitSkillPaths(d string, all []string, msg, author string) error {
	var paths []string // (git refuses a path that is neither on disk nor in its index)
	for _, p := range all {
		if _, err := os.Lstat(filepath.Join(d, p)); err == nil {
			paths = append(paths, p)
		} else if out, _ := skillGit(d, "ls-files", "--", p); strings.TrimSpace(out) != "" {
			paths = append(paths, p)
		}
	}
	if len(paths) == 0 {
		return nil
	}
	args := append([]string{"add", "-A", "--"}, paths...)
	_, err := skillGit(d, args...)
	if err == nil {
		var out string
		out, err = skillGit(d, append([]string{"commit", "-q", "-m", msg, "--author", author + " <" + strings.ReplaceAll(author, " ", "-") + "@switchboard.local>", "--"}, paths...)...)
		if err != nil && (strings.Contains(out, "nothing to commit") || strings.Contains(out, "did not match any file")) {
			err = nil
		}
	}
	if err != nil {
		return fmt.Errorf("saving the skill's history failed (nothing was changed): %v", err)
	}
	return nil
}

func randTag() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// ---------- the copy agents read: /sb/skills ----------

// skillsLiveDir is the project's skills as chats see them (/sb/skills, read-only): one folder
// per project skill with its SKILL.md and files, no history. Made over again on each change,
// in place (it is bind-mounted into running chats).
func (e *Engine) skillsLiveDir(projectID string) string {
	return filepath.Join(e.projectDir(projectID), "skills-live")
}

// exportSkills makes the live copy match the project's skills, and tells the machines that
// run its chats to fetch it again.
// Called with the skills lock held (a save or delete).
func (e *Engine) exportSkills(projectID string) error {
	err := e.exportSkillsLocked(projectID)
	e.pushToMachines(projectID, "skills", map[string]string{"project_id": projectID})
	return err
}

// exportSkillsHere brings the live copy up to date (a chat starting here).
func (e *Engine) exportSkillsHere(projectID string) error {
	l := e.lock("skills:" + projectID)
	l.Lock()
	defer l.Unlock()
	return e.exportSkillsLocked(projectID)
}

func (e *Engine) exportSkillsLocked(projectID string) error {
	e.recoverSkillFolders(projectID)
	var buf bytes.Buffer
	if err := e.tarSkills(projectID, &buf); err != nil {
		return err
	}
	return SyncDirFromTar(e.skillsLiveDir(projectID), &buf)
}

// SkillsTar is the project's skills as chats see them, for a machine: a consistent snapshot
// (taken under the skills lock, never between a save's two renames).
func (e *Engine) SkillsTar(projectID string) ([]byte, error) {
	l := e.lock("skills:" + projectID)
	l.Lock()
	defer l.Unlock()
	e.recoverSkillFolders(projectID)
	var buf bytes.Buffer
	err := e.tarSkills(projectID, &buf)
	return buf.Bytes(), err
}

// recoverSkillFolders finishes what a save or delete cut short (the server stopped between
// its renames): a skill's previous folder set aside (.old-<tag>) comes back when the skill
// has none, else goes; a half-written new one (.stage-<tag>) goes. With the skills lock held.
func (e *Engine) recoverSkillFolders(projectID string) {
	d := e.skillsDir(projectID)
	entries, _ := os.ReadDir(d)
	for _, en := range entries {
		n := en.Name()
		switch {
		case strings.HasPrefix(n, ".stage-"):
			_ = os.RemoveAll(filepath.Join(d, n))
		case strings.HasPrefix(n, ".old-"):
			aside := filepath.Join(d, n)
			if b, err := os.ReadFile(filepath.Join(aside, skillMain)); err == nil {
				if s, err := ParseSkill(string(b)); err == nil && newSkillName(s.Name) == nil {
					if _, err := os.Lstat(filepath.Join(d, s.Name)); os.IsNotExist(err) {
						if _, err := os.Lstat(filepath.Join(d, s.Name+".md")); os.IsNotExist(err) {
							if os.Rename(aside, filepath.Join(d, s.Name)) == nil {
								log.Printf("skills of %s: restored /%s after an interrupted change", projectID, s.Name)
								continue
							}
						}
					}
				}
			}
			_ = os.RemoveAll(aside)
		}
	}
}

// tarSkills writes the project's skills as chats see them, as a tar: <name>/SKILL.md and
// <name>/<file> (a legacy single-file skill as its SKILL.md).
func (e *Engine) tarSkills(projectID string, w io.Writer) error {
	tw := tar.NewWriter(w)
	own, err := e.projectSkills(projectID)
	if err != nil {
		return err
	}
	add := func(name string, mode int64, b []byte) error {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(b)), Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		_, err := tw.Write(b)
		return err
	}
	for _, s := range own {
		main, err := e.skillMainBytes(projectID, s.Name)
		if err != nil {
			continue
		}
		if err := add(s.Name+"/"+skillMain, 0o644, main); err != nil {
			return err
		}
		for _, f := range s.Files {
			b, _, err := e.SkillFileContent(projectID, s.Name, f.Path)
			if err != nil {
				continue
			}
			mode := int64(0o644)
			if f.Exec {
				mode = 0o755
			}
			if err := add(s.Name+"/"+f.Path, mode, b); err != nil {
				return err
			}
		}
	}
	return tw.Close()
}

// skillMainBytes: a project skill's SKILL.md as stored (or its legacy single file).
func (e *Engine) skillMainBytes(projectID, name string) ([]byte, error) {
	if b, err := os.ReadFile(filepath.Join(e.skillFolder(projectID, name), skillMain)); err == nil {
		return b, nil
	}
	return os.ReadFile(filepath.Join(e.skillsDir(projectID), name+".md"))
}

// SyncDirFromTar makes dir hold exactly the tar's files (its top-level folders replaced one
// by one, the directory itself kept: it may be bind-mounted). Entries that aren't plain files
// and folders, or whose paths leave dir, are refused. Shared with the machine agent.
func SyncDirFromTar(dir string, r io.Reader) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tag := randTag()
	stage := filepath.Join(filepath.Dir(dir), "."+filepath.Base(dir)+"-"+tag)
	if err := os.MkdirAll(stage, 0o755); err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	tr := tar.NewReader(r)
	var total int64
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := h.Name
		if path.Clean(name) != name || strings.HasPrefix(name, "/") || strings.HasPrefix(name, "../") || name == ".." || strings.Contains(name, "/.") || strings.HasPrefix(name, ".") {
			return fmt.Errorf("bad path %q in skills", clip(name, 80))
		}
		if h.Typeflag != tar.TypeReg {
			return fmt.Errorf("%q isn't a plain file", clip(name, 80))
		}
		total += h.Size
		if total > 256<<20 {
			return fmt.Errorf("skills too large")
		}
		dst := filepath.Join(stage, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if h.Mode&0o111 != 0 {
			mode = 0o755
		}
		f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, io.LimitReader(tr, h.Size))
		f.Close()
		if err != nil {
			return err
		}
		_ = os.Chmod(dst, mode)
	}
	want := map[string]bool{}
	staged, _ := os.ReadDir(stage)
	for _, en := range staged {
		want[en.Name()] = true
		old := filepath.Join(dir, en.Name())
		if sameTree(filepath.Join(stage, en.Name()), old) { // unchanged: left in place (a chat may be working in it)
			continue
		}
		aside := filepath.Join(dir, ".old-"+tag+"-"+en.Name())
		_ = os.Rename(old, aside)
		if err := os.Rename(filepath.Join(stage, en.Name()), old); err != nil {
			_ = os.Rename(aside, old)
			return err
		}
		_ = os.RemoveAll(aside)
	}
	cur, _ := os.ReadDir(dir)
	for _, en := range cur {
		if !want[en.Name()] {
			_ = os.RemoveAll(filepath.Join(dir, en.Name()))
		}
	}
	return nil
}

// sameTree: two folders hold the same plain files (paths, bytes, whether they run).
func sameTree(a, b string) bool {
	list := func(root string) (map[string]os.FileInfo, bool) {
		out := map[string]os.FileInfo{}
		ok := true
		err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			fi, err := d.Info()
			if err != nil || !fi.Mode().IsRegular() {
				ok = false
				return filepath.SkipAll
			}
			rel, _ := filepath.Rel(root, p)
			out[rel] = fi
			return nil
		})
		return out, ok && err == nil
	}
	fa, okA := list(a)
	fb, okB := list(b)
	if !okA || !okB || len(fa) != len(fb) {
		return false
	}
	for rel, x := range fa {
		y, ok := fb[rel]
		if !ok || x.Size() != y.Size() || (x.Mode()&0o111 != 0) != (y.Mode()&0o111 != 0) {
			return false
		}
		ba, err1 := os.ReadFile(filepath.Join(a, rel))
		bb, err2 := os.ReadFile(filepath.Join(b, rel))
		if err1 != nil || err2 != nil || !bytes.Equal(ba, bb) {
			return false
		}
	}
	return true
}

// skillsBytes: the size of the project's skills on disk, but for one of them.
func (e *Engine) skillsBytes(projectID, except string) int64 {
	var n int64
	entries, _ := os.ReadDir(e.skillsDir(projectID))
	for _, en := range entries {
		name := strings.TrimSuffix(en.Name(), ".md")
		if name == except || strings.HasPrefix(en.Name(), ".") {
			continue
		}
		_ = filepath.WalkDir(filepath.Join(e.skillsDir(projectID), en.Name()), func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				if fi, err := d.Info(); err == nil && fi.Mode().IsRegular() {
					n += fi.Size()
				}
			}
			return nil
		})
	}
	return n
}
