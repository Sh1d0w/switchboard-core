package link

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/machine"
)

// greetMax bounds a link's first call: a stream nobody serves isn't waited for.
const greetMax = 30 * time.Second

// Helper is a helper's way to its control plane and its computer, over the link: what its agent
// takes as both (machine.Upstream, machine.Host). It never sees the machine's token.
type Helper struct {
	c     *Client
	ln    net.Listener
	hello Hello
	host  string // the control plane's, in URLs
}

var (
	_ machine.Upstream = (*Helper)(nil)
	_ machine.Host     = (*Helper)(nil)
)

// ErrOtherBuild: the other end of the link runs another build, or serves another control plane,
// than this helper: the helper is replaced, or starts again.
var ErrOtherBuild = errors.New("the link's other end isn't this helper's any more")

// Listen takes links on the unix socket at path, and waits for the first. lost is called when a
// later one isn't this helper's any more.
func Listen(ctx context.Context, path string, lost func(error)) (*Helper, error) {
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	context.AfterFunc(ctx, func() { ln.Close() })
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	h := &Helper{c: NewClient(), ln: ln}
	first := make(chan Hello, 1)
	go h.accept(first, lost)
	select {
	case h.hello = <-first:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	u, err := url.Parse(h.hello.Server)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("the link names no control plane (%q)", h.hello.Server)
	}
	h.host = u.Host
	return h, nil
}

func (h *Helper) accept(first chan<- Hello, lost func(error)) {
	var is *Hello
	for {
		c, err := h.ln.Accept()
		if err != nil {
			return
		}
		var got Hello
		err = h.c.Attach(c, func(rt http.RoundTripper) error {
			ctx, cancel := context.WithTimeout(context.Background(), greetMax)
			defer cancel()
			if err := call(ctx, rt, http.MethodGet, PathHello, nil, &got); err != nil {
				return err
			}
			if got.Build != core.Build || is != nil && got.Server != is.Server {
				return ErrOtherBuild
			}
			return nil
		})
		switch {
		case errors.Is(err, ErrOtherBuild):
			log.Printf("link: %v (it is %s, this is %s)", err, got.Build, core.Build)
			if is != nil {
				lost(err)
				return
			}
		case err != nil:
			log.Printf("link: %v", err)
		case is == nil:
			is = &got
			first <- got
		default:
			log.Print("link: back")
		}
	}
}

// call makes one of the link's own calls.
func call(ctx context.Context, rt http.RoundTripper, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://link"+path, body)
	if err != nil {
		return err
	}
	resp, err := rt.RoundTrip(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return errors.New(strings.TrimSpace(string(b)))
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}

// RoundTrip makes a call to the control plane, and to nothing else.
func (h *Helper) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != h.host {
		if r.Body != nil {
			r.Body.Close()
		}
		return nil, fmt.Errorf("the link reaches the control plane only, not %s", r.URL.Host)
	}
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host, r.Host = "http", "link", ""
	return h.c.RoundTrip(r)
}

func (h *Helper) URL() string { return h.hello.Server }

func (h *Helper) Info() machine.HostInfo { return h.hello.Host }

func (h *Helper) Reload(ctx context.Context) bool {
	var out Reloaded
	if err := call(ctx, h.c, http.MethodPost, PathReload, nil, &out); err != nil {
		log.Printf("link: another token: %v", err)
	}
	return out.Another
}

func (h *Helper) Rotate(ctx context.Context, boot string) error {
	return call(ctx, h.c, http.MethodPost, PathRotate, Rotate{boot}, nil)
}

func (h *Helper) Accepted(ctx context.Context) {
	if err := call(ctx, h.c, http.MethodPost, PathAccepted, nil, nil); err != nil {
		log.Printf("link: keeping the token: %v", err)
	}
}

func (h *Helper) Update(ctx context.Context) error {
	return call(ctx, h.c, http.MethodPost, PathUpdate, nil, nil)
}

func (h *Helper) Removed(ctx context.Context) error {
	return call(ctx, h.c, http.MethodPost, PathRemoved, nil, nil)
}

// pipeWait is how long a link waits for a helper that is starting.
const pipeWait = 15 * time.Second

// Pipe is one end of a link inside the helper's container: in and out (a `docker exec -i`'s) to
// the helper's socket at path, until either ends.
func Pipe(path string, in io.Reader, out io.Writer) error {
	c, err := net.Dial("unix", path)
	for start := time.Now(); err != nil; c, err = net.Dial("unix", path) {
		if time.Since(start) > pipeWait {
			return err
		}
		time.Sleep(100 * time.Millisecond)
	}
	defer c.Close()
	ended := make(chan error, 2)
	go func() { _, err := io.Copy(c, in); ended <- err }()
	go func() { _, err := io.Copy(out, c); ended <- err }()
	return <-ended
}
