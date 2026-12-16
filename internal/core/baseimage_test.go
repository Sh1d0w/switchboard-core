package core

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The base image's downloads and the chats' own fetches go through Node's fetch (undici),
// which ignores HTTP(S)_PROXY unless NODE_USE_ENV_PROXY is set: behind the egress proxy, every
// such download dies with EAI_AGAIN (the sandbox's build container has no DNS of its own). Every
// node fetch in the Dockerfile carries the knob inline, and the image sets it for run time; the
// runner's own channel is a unix socket, which the knob leaves alone.
func TestBaseImageFetchesHonourTheProxy(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "images", "base", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	df := string(b)
	fetch := regexp.MustCompile(`node -e 'fetch\(`)
	hits := fetch.FindAllStringIndex(df, -1)
	if len(hits) == 0 {
		t.Fatal("the base Dockerfile has no node fetch: this test is stale")
	}
	for _, h := range hits {
		line := 1 + strings.Count(df[:h[0]], "\n")
		if !strings.HasSuffix(df[:h[0]], "NODE_USE_ENV_PROXY=1 ") {
			t.Errorf("images/base/Dockerfile:%d: a node fetch without NODE_USE_ENV_PROXY=1 before it", line)
		}
	}
	// the final image sets it too, or a chat's fetches fail the same way
	var inEnv, found bool
	for _, l := range strings.Split(df, "\n") {
		if strings.HasPrefix(l, "ENV ") {
			inEnv = true
		}
		if inEnv && strings.Contains(l, "NODE_USE_ENV_PROXY=1") {
			found = true
		}
		if inEnv && !strings.HasSuffix(l, "\\") {
			inEnv = false
		}
	}
	if !found {
		t.Error("the base image's ENV block sets no NODE_USE_ENV_PROXY=1: a chat's fetches would fail EAI_AGAIN")
	}
}
