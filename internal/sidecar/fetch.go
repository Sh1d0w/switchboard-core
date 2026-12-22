package sidecar

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Downloads of the sidecars' pinned programs (the Android emulator and images from Google's
// repository, Chrome for Testing from Google's storage): over HTTPS, through this machine's
// own network (never a chat's proxy), only from the host the kind allows, resumed by range
// after an interruption, then checked by size and SHA-256 before anything is unpacked. A file
// that fails the check is deleted. Unpacking goes into a temporary folder renamed into place,
// and refuses any entry (or link) that would land outside it.

// Download is one pinned file.
type Download struct {
	URL    string
	Size   int64
	SHA256 string
}

// ErrChecksum: a downloaded archive isn't the pinned one.
var ErrChecksum = errors.New("the download doesn't match its pinned checksum")

// ErrRedirect: the download was sent to a URL its kind may not use. Not tried again: where a
// pinned file comes from is policy too, so a host that moves needs its prefix allowed.
var ErrRedirect = errors.New("refusing the redirect")

// pinnedTransport: Go's defaults (the environment's proxy, HTTP/2, idle limits), with a
// connection or an answer that doesn't come failing the attempt; no limit on the whole body.
var pinnedTransport = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DialContext = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	t.TLSHandshakeTimeout = 30 * time.Second
	t.ResponseHeaderTimeout = time.Minute
	return t
}()

// PinnedClient is the HTTP client for pinned downloads (sidecars, Claude Code): redirects are
// followed only to URLs allowed accepts.
func PinnedClient(allowed func(url string) bool) *http.Client {
	return &http.Client{Transport: pinnedTransport, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if !allowed(req.URL.String()) {
			return fmt.Errorf("%w to %s", ErrRedirect, req.URL.Redacted())
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}}
}

// readIdle: how long a download may go without a byte before the attempt fails.
var readIdle = time.Minute

// Fetch downloads a pinned file to path (resuming path+".part"), reporting bytes done; allowed
// says whether its URL is one the kind may download from.
func Fetch(ctx context.Context, a Download, path string, allowed func(url string) bool, progress func(done, total int64)) error {
	if allowed == nil || !allowed(a.URL) {
		return fmt.Errorf("refusing to download from %s", a.URL)
	}
	if ok, _ := Verify(path, a); ok {
		return nil
	}
	_ = os.Remove(path)
	part := path + ".part"
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	c := PinnedClient(allowed)
	for attempt := 0; ; attempt++ {
		err := fetchOnce(ctx, c, a, part, progress)
		if err == nil {
			break
		}
		if ctx.Err() != nil || attempt >= 4 || errors.Is(err, ErrChecksum) || errors.Is(err, ErrRedirect) {
			return err
		}
		select { // (a dropped connection: resumed after a pause)
		case <-time.After(time.Duration(attempt+1) * 2 * time.Second):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	ok, err := Verify(part, a)
	if err != nil {
		return err
	}
	if !ok {
		_ = os.Remove(part)
		return fmt.Errorf("%s: %w", filepath.Base(a.URL), ErrChecksum)
	}
	return os.Rename(part, path)
}

func fetchOnce(parent context.Context, client *http.Client, a Download, part string, progress func(done, total int64)) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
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
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	stalled := time.AfterFunc(readIdle, cancel) // (reset at every byte that comes)
	defer stalled.Stop()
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
			stalled.Reset(readIdle)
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
			if ctx.Err() != nil && parent.Err() == nil {
				return fmt.Errorf("%s: nothing came for %s", filepath.Base(a.URL), readIdle)
			}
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

// Verify: path has the pinned file's size and SHA-256.
func Verify(path string, a Download) (bool, error) {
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

// Unpack unzips zp into dest (made through dest+".tmp", renamed into place). Entries and
// link targets that would leave the folder are refused; modes are 0755 for executables,
// 0644 otherwise.
func Unpack(zp, dest string) error {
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
	// Writes go through the root, so a link from an earlier entry can't carry a later one outside.
	root, err := os.OpenRoot(dest)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, f := range r.File {
		name := filepath.FromSlash(f.Name)
		if !filepath.IsLocal(name) {
			return fmt.Errorf("the archive's entry %q leaves its folder", f.Name)
		}
		m := f.Mode()
		switch {
		case m.IsDir():
			if err := root.MkdirAll(name, 0o755); err != nil {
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
			if err := root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
				return err
			}
			if err := root.Symlink(target, name); err != nil {
				return err
			}
		case m.IsRegular():
			if err := root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
				return err
			}
			perm := os.FileMode(0o644)
			if m&0o111 != 0 {
				perm = 0o755
			}
			if err := writeEntry(root, f, name, perm); err != nil {
				return err
			}
		default:
			return fmt.Errorf("the archive's entry %q isn't a file, folder or link", f.Name)
		}
	}
	return nil
}

func writeEntry(root *os.Root, f *zip.File, name string, perm os.FileMode) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	w, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(w, rc); err != nil {
		w.Close()
		return err
	}
	return w.Close()
}
