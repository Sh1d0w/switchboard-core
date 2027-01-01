package link

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"testing"
)

// pipes are the two ends of a stream as a `docker exec -i` gives it: a pipe each way.
type pipes struct {
	io.Reader
	io.Writer
	close func()
}

func (p pipes) Close() error { p.close(); return nil }

func pair(t *testing.T) (a, b io.ReadWriteCloser) {
	t.Helper()
	r1, w1, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	r2, w2, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	a = pipes{r1, w2, func() { r1.Close(); w2.Close() }}
	b = pipes{r2, w1, func() { r2.Close(); w1.Close() }}
	t.Cleanup(func() { a.Close(); b.Close() })
	return a, b
}

// linked is a client whose calls h answers, and the end of its serving side.
func linked(t *testing.T, c *Client, h http.Handler) (far io.Closer, served <-chan error) {
	t.Helper()
	a, b := pair(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, a, h) }()
	if err := c.Attach(b, greet); err != nil {
		t.Fatal(err)
	}
	return a, done
}

func greet(rt http.RoundTripper) error {
	req, _ := http.NewRequest("GET", "http://link/hello", nil)
	resp, err := rt.RoundTrip(req)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

func get(c *Client, path string, body io.Reader) (string, error) {
	resp, err := (&http.Client{Transport: c}).Post("http://link"+path, "", body)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return string(b), err
}

// A held poll, a stream read as it comes and 200 uploads at once share the one connection.
func TestCallsShareTheLink(t *testing.T) {
	c, letGo := NewClient(), make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/hello", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("/poll", func(w http.ResponseWriter, _ *http.Request) { <-letGo; fmt.Fprint(w, "polled") })
	next := make(chan string)
	mux.HandleFunc("/stream", func(w http.ResponseWriter, _ *http.Request) {
		w.(http.Flusher).Flush() // (its headers, which the caller waits for)
		for s := range next {
			fmt.Fprint(w, s)
			w.(http.Flusher).Flush()
		}
	})
	mux.HandleFunc("/sum", func(w http.ResponseWriter, r *http.Request) {
		h := sha256.New()
		_, _ = io.Copy(h, r.Body)
		fmt.Fprint(w, hex.EncodeToString(h.Sum(nil)))
	})
	linked(t, c, mux)
	polled := make(chan string, 1)
	go func() { s, err := get(c, "/poll", nil); polled <- fmt.Sprint(s, err) }()
	resp, err := (&http.Client{Transport: c}).Get("http://link/stream")
	if err == nil {
		defer resp.Body.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"one", "two"} {
		next <- s
		b := make([]byte, 3)
		if _, err := io.ReadFull(resp.Body, b); err != nil || string(b) != s {
			t.Fatalf("the stream gave %q (%v), want %q as it was written", b, err, s)
		}
	}
	close(next)
	var wg sync.WaitGroup
	for i := range 200 {
		wg.Go(func() {
			data := bytes.Repeat([]byte{byte(i)}, 200_000+i)
			sum := sha256.Sum256(data)
			if got, err := get(c, "/sum", bytes.NewReader(data)); err != nil || got != hex.EncodeToString(sum[:]) {
				t.Errorf("upload %d: %q, %v", i, got, err)
			}
		})
	}
	wg.Wait()
	close(letGo)
	if got := <-polled; got != "polled<nil>" {
		t.Errorf("the held poll: %s", got)
	}
}

// Calls past the limit wait for a place instead of failing.
func TestCallsPastTheLimitWait(t *testing.T) {
	c, arrived, letGo := NewClient(), make(chan struct{}, maxCalls+1), make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/hello", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("/hold", func(http.ResponseWriter, *http.Request) { arrived <- struct{}{}; <-letGo })
	linked(t, c, mux)
	errs := make(chan error, maxCalls+1)
	for range maxCalls {
		go func() { _, err := get(c, "/hold", nil); errs <- err }()
	}
	for range maxCalls {
		<-arrived
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://link/hold", nil)
	if _, err := c.RoundTrip(req); !errors.Is(err, context.Canceled) {
		t.Errorf("a call that gave up waiting: %v", err)
	}
	go func() { _, err := get(c, "/hold", nil); errs <- err }()
	close(letGo)
	for range maxCalls + 1 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
}

// A link that ends fails its calls at once, and the next one attached takes over.
func TestLinkEndsAndComesBack(t *testing.T) {
	c, arrived := NewClient(), make(chan struct{}, 2)
	hold := func(name string) http.Handler {
		mux := http.NewServeMux()
		mux.HandleFunc("/hello", func(http.ResponseWriter, *http.Request) {})
		mux.HandleFunc("/hold", func(_ http.ResponseWriter, r *http.Request) { arrived <- struct{}{}; <-r.Context().Done() })
		mux.HandleFunc("/who", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, name) })
		return mux
	}
	if _, err := get(c, "/who", nil); !errors.Is(err, ErrDown) {
		t.Fatalf("with no link: %v", err)
	}
	far, _ := linked(t, c, hold("first"))
	failed := make(chan error, 1)
	go func() { _, err := get(c, "/hold", nil); failed <- err }()
	<-arrived
	far.Close()
	if err := <-failed; err == nil {
		t.Error("a call outlived its link")
	}
	linked(t, c, hold("second"))
	if got, err := get(c, "/who", nil); err != nil || got != "second" {
		t.Errorf("after it came back: %q, %v", got, err)
	}
	// (one attached while another is there replaces it)
	go func() { _, err := get(c, "/hold", nil); failed <- err }()
	<-arrived
	linked(t, c, hold("third"))
	if err := <-failed; err == nil {
		t.Error("the replaced link kept its call")
	}
	if got, err := get(c, "/who", nil); err != nil || got != "third" {
		t.Errorf("after it was replaced: %q, %v", got, err)
	}
}

func TestServeEndsWithItsStream(t *testing.T) {
	c := NewClient()
	far, served := linked(t, c, http.NewServeMux())
	far.Close()
	if err := <-served; err != nil {
		t.Errorf("a stream that ended: %v", err)
	}
}
