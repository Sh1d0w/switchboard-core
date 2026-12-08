package backup

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// What an archive may hold, and how it is restored. Only these paths of a data directory
// are accepted (anything else refuses the archive), only as plain files, and git
// directories come back without anything git would run or follow: no hooks, no alternates
// or links to other repositories, and a config written here (keeping only the object and
// ref formats).
//
//	switchboard.db vault.key machine-id instance
//	blobs/<sha256>
//	projects/<id>/memory/…           (the memory's files and its .git)
//	projects/<id>/skills/…           (the project's skills and their .git)
//	projects/<id>/repos/<name>.git/… (the shared repositories, bare)

var (
	idRe   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	repoRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}\.git$`)
	shaRe  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

var topFiles = map[string]bool{"switchboard.db": true, "vault.key": true, "machine-id": true, "instance": true}

// checkName checks an archive entry's name: under data/, clean, and one of the paths above.
func checkName(name string) error {
	rel, ok := strings.CutPrefix(name, DataPrefix)
	if !ok || rel == "" || len(name) > 4096 || strings.ContainsAny(name, "\\\x00") || path.Clean(rel) != rel || path.IsAbs(rel) {
		return fmt.Errorf("unexpected path %q", name)
	}
	for _, c := range strings.Split(rel, "/") {
		if c == "" || c == "." || c == ".." {
			return fmt.Errorf("unexpected path %q", name)
		}
	}
	if _, _, err := classify(rel); err != nil {
		return err
	}
	return nil
}

type place int

const (
	placeTop place = iota
	placeBlob
	placeMemory // a memory's work tree
	placeGitDir // inside a git directory (a memory's .git or a bare repository)
)

// classify says where a data path belongs; for git directories, inner is the path inside
// the git directory.
func classify(rel string) (p place, inner string, err error) {
	parts := strings.Split(rel, "/")
	bad := fmt.Errorf("unexpected path %q in the backup", rel)
	switch {
	case len(parts) == 1 && topFiles[rel]:
		return placeTop, "", nil
	case len(parts) == 2 && parts[0] == "blobs" && shaRe.MatchString(parts[1]):
		return placeBlob, "", nil
	case len(parts) >= 4 && parts[0] == "projects" && idRe.MatchString(parts[1]) && (parts[2] == "memory" || parts[2] == "skills"):
		rest := parts[3:]
		if rest[0] == ".git" {
			if len(rest) == 1 {
				return 0, "", bad
			}
			return placeGitDir, strings.Join(rest[1:], "/"), nil
		}
		for _, c := range rest {
			if c == ".git" { // a repository inside the memory: never made by Switchboard
				return 0, "", bad
			}
		}
		return placeMemory, "", nil
	case len(parts) >= 5 && parts[0] == "projects" && idRe.MatchString(parts[1]) && parts[2] == "repos" && repoRe.MatchString(parts[3]) && parts[3] != "..git":
		return placeGitDir, strings.Join(parts[4:], "/"), nil
	}
	return 0, "", bad
}

// SkipInGitDir: what of a git directory is never backed up or restored: hooks (they run),
// links to other repositories (alternates, worktrees, submodules), locks and temporary
// files, and the caches git rebuilds.
func SkipInGitDir(inner string) bool {
	first, _, _ := strings.Cut(inner, "/")
	base := path.Base(inner)
	switch {
	case first == "hooks" || first == "worktrees" || first == "modules":
		return true
	case inner == "commondir" || inner == "gitdir" || inner == "objects/info/alternates" || inner == "objects/info/http-alternates":
		return true
	case strings.HasSuffix(base, ".lock") || strings.HasPrefix(base, "tmp_") || strings.HasPrefix(base, "incoming-") || strings.HasPrefix(inner, "objects/incoming-"):
		return true
	case inner == "objects/info/packs" || inner == "objects/info/commit-graph" || strings.HasPrefix(inner, "objects/info/commit-graphs/"):
		return true
	case inner == "FETCH_HEAD" || inner == "ORIG_HEAD" || inner == "gc.pid" || inner == "gc.log":
		return true
	}
	return false
}

// SanitizeGitConfig writes a git directory's config anew, keeping only the repository's
// object and ref storage formats from the old one: nothing git would run (fsmonitor,
// sshCommand, hooksPath, aliases, filters) survives.
func SanitizeGitConfig(old []byte, bare bool) []byte {
	ext := map[string]string{}
	section := ""
	sc := bufio.NewScanner(bytes.NewReader(old))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "[") {
			end := strings.Index(line, "]")
			if end < 0 {
				section = ""
				continue
			}
			section = strings.ToLower(strings.TrimSpace(line[1:end]))
			line = strings.TrimSpace(line[end+1:])
		}
		if section != "extensions" || line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k, v = strings.ToLower(strings.TrimSpace(k)), strings.ToLower(strings.Trim(strings.TrimSpace(v), `"`))
		switch {
		case k == "objectformat" && (v == "sha1" || v == "sha256"):
			ext[k] = v
		case k == "refstorage" && (v == "files" || v == "reftable"):
			ext[k] = v
		}
	}
	var b strings.Builder
	formatVersion := 0
	if len(ext) > 0 {
		formatVersion = 1
	}
	fmt.Fprintf(&b, "[core]\n\trepositoryformatversion = %d\n\tfilemode = true\n\tbare = %t\n", formatVersion, bare)
	if !bare {
		b.WriteString("\tlogallrefupdates = true\n")
	}
	if len(ext) > 0 {
		b.WriteString("[extensions]\n")
		for _, k := range []string{"objectformat", "refstorage"} {
			if v, ok := ext[k]; ok {
				fmt.Fprintf(&b, "\t%s = %s\n", k, v)
			}
		}
	}
	return []byte(b.String())
}

// Extract restores an archive into dir (an empty directory that becomes the data
// directory): every file is checked as it is written and against the manifest at the end.
// On an error, dir holds part of the archive and must be removed by the caller.
func Extract(r io.Reader, key []byte, dir string, check func(Meta) error) (Meta, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return Meta{}, err
	}
	defer root.Close()
	gitDirs := map[string]bool{}
	meta, _, err := Read(r, key, check, func(f File) error {
		p, inner, err := classify(f.Rel)
		if err != nil {
			return err
		}
		if p == placeGitDir {
			gitDirs[strings.TrimSuffix(strings.TrimSuffix(f.Rel, inner), "/")] = true
		}
		bare := strings.HasPrefix(f.Rel, "projects/") && strings.Split(f.Rel, "/")[2] == "repos"
		if p == placeGitDir {
			if SkipInGitDir(inner) {
				return nil
			}
			if inner == "config" {
				if f.Size > 1<<20 {
					return fmt.Errorf("%w: %s too large", ErrDamaged, f.Rel)
				}
				old, err := io.ReadAll(f.R)
				if err != nil {
					return damaged(err)
				}
				return write(root, f.Rel, bytes.NewReader(SanitizeGitConfig(old, bare)), -1)
			}
		}
		return write(root, f.Rel, f.R, f.Size)
	})
	if err != nil {
		return meta, err
	}
	for d := range gitDirs {
		if err := GitSkeleton(filepath.Join(dir, filepath.FromSlash(d))); err != nil {
			return meta, err
		}
	}
	return meta, nil
}

// write creates a new file (never an existing one) in root and copies size bytes into it
// (all of r when size < 0).
func write(root *os.Root, rel string, r io.Reader, size int64) error {
	if d := path.Dir(rel); d != "." {
		if err := root.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	f, err := root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	var n int64
	if size < 0 {
		_, err = io.Copy(f, r)
	} else {
		n, err = io.CopyN(f, r, size)
		if err == nil && n != size {
			err = io.ErrUnexpectedEOF
		}
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("%w: %s is cut short", ErrDamaged, rel)
	}
	return err
}
