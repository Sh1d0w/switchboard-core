package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// client sends the model client's requests: no redirects (the next host would get the key),
// and no time limit of its own: a turn lasts as long as its context.
var client = &http.Client{CheckRedirect: NoRedirect}

// The limits on a streamed answer: one event (the bytes between two blank lines), and the
// whole stream. Variables for the tests.
var (
	maxEvent  int64 = 4 << 20
	maxStream int64 = 64 << 20
)

// The retry: after retryPause, or the vendor's Retry-After up to maxRetryWait. pause waits
// (the tests replace it).
var (
	retryPause   = time.Second
	maxRetryWait = 10 * time.Second
	pause        = func(ctx context.Context, d time.Duration) error {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			return nil
		}
	}
)

// HTTPError is a provider's refusal: an answer other than 2xx, or an error it sent inside a
// stream that had begun.
type HTTPError struct {
	Status  int    // the HTTP status, or the code an error inside a stream gave (0: none)
	Message string // the vendor's message, clipped, the key masked
}

func (e *HTTPError) Error() string {
	if e.Status == 0 {
		return "the model's provider failed the request: " + e.Message
	}
	return fmt.Sprintf("the model's provider answered HTTP %d: %s", e.Status, e.Message)
}

// sender sends a turn's request: the body shaped (the effort, OpenRouter's tier), and sent
// once more after a pause when it fails before anything was streamed (no connection, or the
// vendor answered 429 or 5xx). An answer other than 2xx becomes an *HTTPError; a 2xx body is
// held to the stream's limits. The Anthropic SDK sends through it too (its Do).
type sender struct {
	p      Provider
	effort string
	route  string // the route after the version path, for Shape ("/messages")
}

func (s sender) Do(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	var body []byte
	if req.Body != nil {
		b, err := io.ReadAll(req.Body)
		req.Body.Close()
		if err != nil {
			return nil, err
		}
		if body, err = Shape(s.p.Kind, s.route, b, true, s.effort, s.p.Tier); err != nil {
			return nil, err
		}
	}
	for attempt := 0; ; attempt++ {
		r := req.Clone(ctx)
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
		r.ContentLength = int64(len(body))
		resp, err := client.Do(r)
		wait := retryPause
		switch {
		case err != nil:
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			err = masked(err, s.p.APIKey)
		case resp.StatusCode >= 200 && resp.StatusCode < 300:
			resp.Body = &capped{rc: resp.Body}
			return resp, nil
		default:
			herr := refusal(resp, s.p.APIKey)
			if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
				return nil, herr
			}
			err = herr
			if d, ok := retryAfter(resp.Header.Get("Retry-After")); ok {
				wait = min(d, maxRetryWait)
			}
		}
		if attempt > 0 {
			return nil, err
		}
		if perr := pause(ctx, wait); perr != nil {
			return nil, perr
		}
	}
}

// retryAfter reads a Retry-After header: seconds, or a time.
func retryAfter(v string) (time.Duration, bool) {
	if v = strings.TrimSpace(v); v == "" {
		return 0, false
	}
	if n, err := strconv.Atoi(v); err == nil && n >= 0 {
		return time.Duration(min(n, 3600)) * time.Second, true
	}
	if t, err := http.ParseTime(v); err == nil {
		return max(0, time.Until(t)), true
	}
	return 0, false
}

// refusal reads an answer other than 2xx into an *HTTPError (and closes it).
func refusal(resp *http.Response, key string) *HTTPError {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	msg := vendorMessage(b)
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		msg = "the provider redirected the request, and redirects aren't followed"
	}
	if msg == "" {
		msg = http.StatusText(resp.StatusCode)
	}
	return &HTTPError{Status: resp.StatusCode, Message: clean(msg, key)}
}

// vendorMessage is the message in a vendor's error body: {"error": {"message"}} (OpenAI,
// Anthropic, Google, OpenRouter), {"error": "text"}, {"message"} or {"detail"} (some
// self-hosted servers), a list of those (Google), or the body's own text.
func vendorMessage(b []byte) string {
	var v any
	if json.Unmarshal(b, &v) != nil {
		return strings.TrimSpace(string(b))
	}
	if l, ok := v.([]any); ok && len(l) > 0 {
		v = l[0]
	}
	x, _ := v.(map[string]any)
	str := func(v any) string { s, _ := v.(string); return strings.TrimSpace(s) }
	switch e := x["error"].(type) {
	case string:
		return strings.TrimSpace(e)
	case map[string]any:
		if m := str(e["message"]); m != "" {
			return m
		}
	}
	for _, k := range []string{"message", "detail"} {
		if m := str(x[k]); m != "" {
			return m
		}
	}
	return strings.TrimSpace(string(b))
}

// clean masks the key in a message (before clipping, so a cut can't leave part of it) and
// clips it to 300 characters, on one line.
func clean(msg, key string) string {
	if key != "" {
		msg = strings.ReplaceAll(msg, key, "[key]")
	}
	msg = strings.Join(strings.Fields(msg), " ")
	if r := []rune(msg); len(r) > 300 {
		msg = string(r[:300]) + "…"
	}
	return msg
}

// masked is err with the key masked, should its text hold it.
func masked(err error, key string) error {
	if key != "" && strings.Contains(err.Error(), key) {
		return errors.New(strings.ReplaceAll(err.Error(), key, "[key]"))
	}
	return err
}

// capped ends a response body that grows past the limits: an event (the bytes up to a blank
// line) over maxEvent, or the whole over maxStream.
type capped struct {
	rc                 io.ReadCloser
	total, event, line int64
}

func (c *capped) Read(p []byte) (int, error) {
	n, err := c.rc.Read(p)
	for _, b := range p[:n] {
		c.total++
		c.event++
		switch b {
		case '\n':
			if c.line == 0 {
				c.event = 0
			}
			c.line = 0
		case '\r':
		default:
			c.line++
		}
		if c.event > maxEvent {
			return 0, fmt.Errorf("the model's stream sent an event over %d bytes", maxEvent)
		}
	}
	if c.total > maxStream {
		return 0, fmt.Errorf("the model's stream went over %d bytes", maxStream)
	}
	return n, err
}

func (c *capped) Close() error { return c.rc.Close() }

// sseReader reads server-sent events.
type sseReader struct{ r *bufio.Reader }

func newSSE(body io.Reader) *sseReader { return &sseReader{r: bufio.NewReaderSize(body, 64<<10)} }

// next is the next event: its name and its data (data lines joined by "\n"); io.EOF at the
// end.
func (s *sseReader) next() (string, []byte, error) {
	var name string
	var data []byte
	has := false
	for {
		line, err := s.line()
		if err != nil && (err != io.EOF || len(line) == 0) {
			if err == io.EOF && has { // (the last event, without its blank line)
				return name, data, nil
			}
			return "", nil, err
		}
		if len(line) == 0 {
			if has {
				return name, data, nil
			}
			name = ""
			continue
		}
		field, value, _ := bytes.Cut(line, []byte(":"))
		value = bytes.TrimPrefix(value, []byte(" "))
		switch string(field) {
		case "event":
			name = string(value)
		case "data":
			if has {
				data = append(data, '\n')
			}
			data = append(data, value...)
			has = true
		}
	}
}

// line is the next line without its line end.
func (s *sseReader) line() ([]byte, error) {
	var out []byte
	for {
		chunk, err := s.r.ReadSlice('\n')
		out = append(out, chunk...)
		if err == bufio.ErrBufferFull {
			continue
		}
		out = bytes.TrimRight(out, "\r\n")
		return out, err
	}
}

// post sends a turn's request body to the provider's route (query: after it, e.g.
// "?alt=sse") and opens its stream.
func post(ctx context.Context, r Request, route, query string, body any) (*http.Response, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := NewRequest(ctx, r.Provider, http.MethodPost, route+query, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	return sender{p: r.Provider, effort: r.Effort, route: route}.Do(req)
}

// sseTurn is a turn whose answer is server-sent events, each given to event; end is called
// when the stream ends without event having ended the turn.
func sseTurn(ctx context.Context, kind string, resp *http.Response, event func(a *assembly, name string, data []byte) error, end func(a *assembly) error) *Stream {
	sse := newSSE(resp.Body)
	return newStream(ctx, kind, resp.Body, func(a *assembly) error {
		name, data, err := sse.next()
		if err == io.EOF {
			return end(a)
		}
		if err != nil {
			return err
		}
		return event(a, name, data)
	})
}

// streamError is an error a vendor sent inside a stream ({"error": {"code", "message"}}, or
// {"error": "text"}), or nil when the event isn't one.
func streamError(x map[string]any, key string) error {
	e, ok := x["error"]
	if !ok || e == nil {
		return nil
	}
	status := 0
	if o, ok := e.(map[string]any); ok {
		if c, ok := o["code"].(float64); ok && c >= 400 && c < 600 {
			status = int(c)
		}
	}
	b, _ := json.Marshal(x)
	msg := vendorMessage(b)
	return &HTTPError{Status: status, Message: clean(msg, key)}
}
