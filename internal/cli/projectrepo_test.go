package cli

import (
	"reflect"
	"testing"
)

func TestRepoArg(t *testing.T) {
	for in, want := range map[string]map[string]string{
		"api=https://github.com/me/api.git":         {"name": "api", "url": "https://github.com/me/api.git"},
		"https://github.com/me/api.git":             {"name": "api", "url": "https://github.com/me/api.git"},
		"api=https://github.com/me/api.git#develop": {"name": "api", "url": "https://github.com/me/api.git", "branch": "develop"},
		"https://github.com/me/web.git#release/2":   {"name": "web", "url": "https://github.com/me/web.git", "branch": "release/2"},
		"api=https://github.com/me/api.git#":        {"name": "api", "url": "https://github.com/me/api.git", "branch": ""},
		"https://host/x?a=b":                        {"name": "x?a=b", "url": "https://host/x?a=b"},
	} {
		if got := repoArg(in); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v, want %v", in, got, want)
		}
	}
}

// project set --repo keeps a repository's connection, and its branch unless #branch is given.
func TestKeepRepos(t *testing.T) {
	current := []any{
		map[string]any{"name": "api", "url": "https://github.com/me/api.git", "conn": "c1", "branch": "develop"},
		map[string]any{"name": "web", "url": "https://github.com/me/web.git", "conn": "c1", "branch": "next"},
	}
	list := []map[string]string{
		repoArg("api=https://github.com/me/api.git"),
		repoArg("web=https://github.com/me/web.git#"),
		repoArg("new=https://github.com/me/new.git"),
		repoArg("moved=https://github.com/me/api.git"),
	}
	keepRepos(list, current)
	want := []map[string]string{
		{"name": "api", "url": "https://github.com/me/api.git", "conn": "c1", "branch": "develop"},
		{"name": "web", "url": "https://github.com/me/web.git", "conn": "c1", "branch": ""},
		{"name": "new", "url": "https://github.com/me/new.git"},
		{"name": "moved", "url": "https://github.com/me/api.git"},
	}
	if !reflect.DeepEqual(list, want) {
		t.Errorf("%v\nwant %v", list, want)
	}
}
