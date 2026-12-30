package githubapp

import (
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestProjectLinkScope(t *testing.T) {
	now := time.Unix(1, 0)
	c := &Client{app: Config{Purpose: Builds, AppID: 42, ClientID: "test-client", ClientSecret: "fixture", Slug: "test-build"}, now: func() time.Time { return now }}
	scope := LinkScope{"project", "person@example.invalid", "generation"}
	redirect := "https://console.example.invalid/github/callback"
	for _, installed := range []bool{false, true} {
		token, location, err := c.BeginLink(scope, redirect, installed)
		if err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(location)
		if err != nil || u.Host != "github.com" || u.Query().Get("state") != token || (u.Path == "/login/oauth/authorize") != installed || StateProject(token) != scope.Project || c.VerifyState(scope, token) != nil {
			t.Fatal("bad state or URL")
		}
		for _, bad := range []LinkScope{{"other", scope.Subject, scope.Generation}, {scope.Project, "other", scope.Generation}, {scope.Project, scope.Subject, "rotated"}} {
			if c.VerifyState(bad, token) == nil {
				t.Fatal("accepted a different scope")
			}
		}
		other := *c
		other.app.Purpose = Agents
		if other.VerifyState(scope, token) == nil || c.VerifyState(scope, token+"x") == nil {
			t.Fatal("accepted modified state")
		}
		now = now.Add(30 * time.Minute)
		if c.VerifyState(scope, token) == nil {
			t.Fatal("expired state")
		}
	}
	if _, _, e := c.BeginLink(scope, "http://example.invalid/github/callback", true); e == nil {
		t.Fatal("insecure callback")
	}
	if p := StateProject(strings.Repeat("a", 2049)); p != "" {
		t.Fatal(p)
	}
}
func TestProjectLinkSelection(t *testing.T) {
	s := Selection{UserID: 1, Installations: []Installation{{ID: 2, Account: "alice", Repositories: []Repository{{ID: 3, FullName: "alice/a"}, {ID: 4, FullName: "alice/b"}}}}}
	got, err := s.Pick([]int64{4})
	if err != nil || len(got.Installations) != 1 || len(got.Installations[0].Repositories) != 1 || got.Installations[0].Repositories[0].FullName != "alice/b" {
		t.Fatal(got, err)
	}
	for _, bad := range [][]int64{nil, {4, 4}, {9}, {0}} {
		if _, err := s.Pick(bad); err == nil {
			t.Fatal(bad)
		}
	}
	if got, err := s.Pick([]int64{}); err != nil || len(got.Installations) != 0 {
		t.Fatal(got, err)
	}
}
