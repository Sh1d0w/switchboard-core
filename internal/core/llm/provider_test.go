package llm

import (
	"context"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

// Each kind's key goes in its own header; OpenRouter's requests also name the app, with or
// without a key; no key, no auth header.
func TestSetHeaders(t *testing.T) {
	for _, c := range []struct {
		kind, key string
		want      http.Header
	}{
		{KindCompatible, "k", http.Header{"Authorization": {"Bearer k"}}},
		{KindOpenAI, "k", http.Header{"Authorization": {"Bearer k"}}},
		{KindAnthropic, "k", http.Header{"X-Api-Key": {"k"}}},
		{KindGoogle, "k", http.Header{"X-Goog-Api-Key": {"k"}}},
		{KindOpenRouter, "k", http.Header{"Authorization": {"Bearer k"}, "X-Openrouter-Title": {"Switchboard"}, "X-Title": {"Switchboard"}}},
		{KindOpenRouter, "", http.Header{"X-Openrouter-Title": {"Switchboard"}, "X-Title": {"Switchboard"}}},
		{"something-else", "k", http.Header{"Authorization": {"Bearer k"}}},
		{KindCompatible, "", http.Header{}},
	} {
		h := http.Header{}
		SetHeaders(h, c.kind, c.key)
		if !reflect.DeepEqual(h, c.want) {
			t.Errorf("%s (key %q): %v, want %v", c.kind, c.key, h, c.want)
		}
	}
}

// A request carries the provider's extra headers, but never over the key or the content type.
func TestNewRequest(t *testing.T) {
	p := Provider{Kind: KindAnthropic, BaseURL: "https://api.example/v1", APIKey: "real",
		Header: http.Header{"x-api-key": {"spoofed"}, "X-Extra": {"1"}, "Content-Type": {"text/plain"}}}
	req, err := NewRequest(context.Background(), p, "POST", "/messages", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	if req.URL.String() != "https://api.example/v1/messages" || req.Method != "POST" {
		t.Errorf("%s %s", req.Method, req.URL)
	}
	if got := req.Header.Values("X-Api-Key"); len(got) != 1 || got[0] != "real" {
		t.Errorf("key header %v", got)
	}
	if req.Header.Get("X-Extra") != "1" || req.Header.Get("Content-Type") != "application/json" {
		t.Errorf("headers %v", req.Header)
	}
}

// Input excludes the cache everywhere but Anthropic (which already counts so); a cost stays
// only from OpenRouter.
func TestNormalise(t *testing.T) {
	u := Usage{Input: 100, Cached: 30, CacheWrite: 10, Output: 5, Cost: 0.5}
	for kind, want := range map[string]Usage{
		KindAnthropic:  {Input: 100, Cached: 30, CacheWrite: 10, Output: 5},
		KindOpenRouter: {Input: 60, Cached: 30, CacheWrite: 10, Output: 5, Cost: 0.5},
		KindCompatible: {Input: 60, Cached: 30, CacheWrite: 10, Output: 5},
		KindGoogle:     {Input: 60, Cached: 30, CacheWrite: 10, Output: 5},
		"unknown":      {Input: 60, Cached: 30, CacheWrite: 10, Output: 5},
	} {
		if got := u.Normalise(kind); got != want {
			t.Errorf("%s: %+v, want %+v", kind, got, want)
		}
	}
	if got := (Usage{Input: 5, Cached: 30}).Normalise(KindOpenAI); got.Input != 0 {
		t.Errorf("input went negative: %+v", got)
	}
}
