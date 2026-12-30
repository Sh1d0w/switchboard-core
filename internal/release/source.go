package release

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

// Where releases come from: GitHub releases of Sh1d0w/switchboard-core (docs/RELEASING.md),
// which is public: each file is downloaded, without a token or any credential, from its public
// URL, https://github.com/<repo>/releases/download/v<V>/<file> (or releases/latest/download/
// <file>), which redirects to GitHub's storage. A 404 means there is no such release (or file).
// (The other way, a file the user picks, is `--from DIR`: Fetcher.Dir.) Whatever the path, the
// file must match the signed manifest: the source is not trusted.

// Repo is the GitHub repository releases come from.
const Repo = "Sh1d0w/switchboard-core"

// TestURLEnv names a test-only setting: a server on this computer (a loopback address) that
// mimics GitHub's public release paths, used instead of github.com. Signatures are checked
// exactly as always. docs/RELEASING.md, "A dry run".
const TestURLEnv = "SB_RELEASE_TEST_URL"

// Source downloads a release's files.
type Source struct {
	Repo string // owner/name
	Web  string // https://github.com
	HTTP *http.Client
	test bool // SB_RELEASE_TEST_URL: plain http allowed (loopback only)
}

// NewSource is the real source, or the test server named by SB_RELEASE_TEST_URL (getenv).
func NewSource(getenv func(string) string) (*Source, error) {
	s := &Source{Repo: Repo, Web: "https://github.com"}
	s.HTTP = &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment, TLSHandshakeTimeout: 15 * time.Second, ResponseHeaderTimeout: 60 * time.Second,
		},
		CheckRedirect: func(r *http.Request, via []*http.Request) error { return s.checkRedirect(r, via) },
	}
	if t := getenv(TestURLEnv); t != "" {
		u, err := url.Parse(t)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || !loopback(u.Hostname()) {
			return nil, fmt.Errorf("%s=%q isn't an http(s) URL on this computer (127.0.0.1, ::1 or localhost): it is for tests only", TestURLEnv, t)
		}
		s.Web = strings.TrimRight(t, "/")
		s.HTTP.Transport.(*http.Transport).Proxy = nil
		s.test = true
	}
	return s, nil
}

// loopback: a host name that can only be this computer.
func loopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// checkRedirect: at most 10, and to https only (a test source: http too).
func (s *Source) checkRedirect(r *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("too many redirects")
	}
	if err := s.secure(r.URL); err != nil {
		return err
	}
	return nil
}

// secure refuses a URL that isn't https, except from a test source.
func (s *Source) secure(u *url.URL) error {
	if u.Scheme == "https" || (s.test && u.Scheme == "http") {
		return nil
	}
	return fmt.Errorf("redirected to %s over %s, not https: refused", u.Host, u.Scheme)
}

// errNotFound is a file the source doesn't have.
var errNotFound = errors.New("not found")

// Open downloads one file of release version ("" or "latest": the latest release) and returns
// its body and size (-1 unknown). The caller checks it against the signed manifest.
func (s *Source) Open(ctx context.Context, version, name string) (io.ReadCloser, int64, error) {
	tag := ""
	if version != "" && version != "latest" {
		if !IsRelease(version) {
			return nil, 0, fmt.Errorf("%q isn't a release version", version)
		}
		tag = "v" + version
	}
	if !assetName.MatchString(name) {
		return nil, 0, fmt.Errorf("%q isn't a release file's name", name)
	}
	public := s.Web + "/" + s.Repo + "/releases/latest/download/" + name
	if tag != "" {
		public = s.Web + "/" + s.Repo + "/releases/download/" + tag + "/" + name
	}
	body, size, err := s.get(ctx, public)
	if !errors.Is(err, errNotFound) {
		return body, size, err
	}
	what, other := "release "+version, "name another version"
	if tag == "" {
		what, other = "the latest release", `name a version ("latest" skips pre-releases)`
	}
	return nil, 0, fmt.Errorf("%s of %s has no %s (HTTP 404: no such release, or no such file in it; the releases are at %s/%s/releases): "+
		"%s, or download the release's files yourself and pass --from DIR", what, s.Repo, name, s.Web, s.Repo, other)
}

// get GETs u, with no credentials of any kind; 404 is errNotFound.
func (s *Source) get(ctx context.Context, u string) (io.ReadCloser, int64, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := Do(s.HTTP, req, DownloadStall)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) { // (its URL may be a redirect's, signed: not for a log)
			err = ue.Err
		}
		return nil, 0, fmt.Errorf("downloading from %s: %v", hostOf(u), err)
	}
	if resp.StatusCode == http.StatusOK {
		return resp.Body, resp.ContentLength, nil
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, 0, errNotFound
	}
	return nil, 0, fmt.Errorf("HTTP %d from %s", resp.StatusCode, hostOf(u))
}

// DownloadStall is how long a download may go without a byte before it is given up.
var DownloadStall = 60 * time.Second

// Do sends req with c and gives it up when no answer comes within answer, or when its body then
// goes DownloadStall without a byte: a connection that stays open but quiet would otherwise be
// waited on for ever. The caller closes resp.Body, as always.
func Do(c *http.Client, req *http.Request, answer time.Duration) (*http.Response, error) {
	ctx, cancel := context.WithCancel(req.Context())
	st := &stallBody{cancel: cancel}
	st.timer = time.AfterFunc(answer, st.stall)
	resp, err := c.Do(req.WithContext(ctx))
	if err != nil {
		st.timer.Stop()
		cancel()
		var ue *url.Error
		if st.stalled.Load() && errors.As(err, &ue) {
			ue.Err = fmt.Errorf("no answer for %s", answer)
		}
		return nil, err
	}
	if !st.timer.Stop() { // (it ran out just as the answer came)
		resp.Body.Close()
		cancel()
		return nil, &url.Error{Op: "Get", URL: req.URL.String(), Err: fmt.Errorf("no answer for %s", answer)}
	}
	st.timer.Reset(DownloadStall)
	st.body = resp.Body
	resp.Body = st
	return resp, nil
}

type stallBody struct {
	body    io.ReadCloser
	timer   *time.Timer
	cancel  context.CancelFunc
	stalled atomic.Bool
}

func (b *stallBody) stall() { b.stalled.Store(true); b.cancel() }

func (b *stallBody) Read(p []byte) (int, error) {
	n, err := b.body.Read(p)
	if n > 0 {
		b.timer.Reset(DownloadStall)
	}
	if err != nil && err != io.EOF && b.stalled.Load() {
		err = fmt.Errorf("the download stalled (nothing for %s)", DownloadStall)
	}
	return n, err
}

func (b *stallBody) Close() error {
	b.timer.Stop()
	err := b.body.Close()
	b.cancel()
	return err
}

func hostOf(u string) string {
	if p, err := url.Parse(u); err == nil && p.Host != "" {
		return p.Host
	}
	return "the release source"
}

// readSmall reads a small file of a release (the manifest, the signature) whole.
func readSmall(body io.ReadCloser, name string) ([]byte, error) {
	defer body.Close()
	var b bytes.Buffer
	n, err := io.Copy(&b, io.LimitReader(body, MaxUpdateSig+1))
	if err != nil {
		return nil, fmt.Errorf("downloading %s: %v", name, err)
	}
	if n > MaxUpdateSig {
		return nil, fmt.Errorf("%s is over %d KB: not a release's", name, MaxUpdateSig>>10)
	}
	return b.Bytes(), nil
}
