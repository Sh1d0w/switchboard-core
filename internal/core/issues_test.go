package core

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func repoFor(url string) store.Repo {
	return store.Repo{Name: "app", URL: url}
}

func TestIssueGitHub(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/me/app/issues/3":
			_, _ = w.Write([]byte(`{"number":3,"title":"Bug","state":"open","body":"text","html_url":"https://github.com/me/app/issues/3","labels":[{"name":"bug"}]}`))
		case r.Method == "POST" && r.URL.Path == "/repos/me/app/issues/3/comments":
			_, _ = w.Write([]byte(`{"html_url":"https://github.com/me/app/issues/3#issuecomment-1"}`))
		case r.Method == "PATCH" && r.URL.Path == "/repos/me/app/issues/3":
			_, _ = w.Write([]byte(`{}`))
		case r.Method == "PUT" && r.URL.Path == "/repos/me/app/issues/3/labels":
			_, _ = w.Write([]byte(`[]`))
		case r.Method == "GET" && r.URL.Path == "/repos/me/app/issues":
			_, _ = w.Write([]byte(`[{"number":3,"title":"Bug","state":"open","html_url":"https://github.com/me/app/issues/3","labels":[{"name":"bug"}]},{"number":4,"title":"PR","state":"open","html_url":"https://github.com/me/app/pull/4","labels":[],"pull_request":{"url":"x"}}]`))
		case r.Method == "POST" && r.URL.Path == "/repos/me/app/issues":
			_, _ = w.Write([]byte(`{"number":5,"title":"New","html_url":"https://github.com/me/app/issues/5"}`))
		case r.Method == "GET" && r.URL.Path == "/repos/me/app/pulls/7":
			_, _ = w.Write([]byte(`{"number":7,"title":"PR","state":"open","merged":false,"html_url":"https://github.com/me/app/pull/7","head":{"ref":"sb/t1","sha":"abc"},"base":{"ref":"main"}}`))
		case r.Method == "PUT" && r.URL.Path == "/repos/me/app/pulls/7/merge":
			_, _ = w.Write([]byte(`{"message":"Merged","merged":true}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	old := githubAPI
	githubAPI = srv.URL
	defer func() { githubAPI = old }()
	e := newTestEngine(t)
	proj := &store.Project{Name: "demo"}
	if err := e.st.CreateProject(proj); err != nil {
		t.Fatal(err)
	}
	th := &store.Thread{ProjectID: proj.ID, Kind: "sub"}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	r := repoFor("https://github.com/me/app")
	ctx := context.Background()
	out, err := e.issueGitHub(ctx, th, nil, r, "tok", "read_issue", map[string]any{"number": 3}, func(k string) string { return "" }, func(k string) int {
		if k == "number" {
			return 3
		}
		return 0
	})
	if err != nil || !strings.Contains(out, "Bug") {
		t.Fatalf("read_issue: %v %q", err, out)
	}
	out, err = e.issueGitHub(ctx, th, nil, r, "tok", "comment_issue", map[string]any{"number": 3, "body": "hi"}, func(k string) string {
		if k == "body" {
			return "hi"
		}
		return ""
	}, func(k string) int {
		if k == "number" {
			return 3
		}
		return 0
	})
	if err != nil || !strings.Contains(out, "Commented") {
		t.Fatalf("comment_issue: %v %q", err, out)
	}
	out, err = e.issueGitHub(ctx, th, nil, r, "tok", "list_issues", map[string]any{"state": "open", "limit": 10}, func(k string) string {
		if k == "state" {
			return "open"
		}
		return ""
	}, func(k string) int {
		if k == "limit" {
			return 10
		}
		return 0
	})
	if err != nil || strings.Contains(out, "PR") || !strings.Contains(out, "#3") {
		t.Fatalf("list_issues: %v %q", err, out)
	}
	out, err = e.issueGitHub(ctx, th, nil, r, "tok", "create_issue", map[string]any{"title": "New", "labels": "bug"}, func(k string) string {
		if k == "title" {
			return "New"
		}
		if k == "labels" {
			return "bug"
		}
		return ""
	}, func(k string) int { return 0 })
	if err != nil || !strings.Contains(out, "#5") {
		t.Fatalf("create_issue: %v %q", err, out)
	}
	out, err = e.issueGitHub(ctx, th, nil, r, "tok", "merge_pull_request", map[string]any{"number": 7, "sha": "abc"}, func(k string) string {
		if k == "sha" {
			return "abc"
		}
		return ""
	}, func(k string) int {
		if k == "number" {
			return 7
		}
		return 0
	})
	if err != nil || !strings.Contains(out, "Merged") {
		t.Fatalf("merge_pull_request: %v %q", err, out)
	}
	if _, err := e.issueGitHub(ctx, th, nil, r, "tok", "merge_pull_request", map[string]any{"number": 7, "sha": "deadbeef"}, func(k string) string {
		if k == "sha" {
			return "deadbeef"
		}
		return ""
	}, func(k string) int {
		if k == "number" {
			return 7
		}
		return 0
	}); err == nil || !strings.Contains(err.Error(), "expected head") {
		t.Fatalf("sha mismatch should refuse: %v", err)
	}
}

func TestIssueGitLab(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/issues/2"):
			_, _ = w.Write([]byte(`{"iid":2,"title":"Bug","state":"opened","description":"text","web_url":"https://gl.example/g/app/-/issues/2","labels":[{"name":"bug"}]}`))
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/issues/2/notes"):
			_, _ = w.Write([]byte(`{"id":42}`))
		case r.Method == "PUT" && strings.HasSuffix(r.URL.Path, "/issues/2"):
			_, _ = w.Write([]byte(`{}`))
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/merge_requests/5/notes"):
			_, _ = w.Write([]byte(`{"id":42}`))
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/merge_requests/5"):
			_, _ = w.Write([]byte(`{"iid":5,"title":"MR","state":"opened","web_url":"https://gl.example/g/app/-/merge_requests/5","source_branch":"sb/t1","target_branch":"main","sha":"abc"}`))
		case r.Method == "PUT" && strings.HasSuffix(r.URL.Path, "/merge_requests/5/merge"):
			_, _ = w.Write([]byte(`{"id":1}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	e := newTestEngine(t)
	proj := &store.Project{Name: "demo"}
	if err := e.st.CreateProject(proj); err != nil {
		t.Fatal(err)
	}
	th := &store.Thread{ProjectID: proj.ID, Kind: "sub"}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	r := repoFor(srv.URL + "/g/app.git")
	ctx := context.Background()
	out, err := e.issueGitLab(ctx, th, nil, r, srv.URL, "tok", "read_issue", map[string]any{"number": 2}, func(k string) string { return "" }, func(k string) int {
		if k == "number" {
			return 2
		}
		return 0
	})
	if err != nil || !strings.Contains(out, "Bug") {
		t.Fatalf("read_issue: %v %q", err, out)
	}
	out, err = e.issueGitLab(ctx, th, nil, r, srv.URL, "tok", "comment_pull_request", map[string]any{"number": 5, "body": "hi"}, func(k string) string {
		if k == "body" {
			return "hi"
		}
		return ""
	}, func(k string) int {
		if k == "number" {
			return 5
		}
		return 0
	})
	if err != nil || !strings.Contains(out, "Commented") {
		t.Fatalf("comment_pull_request: %v %q", err, out)
	}
	out, err = e.issueGitLab(ctx, th, nil, r, srv.URL, "tok", "merge_pull_request", map[string]any{"number": 5, "sha": "abc"}, func(k string) string {
		if k == "sha" {
			return "abc"
		}
		return ""
	}, func(k string) int {
		if k == "number" {
			return 5
		}
		return 0
	})
	if err != nil || !strings.Contains(out, "Merged") {
		t.Fatalf("merge_pull_request: %v %q", err, out)
	}
}
