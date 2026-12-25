package core

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A GitHub App's settings page (where its logo is uploaded) is under the organization for an
// organization's app, and under the user's settings otherwise: a user's app, an app stored
// before its owner's type was kept, or one whose owner GitHub names otherwise.
func TestGitHubAppSettings(t *testing.T) {
	for _, c := range []struct {
		account string
		sec     githubSecret
		want    string
	}{
		{"octo", githubSecret{Slug: "sb-box-ab12", Owner: "User"}, "https://github.com/settings/apps/sb-box-ab12"},
		{"acme", githubSecret{Slug: "sb-box-cd34", Owner: "Organization"}, "https://github.com/organizations/acme/settings/apps/sb-box-cd34"},
		{"old", githubSecret{Slug: "sb-old"}, "https://github.com/settings/apps/sb-old"},
		{"ent", githubSecret{Slug: "sb-ent", Owner: "Enterprise"}, "https://github.com/settings/apps/sb-ent"},
		{"", githubSecret{Slug: "sb-x", Owner: "Organization"}, "https://github.com/settings/apps/sb-x"}, // (no login to put in the path)
		{"a/b", githubSecret{Slug: "s?x", Owner: "Organization"}, "https://github.com/organizations/a%2Fb/settings/apps/s%3Fx"},
	} {
		if got := githubAppSettings(c.account, c.sec); got != c.want {
			t.Errorf("%q %+v: %q, want %q", c.account, c.sec, got, c.want)
		}
	}
}

// GitHubApps lists the GitHub App connections only (no tokens, no GitLab), with their settings
// page, and keeps to one connection when asked; the issues hint and the view's settings link
// use the same page.
func TestGitHubApps(t *testing.T) {
	e := newTestEngine(t)
	put := func(c *store.Connection) *store.Connection {
		t.Helper()
		if err := e.st.PutConnection(c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	sec := func(s githubSecret) json.RawMessage { b, _ := json.Marshal(s); return b }
	legacy := put(&store.Connection{Kind: "github", BaseURL: "https://github.com", Account: "octo", Secret: json.RawMessage(`{"app_id":1,"slug":"sb-old","pem":"x"}`)})
	org := put(&store.Connection{Kind: "github", Name: "Acme", BaseURL: "https://github.com", Account: "acme", Secret: sec(githubSecret{Auth: "app", AppID: 2, Slug: "sb-acme", PEM: "x", Owner: "Organization"})})
	put(&store.Connection{Kind: "github", Name: "Token", BaseURL: "https://github.com", Account: "octo", Secret: sec(githubSecret{Auth: "pat", Token: "t"})})
	put(&store.Connection{Kind: "gitlab", Name: "Lab", BaseURL: "https://gitlab.com", Account: "octo", Secret: json.RawMessage(`{"token":"t"}`)})

	apps, err := e.GitHubApps("")
	if err != nil {
		t.Fatal(err)
	}
	if len(apps) != 2 {
		t.Fatalf("apps: %+v", apps)
	}
	byID := map[string]GitHubAppPage{}
	for _, a := range apps {
		byID[a.ID] = a
	}
	if a := byID[legacy.ID]; a.Name != "GitHub" || a.Settings != "https://github.com/settings/apps/sb-old" {
		t.Errorf("legacy app: %+v", a)
	}
	if a := byID[org.ID]; a.Name != "Acme" || a.Settings != "https://github.com/organizations/acme/settings/apps/sb-acme" {
		t.Errorf("organization's app: %+v", a)
	}
	if one, err := e.GitHubApps(org.ID); err != nil || len(one) != 1 || one[0].ID != org.ID {
		t.Errorf("one connection: %+v %v", one, err)
	}
	if none, err := e.GitHubApps("cn_nope"); err != nil || len(none) != 0 {
		t.Errorf("unknown connection: %+v %v", none, err)
	}
	if h := githubIssuesHint(org); !strings.Contains(h, "https://github.com/organizations/acme/settings/apps/sb-acme/permissions") {
		t.Errorf("issues hint: %s", h)
	}
	if h := githubWorkflowsHint(org); !strings.Contains(h, "https://github.com/organizations/acme/settings/apps/sb-acme/permissions") {
		t.Errorf("workflows hint: %s", h)
	}
}
