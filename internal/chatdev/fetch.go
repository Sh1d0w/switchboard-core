package chatdev

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Downloads: over HTTPS from Google's repository (dl.google.com), through this machine's own
// network (never a chat's proxy), resumed by range after an interruption, then checked by
// size and SHA-256 before anything is unpacked. A file that fails the check is deleted.
// Unpacking goes into a temporary folder renamed into place, and refuses any entry (or link)
// that would land outside it.

// ErrChecksum: a downloaded archive isn't the pinned one.
var ErrChecksum = errors.New("the download doesn't match its pinned checksum")

// fetchClient is the HTTP client downloads use (tests replace it).
var fetchClient = &http.Client{Timeout: 0}

// allowedHost: pinned URLs only ever point at Google's repository (tests add theirs).
var allowedHost = func(u string) bool { return strings.HasPrefix(u, "https://dl.google.com/android/repository/") }

// fetch downloads a pinned archive to path (resuming path+".part"), reporting bytes done.
func fetch(ctx context.Context, a Archive, path string, progress func(done, total int64)) error {
	if !allowedHost(a.URL) {
		return fmt.Errorf("refusing to download from %s", a.URL)
	}
	if ok, _ := verify(path, a); ok {
		return nil
	}
	_ = os.Remove(path)
	part := path + ".part"
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	for attempt := 0; ; attempt++ {
		err := fetchOnce(ctx, a, part, progress)
		if err == nil {
			break
		}
		if ctx.Err() != nil || attempt >= 4 || errors.Is(err, ErrChecksum) {
			return err
		}
		select { // (a dropped connection: resumed after a pause)
		case <-time.After(time.Duration(attempt+1) * 2 * time.Second):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	ok, err := verify(part, a)
	if err != nil {
		return err
	}
	if !ok {
		_ = os.Remove(part)
		return fmt.Errorf("%s: %w", filepath.Base(a.URL), ErrChecksum)
	}
	return os.Rename(part, path)
}

func fetchOnce(ctx context.Context, a Archive, part string, progress func(done, total int64)) error {
	f, err := os.OpenFile(part, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	have, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	if have > a.Size { // (not this archive's start)
		if err := f.Truncate(0); err != nil {
			return err
		}
		have, _ = f.Seek(0, io.SeekStart)
	}
	if have == a.Size {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.URL, nil)
	if err != nil {
		return err
	}
	if have > 0 {
		req.Header.Set("Range", "bytes="+strconv.FormatInt(have, 10)+"-")
	}
	resp, err := fetchClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusPartialContent && have > 0:
	case resp.StatusCode == http.StatusOK:
		if have > 0 { // (no range support: from the start)
			if err := f.Truncate(0); err != nil {
				return err
			}
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				return err
			}
			have = 0
		}
	default:
		return fmt.Errorf("%s: %s", filepath.Base(a.URL), resp.Status)
	}
	buf := make([]byte, 256<<10)
	last := time.Time{}
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if have+int64(n) > a.Size {
				return fmt.Errorf("%s: %w (longer than pinned)", filepath.Base(a.URL), ErrChecksum)
			}
			if _, err := f.Write(buf[:n]); err != nil {
				return err
			}
			have += int64(n)
			if progress != nil && time.Since(last) > 500*time.Millisecond {
				progress(have, a.Size)
				last = time.Now()
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	if progress != nil {
		progress(have, a.Size)
	}
	if have != a.Size {
		return fmt.Errorf("%s: the download stopped at %d of %d bytes", filepath.Base(a.URL), have, a.Size)
	}
	return f.Sync()
}

// verify: path has the archive's size and SHA-256.
func verify(path string, a Archive) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || fi.Size() != a.Size {
		return false, err
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, err
	}
	return strings.EqualFold(hex.EncodeToString(h.Sum(nil)), a.SHA256), nil
}

// unpack unzips zp into dest (made through dest+".tmp", renamed into place). Entries and
// link targets that would leave the folder are refused; modes are 0755 for executables,
// 0644 otherwise.
func unpack(zp, dest string) error {
	tmp := dest + ".tmp"
	_ = os.RemoveAll(tmp)
	if err := unzipTo(zp, tmp); err != nil {
		_ = os.RemoveAll(tmp)
		return err
	}
	_ = os.RemoveAll(dest)
	return os.Rename(tmp, dest)
}

func unzipTo(zp, dest string) error {
	r, err := zip.OpenReader(zp)
	if err != nil {
		return err
	}
	defer r.Close()
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return err
	}
	for _, f := range r.File {
		name := filepath.FromSlash(f.Name)
		if !filepath.IsLocal(name) {
			return fmt.Errorf("the archive's entry %q leaves its folder", f.Name)
		}
		p := filepath.Join(dest, name)
		m := f.Mode()
		switch {
		case m.IsDir():
			if err := os.MkdirAll(p, 0o755); err != nil {
				return err
			}
		case m&os.ModeSymlink != 0:
			rc, err := f.Open()
			if err != nil {
				return err
			}
			t, err := io.ReadAll(io.LimitReader(rc, 4096))
			rc.Close()
			if err != nil {
				return err
			}
			target := string(t)
			if filepath.IsAbs(target) || !filepath.IsLocal(filepath.Join(filepath.Dir(name), target)) {
				return fmt.Errorf("the archive's link %q leaves its folder", f.Name)
			}
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return err
			}
			if err := os.Symlink(target, p); err != nil {
				return err
			}
		case m.IsRegular():
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return err
			}
			perm := os.FileMode(0o644)
			if m&0o111 != 0 {
				perm = 0o755
			}
			if err := writeEntry(f, p, perm); err != nil {
				return err
			}
		default:
			return fmt.Errorf("the archive's entry %q isn't a file, folder or link", f.Name)
		}
	}
	return nil
}

func writeEntry(f *zip.File, p string, perm os.FileMode) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	w, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(w, rc); err != nil {
		w.Close()
		return err
	}
	return w.Close()
}
