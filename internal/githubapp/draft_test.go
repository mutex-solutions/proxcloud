package githubapp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/githubapp/githubapptest"
)

var draftRepo = Repository{ID: githubapptest.Repository, FullName: githubapptest.FullName}

func draftFixture(t *testing.T, c *Client, siblings ...string) (*githubapptest.Server, Draft) {
	t.Helper()
	files := map[string]githubapptest.File{
		"src/task": {Mode: "100644", Content: "before\n"},
		"src/old":  {Mode: "100755", Content: "delete\n"},
		"keep":     {Mode: "100644", Content: "untouched"},
		"link":     {Mode: "120000", Content: "keep"},
	}
	for _, path := range siblings {
		files[path] = files["keep"]
	}
	g := githubapptest.New(t, files)
	c.app.Purpose, c.http.Transport = Agents, g
	d := Draft{
		Branch: "proxcloud/task", BaseBranch: "main", BaseSHA: g.Base,
		Title: "Update task", Body: "Reviewed", Message: "Update task",
		AuthorName: "Project", AuthorEmail: "project@example.org", At: time.Unix(1700000005, 1234),
		Files: []DraftFile{
			{Path: "src/task", OldMode: "100644", OldID: blobID([]byte("before\n")), NewMode: "100755", NewID: blobID([]byte("before\nafter\n")),
				Apply: func(old []byte) ([]byte, error) { return append(old, "after\n"...), nil }},
			{Path: "src/old", OldMode: "100755", OldID: blobID([]byte("delete\n"))},
			{Path: "src/new/file", NewMode: "100644", NewID: blobID([]byte("added")), Apply: func(old []byte) ([]byte, error) {
				if old != nil {
					t.Fatal("addition got old data")
				}
				return []byte("added"), nil
			}},
		},
	}
	return g, d
}

func publish(t *testing.T, c *Client, d Draft) (DraftResult, error) {
	t.Helper()
	return c.OpenDraft(t.Context(), githubapptest.Installation, draftRepo, githubapptest.Linker, d)
}

func TestOpenDraft(t *testing.T) {
	c, _, _ := fixture(t)
	g, d := draftFixture(t, c)
	g.Refs["main"] = strings.Repeat("e", 40)
	got, err := publish(t, c, d)
	if err != nil || !got.BaseMoved || got.Commit != g.Refs[d.Branch] || got.Branch != d.Branch || got.Number != 1 || got.URL != "https://github.com/org/example/pull/1" {
		t.Fatal(got, err)
	}
	if g.Pulls[0]["body"] != d.Body || g.Pulls[0]["title"] != d.Title {
		t.Fatal("draft text changed")
	}
	if strings.Count(strings.Join(g.Calls, "\n"), "GET /repos/org/example/git/trees/") != 2 {
		t.Fatal("expected only root and src tree reads", g.Calls)
	}
	out, err := exec.Command("git", "-C", g.Dir, "ls-tree", "-r", got.Commit).Output()
	want := fmt.Sprintf("100644 blob %s\tkeep\n120000 blob %s\tlink\n100644 blob %s\tsrc/new/file\n100755 blob %s\tsrc/task\n",
		blobID([]byte("untouched")), blobID([]byte("keep")), d.Files[2].NewID, d.Files[0].NewID)
	if err != nil || string(out) != want {
		t.Fatalf("tree: %s (%v), want %s", out, err, want)
	}
	out, err = exec.Command("git", "-C", g.Dir, "cat-file", "commit", got.Commit).Output()
	if err != nil || !strings.HasSuffix(string(out), "parent "+g.Base+"\nauthor Project <project@example.org> 1700000005 +0000\ncommitter Project <project@example.org> 1700000005 +0000\n\nUpdate task\n") {
		t.Fatalf("commit: %s (%v)", out, err)
	}
	g.Pulls[0]["state"] = "closed"
	again, err := publish(t, c, d)
	if err != nil || again != got || len(g.Commits) != 1 || len(g.Refs) != 2 || len(g.Pulls) != 1 {
		t.Fatal("retry with closed pull", again, err)
	}
	for _, call := range g.Calls {
		if !strings.HasPrefix(call, "GET ") && !strings.HasPrefix(call, "POST ") || strings.Contains(call, "/merge") {
			t.Fatal("unexpected mutation", call)
		}
	}
}

func TestOpenDraftCaseSiblings(t *testing.T) {
	c, _, _ := fixture(t)
	for _, sibling := range []string{"src/TASK", "src/OLD", "SRC/other"} {
		t.Run(sibling, func(t *testing.T) {
			g, d := draftFixture(t, c, sibling)
			got, err := publish(t, c, d)
			if err != nil {
				t.Fatal(err)
			}
			out, err := exec.Command("git", "-C", g.Dir, "diff", "--name-only", g.Base, got.Commit).Output()
			if err != nil || string(out) != "src/new/file\nsrc/old\nsrc/task\n" {
				t.Fatalf("changed paths: %s (%v)", out, err)
			}
		})
	}
}

func TestOpenDraftLostAnswers(t *testing.T) {
	c, _, _ := fixture(t)
	g, d := draftFixture(t, c)
	want, err := publish(t, c, d)
	if err != nil || want.BaseMoved {
		t.Fatal(want, err)
	}
	for i, call := range g.Calls {
		t.Run(fmt.Sprintf("%02d %s", i+1, call), func(t *testing.T) {
			g, d := draftFixture(t, c)
			g.Cut = i + 1
			if _, err := publish(t, c, d); !errors.Is(err, ErrUnavailable) {
				t.Fatal("lost answer", err)
			}
			got, err := publish(t, c, d)
			if err != nil || got != want || len(g.Commits) != 1 || len(g.Refs) != 2 || len(g.Pulls) != 1 {
				t.Fatal("retry", got, err)
			}
		})
	}
}

func TestDraftChecksBeforeWriteAccess(t *testing.T) {
	c, _, _ := fixture(t)
	g, d := draftFixture(t, c)
	edit, add := d.Files[0], d.Files[2]
	for _, test := range []struct {
		name   string
		file   DraftFile
		change func(*DraftFile)
	}{
		{"missing old path", edit, func(f *DraftFile) { f.Path = "absent" }},
		{"other file's old id", edit, func(f *DraftFile) { f.OldID = blobID([]byte("untouched")) }},
		{"wrong old mode", edit, func(f *DraftFile) { f.OldMode = "100755" }},
		{"link", edit, func(f *DraftFile) { f.Path, f.OldID = "link", blobID([]byte("keep")) }},
		{"file as parent", add, func(f *DraftFile) { f.Path = "src/task/file" }},
		{"link as parent", add, func(f *DraftFile) { f.Path = "link/file" }},
		{"wrong case edit", edit, func(f *DraftFile) { f.Path = "src/TaSk" }},
		{"existing path", add, func(f *DraftFile) { f.Path = "src/task" }},
		{"directory as file", add, func(f *DraftFile) { f.Path = "src" }},
		{"another case", add, func(f *DraftFile) { f.Path = "src/TaSk" }},
		{"parent case", add, func(f *DraftFile) { f.Path = "SRC/file" }},
		{"wrong new id", edit, func(f *DraftFile) { f.NewID = f.OldID }},
		{"apply error", edit, func(f *DraftFile) { f.Apply = func([]byte) ([]byte, error) { return nil, errors.New("private bytes") } }},
		{"forged deletion", d.Files[1], func(f *DraftFile) { f.OldID = edit.OldID }},
		{"partial deletion", d.Files[1], func(f *DraftFile) { f.Apply = edit.Apply }},
		{"mode change with other contents", edit, func(f *DraftFile) { f.OldID, f.NewID = "", "" }},
		{"new link", add, func(f *DraftFile) { f.NewMode = "120000" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := test.file
			test.change(&f)
			d.Files = []DraftFile{f}
			if _, err := publish(t, c, d); err != ErrBaseDiffers {
				t.Fatal(err)
			}
		})
	}
	if g.Writes != 0 || len(g.Refs) != 1 {
		t.Fatal("requested write access for invalid change")
	}
}

func TestDraftReadRefusals(t *testing.T) {
	c, _, _ := fixture(t)
	g, d := draftFixture(t, c)
	for _, tc := range []struct {
		path, body string
		status     int
		want       error
	}{
		{"/user/55", `{"id":56,"login":"member"}`, 200, ErrNoPush},
		{"/collaborators/member/permission", `{"permission":"read"}`, 200, ErrNoPush},
		{"/collaborators/member/permission", `{"permission":"write","user":{"id":56}}`, 200, ErrNoPush},
		{"/collaborators/member/permission", "", 404, ErrNoPush},
		{"/git/ref/heads/main", "", 404, ErrBranchGone},
		{"/git/ref/heads/main", "", 409, errNoCommit},
		{"/git/ref/heads/main", `{"ref":"refs/tags/main","object":{"type":"commit"}}`, 200, errNoCommit},
		{"/git/ref/heads/main", `{"ref":"refs/heads/main","object":{"type":"tag"}}`, 200, errNoCommit},
		{"/git/ref/heads/main", `{"ref":"refs/heads/main-other","object":{"type":"commit"}}`, 200, errNoCommit},
		{"/git/trees/", `{"sha":"%s","truncated":true,"tree":[]}`, 200, ErrIncomplete},
		{"/git/trees/", `{"sha":"%s"}`, 200, ErrResponse},
		{"/git/blobs/", "other bytes", 200, ErrBaseDiffers},
		{"/git/blobs/", strings.Repeat("x", maxResponse+1), 200, ErrIncomplete},
	} {
		g.Before = func(w http.ResponseWriter, r *http.Request) bool {
			if !strings.Contains(r.URL.Path, tc.path) {
				return false
			}
			w.WriteHeader(tc.status)
			io.WriteString(w, strings.ReplaceAll(tc.body, "%s", strings.TrimPrefix(r.URL.Path, "/repos/org/example/git/trees/")))
			return true
		}
		if _, err := publish(t, c, d); err != tc.want || g.Writes != 0 {
			t.Fatalf("%s: %v, want %v, %d write grants", tc.path, err, tc.want, g.Writes)
		}
	}
	g.Before = nil
	d.BaseBranch = d.BaseSHA
	if _, err := publish(t, c, d); err != ErrBranchGone || g.Writes != 0 {
		t.Fatal("commit used as branch", err)
	}
}

func TestDraftBlobBudget(t *testing.T) {
	c, _, _ := fixture(t)
	g, d := draftFixture(t, c)
	d.Files = nil
	// Sixteen distinct 4 MiB blobs fit. Another copy is free, one more byte is not.
	for i := range 17 {
		data := []byte(strings.Repeat(string(rune('a'+i%16)), maxResponse))
		d.Files = append(d.Files, DraftFile{Path: fmt.Sprint(i), NewMode: "100644", NewID: blobID(data),
			Apply: func([]byte) ([]byte, error) { return data, nil }})
	}
	a, err := c.Open(t.Context(), githubapptest.Installation, draftRepo)
	if err != nil {
		t.Fatal(err)
	}
	if tree, err := a.checkTree(t.Context(), d); err != nil || len(tree.blobs) != 16 {
		t.Fatal("duplicate counted against the budget", err)
	}
	d.Files = append(d.Files, DraftFile{Path: "extra", NewMode: "100644", NewID: blobID([]byte("!")),
		Apply: func([]byte) ([]byte, error) { return []byte("!"), nil }})
	if _, err := publish(t, c, d); err != ErrIncomplete || g.Writes != 0 {
		t.Fatal("over-budget change reached write access", err, g.Writes)
	}
}

func TestDraftDirectoryLimit(t *testing.T) {
	c, _, _ := fixture(t)
	g, d := draftFixture(t, c)
	d.Files = d.Files[2:]
	d.Files[0].Path = strings.Repeat("a/", 400) + "file"
	reads := 0
	g.Before = func(w http.ResponseWriter, r *http.Request) bool {
		id, tree := strings.CutPrefix(r.URL.Path, "/repos/org/example/git/trees/")
		if !tree {
			return false
		}
		reads++
		fmt.Fprintf(w, `{"sha":%q,"tree":[{"path":"a","mode":"040000","type":"tree","sha":"%040x"}]}`, id, reads)
		return true
	}
	if _, err := publish(t, c, d); err != ErrIncomplete || reads != 400 || g.Writes != 0 {
		t.Fatal(err, reads, g.Writes)
	}
}

func TestDraftTokenScope(t *testing.T) {
	c, _, _ := fixture(t)
	g, d := draftFixture(t, c)
	c.app.Purpose = Builds
	if _, err := publish(t, c, d); err != ErrConfig || len(g.Calls) != 0 {
		t.Fatal("builds App allowed", err)
	}
	c.app.Purpose = Agents
	for _, tc := range []struct {
		grant       int
		permissions string
		repo        int
		want        error
	}{
		{1, `"contents":"write"`, 77, ErrResponse},
		{2, `"contents":"write","pull_requests":"write","workflows":"write"`, 77, ErrResponse},
		{2, `"contents":"write","pull_requests":"read"`, 77, ErrResponse},
		{2, `"contents":"write","pull_requests":"write"`, 78, ErrRepository},
	} {
		count := 0
		g.Before = func(w http.ResponseWriter, r *http.Request) bool {
			if !strings.HasSuffix(r.URL.Path, "/access_tokens") {
				return false
			}
			count++
			if count != tc.grant {
				return false
			}
			w.WriteHeader(201)
			fmt.Fprintf(w, `{"token":"private-token","expires_at":"2023-11-14T22:30:00Z","permissions":{%s},"repositories":[{"id":%d,"full_name":"org/example"}]}`, tc.permissions, tc.repo)
			return true
		}
		if _, err := publish(t, c, d); err != tc.want || len(g.Commits) != 0 {
			t.Fatal(tc, err)
		}
	}
}

func TestWithGitRead(t *testing.T) {
	c, _, _ := fixture(t)
	draftFixture(t, c)
	a, err := c.Open(t.Context(), githubapptest.Installation, draftRepo)
	if err != nil {
		t.Fatal(err)
	}
	a.expires = c.now().Add(15 * time.Minute)
	fail := errors.New("fetch failed")
	if err := a.WithGitRead(t.Context(), func(ctx context.Context, token string) error {
		if ctx != t.Context() || token != "read-token" {
			t.Fatal("not the scoped read token or context")
		}
		return fail
	}); err != fail {
		t.Fatal(err)
	}
	if err := a.WithGitRead(t.Context(), func(_ context.Context, token string) error {
		return fmt.Errorf("fetch failed: %s", token)
	}); err == nil || strings.Contains(err.Error(), "read-token") {
		t.Fatal("callback error not sanitized")
	}
	a.expires = a.expires.Add(-time.Nanosecond)
	if err := a.WithGitRead(t.Context(), func(context.Context, string) error {
		t.Fatal("lent an expiring token")
		return nil
	}); err != ErrExpired {
		t.Fatal(err)
	}
}

func TestDraftWriteFailures(t *testing.T) {
	c, _, _ := fixture(t)
	g, d := draftFixture(t, c)
	for _, tc := range []struct {
		code int
		wait string
		want error
	}{
		{403, "", ErrNotAllowed}, {404, "", ErrNotAllowed}, {403, "23", nil}, {201, "", ErrResponse},
	} {
		g.Before = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method != "POST" || !strings.HasSuffix(r.URL.Path, "/git/blobs") {
				return false
			}
			w.Header().Set("Retry-After", tc.wait)
			w.WriteHeader(tc.code)
			io.WriteString(w, `{"sha":"wrong","message":"write-token private bytes https://example.org"}`)
			return true
		}
		_, err := publish(t, c, d)
		var status *StatusError
		if tc.wait != "" {
			if !errors.As(err, &status) || status.RetryAfter != 23*time.Second || err.Error() != "GitHub HTTP 403" {
				t.Fatal(err)
			}
		} else if err != tc.want {
			t.Fatal(tc, err)
		}
	}
	g.Before = nil
	g.Refs[d.Branch] = g.Base
	if _, err := publish(t, c, d); err != ErrBranchTaken || g.Refs[d.Branch] != g.Base || len(g.Pulls) != 0 {
		t.Fatal("foreign branch not preserved", err)
	}
	// The new ref is refused. Only a 404 proves that no earlier try made the branch.
	for _, tc := range []struct {
		code int
		body string
		want error
	}{
		{404, "", ErrNoBranchMade}, {409, "", ErrResponse}, {200, `{}`, ErrResponse},
		{200, `{"ref":"refs/heads/proxcloud/task","object":{"type":"tag"}}`, ErrResponse},
		{200, `{"ref":"refs/heads/proxcloud/task","object":{"type":"commit"}}`, ErrResponse},
	} {
		g.Before = func(w http.ResponseWriter, r *http.Request) bool {
			if !strings.HasSuffix(r.URL.Path, "/git/ref/heads/"+d.Branch) {
				return false
			}
			w.WriteHeader(tc.code)
			io.WriteString(w, tc.body)
			return true
		}
		if _, err := publish(t, c, d); err != tc.want {
			t.Fatal(tc, err)
		}
	}
}

func TestDraftPullRefusal(t *testing.T) {
	c, _, _ := fixture(t)
	g, d := draftFixture(t, c)
	message := "Validation Failed"
	g.Before = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != "POST" || !strings.HasSuffix(r.URL.Path, "/pulls") {
			return false
		}
		w.WriteHeader(422)
		fmt.Fprintf(w, `{"message":%q}`, message)
		return true
	}
	if _, err := publish(t, c, d); !isStatus(err, 422) {
		t.Fatal("ordinary validation failure hidden", err)
	}
	message = "Draft pull requests are not supported in this repository."
	got, err := publish(t, c, d)
	if err != nil || got.URL != "https://github.com/org/example/compare/main...proxcloud/task" || got.Number != 0 || got.Branch != d.Branch || g.Refs[d.Branch] != got.Commit || len(g.Pulls) != 0 {
		t.Fatal(got, err)
	}
	g.Before = nil
	want, err := publish(t, c, d)
	if err != nil || want.Number != 1 {
		t.Fatal(want, err)
	}
	// The list first lags the write; the POST conflicts, then the list catches up.
	lag := true
	g.Before = func(w http.ResponseWriter, r *http.Request) bool {
		if lag && r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/pulls") {
			lag = false
			io.WriteString(w, "[]")
			return true
		}
		return false
	}
	if got, err := publish(t, c, d); err != nil || got != want || len(g.Pulls) != 1 {
		t.Fatal(got, err)
	}
	g.Pulls[0]["head"].(map[string]any)["sha"] = d.BaseSHA
	if _, err := publish(t, c, d); err != ErrBranchTaken {
		t.Fatal("wrong pull selected", err)
	}
}
