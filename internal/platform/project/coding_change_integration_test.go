//go:build integration

package project

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/coding"
	"github.com/mutex-solutions/proxcloud/internal/githubapp"
	"github.com/mutex-solutions/proxcloud/internal/githubapp/githubapptest"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func newCodingDraftSite(t *testing.T) *codingSite {
	s := newCodingSite(t)
	s.on()
	db, links := s.h.cloud.DB(), s.h.codingLinks
	s.must(db.C("auditEvent").Ensure(s.ctx))
	sel := githubapp.Selection{UserID: githubapptest.Linker, Installations: []githubapp.Installation{{ID: githubapptest.Installation,
		Repositories: []githubapp.Repository{{ID: githubapptest.Repository, FullName: githubapptest.FullName, DefaultBranch: "main"}}}}}
	scope := githubapp.LinkScope{Project: "p", Subject: codingOwner.Sub, Generation: "g"}
	box, err := links.seal(sel, links.aad("grant", scope, ""))
	s.must(err)
	s.must(db.C(codingGrants).Upsert(s.ctx, "p", ghGrant{Generation: scope.Generation, LinkedBy: scope.Subject, Choices: box}))
	s.do(codingOwner, "GET", codingBase+"/options", "", 200) // initialize the person before a personal token is used
	before := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = before })
	return s
}

const codingDraftTitle = "Update the example"

func codingAddPatch(path, text string) string {
	return fmt.Sprintf("diff --git a/%[1]s b/%[1]s\nnew file mode 100644\nindex %040[2]d..%[3]s\n--- /dev/null\n+++ b/%[1]s\n@@ -0,0 +1 @@\n+%[4]s\n", path, 0, coding.BlobID([]byte(text+"\n")), text)
}

func (s *codingSite) draftTask(raw string) (*githubapptest.Server, *coding.Task, string, string) {
	s.Helper()
	return s.draftTaskWithFiles(raw, map[string]githubapptest.File{
		"edit": {Mode: "100644", Content: "before\n"}, "remove": {Mode: "100755", Content: "gone\n"},
		"mode": {Mode: "100644", Content: "unchanged\n"}, "keep": {Mode: "100644", Content: "keep\n"},
	})
}

func (s *codingSite) draftTaskWithFiles(raw string, files map[string]githubapptest.File) (*githubapptest.Server, *coding.Task, string, string) {
	s.Helper()
	g := githubapptest.New(s.T, files)
	http.DefaultTransport = g
	store := s.h.coding.store
	task := &coding.Task{ProjectID: "p", ServiceID: "svc", StartKey: pgdoc.NewID(), CreatedBy: codingOwner.Sub, Title: "PROMPT-MARKER", Agent: "opencode",
		Repository: githubapptest.FullName, RepositoryID: githubapptest.Repository, Branch: "main", Base: g.Base}
	s.must(store.Create(s.ctx, task, nil, []byte(task.Title)))
	s.must(store.PutText(s.ctx, "p", task.ID, 1, coding.TextAnswer, []byte("ANSWER-MARKER")))
	packed, err := coding.Pack([]byte(raw))
	s.must(err)
	patch, err := coding.ParsePatch([]byte(raw))
	s.must(err)
	task, err = store.Change(s.ctx, "p", task.ID, func(ctx context.Context, row *coding.Task) error {
		row.State = coding.Ready
		row.Change = &coding.ChangeInfo{Turn: 1, Digest: coding.Digest(row.RepositoryID, row.ID, 1, g.Base, []byte(raw)), Files: len(patch.Files())}
		return store.PutText(ctx, "p", row.ID, 1, coding.TextPatch, packed)
	})
	s.must(err)
	body, err := json.Marshal(CodingDraftRequest{task.Change.Digest, codingDraftTitle})
	s.must(err)
	return g, task, codingBase + "/tasks/" + task.ID, string(body)
}

func (s *codingSite) published(g *githubapptest.Server, task *coding.Task) string {
	s.Helper()
	row, err := s.h.coding.store.Task(s.ctx, "p", task.ID)
	s.must(err)
	branch := "proxcloud/" + task.ID
	if row.Publishing() || row.State != coding.Published || row.Pull == nil || row.Pull.Branch != branch || row.Pull.Commit != g.Refs[branch] ||
		len(g.Commits) != 1 || len(g.Refs) != 2 || len(g.Pulls) != 1 || row.Pull.Number != 1 || row.Pull.URL != "https://github.com/org/example/pull/1" {
		s.Fatal("expected exactly one commit, new branch and pull", row.Pull, g.Calls)
	}
	if n := s.count(`SELECT count(*) FROM "auditEvent" WHERE doc->>'action'='CODING_DRAFT_CREATE' AND doc->'resourceMetadata'->>'taskId'=$1`, task.ID); n != 1 {
		s.Fatalf("%d draft audit rows", n)
	}
	return row.Pull.Commit
}

func TestCodingChangeAndDraft(t *testing.T) {
	s := newCodingDraftSite(t)
	raw := fmt.Sprintf(`diff --git a/edit b/edit
index %s..%s 100644
--- a/edit
+++ b/edit
@@ -1 +1 @@
-before
+after
diff --git a/mode b/mode
old mode 100644
new mode 100755
diff --git a/remove b/remove
deleted file mode 100755
index %s..%040d
--- a/remove
+++ /dev/null
@@ -1 +0,0 @@
-gone
`, coding.BlobID([]byte("before\n")), coding.BlobID([]byte("after\n")), coding.BlobID([]byte("gone\n")), 0) + codingAddPatch("dir/add", "PATCH-MARKER\u202e")
	g, task, path, body := s.draftTask(raw)
	git := func(input string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Stdin = g.Dir, strings.NewReader(input)
		out, err := cmd.Output()
		s.must(err)
		return strings.TrimSpace(string(out))
	}
	git(raw, "apply", "--cached")
	wantTree := git("", "write-tree")
	g.Refs["main"] = strings.Repeat("a", 40)
	pat := httpx.RequestContext{PAT: true, Sub: codingOwner.Sub}
	for _, enc := range []string{"br, gzip", "gzip;q=0"} {
		r := httptest.NewRequest("GET", path+"/change", nil).WithContext(httpx.WithRC(s.ctx, &pat))
		r.Header.Set("Accept-Encoding", enc)
		w := httptest.NewRecorder()
		s.router.ServeHTTP(w, r)
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || (w.Header().Get("Content-Encoding") == "gzip") != (enc == "br, gzip") {
			t.Fatal(w.Code, w.Header())
		}
		var reader io.Reader = w.Body
		if enc == "br, gzip" {
			z, err := gzip.NewReader(reader)
			s.must(err)
			defer z.Close()
			reader = z
		}
		var got struct{ Data CodingChangeDetail }
		s.must(json.NewDecoder(reader).Decode(&got))
		v := got.Data
		if v.Patch != raw || v.Turn != 1 || v.Digest != task.Change.Digest || v.Base != g.Base || !v.CanPublish || v.Why != "" ||
			len(v.Files) != 4 || v.Files[0].Added != 1 || v.Files[0].Deleted != 1 || len(v.Warnings) != 1 || v.Warnings[0].Code != "hidden" {
			t.Fatal("review does not match the saved change")
		}
	}
	if len(g.Calls) != 0 {
		t.Fatal("review contacted GitHub")
	}
	// Two replicas. Pause the first after its intent is durable and close its browser.
	h := s.h
	replica := &Handler{coding: h.coding, codingLinks: h.codingLinks, svc: h.svc, users: h.users, cloud: h.cloud, policy: h.policy, audit: h.audit}
	router := chi.NewRouter()
	replica.codingRoutes(router)
	ctx, cancel := context.WithCancel(httpx.WithRC(s.ctx, &pat))
	defer cancel()
	arrived, resume := make(chan struct{}), make(chan struct{})
	g.Before = func(_ http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/git/refs") {
			close(arrived)
			select {
			case <-resume:
			case <-time.After(10 * time.Second):
				t.Error("draft did not resume")
			}
		}
		return false
	}
	codes := make(chan int, 2)
	go func() {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("POST", path+"/draft", strings.NewReader(body)).WithContext(ctx))
		codes <- w.Code
	}()
	select {
	case <-arrived:
	case code := <-codes:
		t.Fatalf("draft ended before GitHub: %d", code)
	case <-time.After(10 * time.Second):
		t.Fatal("did not reach GitHub")
	}
	cancel()
	if got := s.do(pat, "GET", path, "", 200); got["publishing"] != true {
		t.Fatal("missing publication intent")
	}
	s.do(pat, "POST", path+"/messages", `{"turn":1,"text":"more"}`, 409)
	s.do(pat, "DELETE", path, "", 409)
	if busy := s.do(pat, "POST", path+"/draft", body, 409); !strings.Contains(fmt.Sprint(busy), "in progress") {
		t.Fatal("a second publisher did not time out on the task lock")
	}
	go func() { code, _ := s.send(pat, "POST", path+"/draft", body); codes <- code }()
	close(resume)
	if a, b := <-codes, <-codes; a != 200 || b != 200 {
		t.Fatal(a, b)
	}
	got := s.do(pat, "POST", path+"/draft", body, 200)
	if got["state"] != coding.Published || got["publishing"] != nil || got["pull"].(map[string]any)["baseMoved"] != true || g.Writes != 1 {
		t.Fatal("replay did not return the saved result")
	}
	commit := s.published(g, task)
	if git("", "rev-parse", commit+"^{tree}") != wantTree {
		t.Fatal("published tree differs from git apply")
	}
	text := git("", "cat-file", "commit", commit)
	description := g.Pulls[0]["body"].(string)
	if !strings.Contains(text, "ProxCloud <coding-tasks@console.example.org>") || !strings.HasSuffix(text, "\n\n"+codingDraftTitle) || g.Pulls[0]["title"] != codingDraftTitle ||
		!strings.Contains(description, task.Agent) || !strings.Contains(description, task.ID) || strings.Contains(text+description, "MARKER") || strings.Contains(text+description, codingOwner.Sub) {
		t.Fatal("wrong commit identity, contents or draft text")
	}
	if s.count(`SELECT count(*) FROM "auditEvent" WHERE doc::text LIKE '%MARKER%' OR doc->'resourceMetadata' <> jsonb_build_object('taskId',$1::text,'repositoryId',77,'number',1,'digest',$2::text)`, task.ID, task.Change.Digest) != 0 {
		t.Fatal("unexpected audit data")
	}
	s.do(pat, "POST", path+"/messages", `{"turn":1,"text":"more"}`, 409)
	s.do(pat, "POST", path+"/draft", strings.Replace(body, codingDraftTitle, "another", 1), 409)
	if v := s.do(pat, "GET", path+"/change", "", 200); v["why"] != "published" || v["canPublish"] != false {
		t.Fatal("published change still offered")
	}
}

func TestCodingDraftReviewGuards(t *testing.T) {
	s := newCodingDraftSite(t)
	store, db := s.h.coding.store, s.h.cloud.DB()
	for _, tc := range []struct{ raw, why string }{{"", "empty"}, {codingAddPatch(".github/workflows/build.yml", "run"), "workflow"}} {
		g, _, path, body := s.draftTask(tc.raw)
		v := s.do(codingOwner, "GET", path+"/change", "", 200)
		if v["why"] != tc.why || v["canPublish"] != false || v["files"] == nil || v["warnings"] == nil {
			t.Fatal(tc.why, v)
		}
		s.do(codingOwner, "POST", path+"/draft", body, 409)
		if len(g.Calls) > 0 {
			t.Fatal(tc.why, "reached GitHub")
		}
	}
	raw := codingAddPatch("new", "PATCH-MARKER")
	g, task, path, body := s.draftTask(raw)
	for _, title := range []string{" ", "bad\n", "\tbad", "a\x7fb", "a\u2028b", strings.Repeat("é", 201)} {
		b, err := json.Marshal(CodingDraftRequest{task.Change.Digest, title})
		s.must(err)
		s.do(codingOwner, "POST", path+"/draft", string(b), 400)
	}
	s.do(codingOwner, "POST", path+"/draft", strings.Replace(body, "{", `{"patch":"extra",`, 1), 400)
	s.do(codingOwner, "POST", path+"/draft", strings.Replace(body, task.Change.Digest, "wrong", 1), 409)
	check := func(why string) {
		t.Helper()
		if v := s.do(codingOwner, "GET", path+"/change", "", 200); v["why"] != why || v["canPublish"] != false {
			t.Fatal(why, v["why"])
		}
		s.do(codingOwner, "POST", path+"/draft", body, 409)
	}
	s.end("p", task.ID, coding.Working, "")
	check("running")
	s.end("p", task.ID, coding.Stopped, "")
	p, err := s.h.svc.GetProjectByID(s.ctx, "p")
	s.must(err)
	p.Status = StatusDisabled
	s.must(db.C("project").Upsert(s.ctx, "p", p))
	check("suspended")
	p.Status = StatusEnabled
	s.must(db.C("project").Upsert(s.ctx, "p", p))
	// An intact seal on other bytes is not enough. Nor can a corrupt seal serve the reviewed patch.
	s.must(store.PutText(s.ctx, "p", task.ID, 1, coding.TextPatch, []byte(codingAddPatch("different", "PATCH-MARKER"))))
	for i := range 2 {
		if i == 1 {
			_, err := db.Pool.Exec(s.ctx, `UPDATE coding_texts SET doc=jsonb_set(doc,'{sealed}','"AA=="') WHERE doc->>'taskId'=$1 AND doc->>'kind'='patch'`, task.ID)
			s.must(err)
		}
		for _, got := range []map[string]any{s.do(codingOwner, "GET", path+"/change", "", 500), s.do(codingOwner, "POST", path+"/draft", body, 500)} {
			if strings.Contains(fmt.Sprint(got), "MARKER") {
				t.Fatal("private text in an error")
			}
		}
	}
	// Even the very same bytes on a new turn have a different digest.
	_, err = store.Change(s.ctx, "p", task.ID, func(ctx context.Context, row *coding.Task) error {
		row.Turn, row.Change.Turn = 2, 2
		row.Change.Digest = coding.Digest(row.RepositoryID, row.ID, 2, row.Base, []byte(raw))
		return store.PutText(ctx, "p", row.ID, 2, coding.TextPatch, []byte(raw))
	})
	s.must(err)
	s.do(codingOwner, "POST", path+"/draft", body, 409)
	_, err = store.Change(s.ctx, "p", task.ID, func(_ context.Context, row *coding.Task) error { row.Change = nil; return nil })
	s.must(err)
	s.do(codingOwner, "GET", path+"/change", "", 404)
	if len(g.Calls) != 0 || s.count(`SELECT count(*) FROM coding_tasks WHERE doc ? 'draftDigest'`) != 0 {
		t.Fatal("a refused change left an intent or reached GitHub")
	}
	g, task, path, body = s.draftTask(raw)
	// A caller who lost their right while waiting cannot use the linker's right.
	reader, err := s.h.users.Require(httpx.WithRC(s.ctx, &httpx.RequestContext{Sub: "reader"}), "reader")
	s.must(err)
	if _, err := s.h.publishCodingTask(s.ctx, reader, p, task.ID, CodingDraftRequest{task.Change.Digest, codingDraftTitle}); err == nil {
		t.Fatal("published on a stale authorization")
	}
	_, err = db.C(codingGrants).DeleteByID(s.ctx, "p")
	s.must(err)
	s.do(codingOwner, "POST", path+"/draft", body, 409)
	if len(g.Calls) != 0 || s.count(`SELECT count(*) FROM coding_tasks WHERE doc ? 'draftDigest'`) != 0 {
		t.Fatal("used a removed grant or claimed the task without permission")
	}
}

func TestCodingDraftRecovery(t *testing.T) {
	s := newCodingDraftSite(t)
	raw := codingAddPatch("add", "new")
	first, _, path, body := s.draftTask(raw)
	s.do(codingOwner, "POST", path+"/draft", body, 200)
	// Lose the response immediately before or after each write. Restart with only the database and GitHub.
	cuts := map[int]bool{}
	for i, call := range first.Calls {
		if strings.HasPrefix(call, "POST /repos/") {
			cuts[i], cuts[i+1] = true, true
		}
	}
	for cut := range cuts {
		g, task, path, body := s.draftTask(raw)
		g.Cut = cut
		s.do(codingOwner, "POST", path+"/draft", body, 503)
		row, err := s.h.coding.store.Task(s.ctx, "p", task.ID)
		s.must(err)
		if !strings.Contains(strings.Join(g.Calls, "\n"), "/git/refs") {
			if row.Publishing() {
				t.Fatal("preparation locked the task", cut)
			}
			s.do(codingOwner, "POST", path+"/draft", body, 200)
			if len(g.Pulls) != 1 || len(g.Refs) != 2 {
				t.Fatal("preparation retry did not publish exactly once", cut)
			}
			continue
		}
		if !row.Publishing() || row.DraftTitle != codingDraftTitle || row.DraftDigest != task.Change.Digest || row.DraftAt.IsZero() || row.DraftAt.Nanosecond() != 0 {
			t.Fatal("intent lost", cut)
		}
		wrong := s.do(codingOwner, "POST", path+"/draft", strings.Replace(body, codingDraftTitle, "different", 1), 409)
		if !strings.Contains(fmt.Sprint(wrong), codingDraftTitle) || len(g.Calls) != cut {
			t.Fatal("changed title accepted or saved title missing", cut)
		}
		s.do(codingOwner, "POST", path+"/draft", body, 200)
		s.published(g, task)
	}
	// Failure between the audit insert and task update rolls both back, not the pull.
	g, task, path, body := s.draftTask(raw)
	db := s.h.cloud.DB()
	_, err := db.Pool.Exec(s.ctx, `ALTER TABLE coding_tasks ADD CONSTRAINT interrupt CHECK (doc->>'state' <> 'published') NOT VALID`)
	s.must(err)
	s.do(codingOwner, "POST", path+"/draft", body, 500)
	_, err = db.Pool.Exec(s.ctx, `ALTER TABLE coding_tasks DROP CONSTRAINT interrupt`)
	s.must(err)
	if len(g.Pulls) != 1 || s.count(`SELECT count(*) FROM "auditEvent" WHERE doc->'resourceMetadata'->>'taskId'=$1`, task.ID) != 0 {
		t.Fatal("audit persisted without publication")
	}
	s.do(codingOwner, "POST", path+"/draft", body, 200)
	s.published(g, task)
}

func (s *codingSite) ageDraft(id string) {
	s.Helper()
	_, err := s.h.coding.store.Change(s.ctx, "p", id, func(_ context.Context, row *coding.Task) error {
		row.DraftDigest, row.DraftTitle = row.Change.Digest, codingDraftTitle
		row.DraftAt = time.Now().UTC().Truncate(time.Second).Add(-16 * time.Minute)
		return nil
	})
	s.must(err)
}

// The answer to the new ref is lost, and the next refusal comes late. The change keeps the identity of its commit, so that
// the branch is found again after a reconnect.
func TestCodingDraftLostRefThenReconnect(t *testing.T) {
	s := newCodingDraftSite(t)
	raw := codingAddPatch("add", "new")
	first, _, path, body := s.draftTask(raw)
	s.do(codingOwner, "POST", path+"/draft", body, 200)
	cut := 1 + slices.IndexFunc(first.Calls, func(call string) bool {
		return strings.HasPrefix(call, "POST ") && strings.HasSuffix(call, "/git/refs")
	})

	g, task, path, body := s.draftTask(raw)
	g.Cut = cut
	s.do(codingOwner, "POST", path+"/draft", body, 503)
	made := g.Refs["proxcloud/"+task.ID]
	if made == "" {
		t.Fatal("GitHub did not take the ref")
	}
	grants := s.h.cloud.DB().C(codingGrants)
	var grant ghGrant
	if ok, err := grants.Get(s.ctx, "p", &grant); !ok || err != nil {
		t.Fatal(ok, err)
	}
	_, err := grants.DeleteByID(s.ctx, "p")
	s.must(err)
	s.ageDraft(task.ID)
	s.do(codingOwner, "POST", path+"/draft", body, 409)
	if s.do(codingOwner, "GET", path, "", 200)["publishing"] != nil {
		t.Fatal("old refused intent not released")
	}
	s.must(grants.Upsert(s.ctx, "p", grant))
	time.Sleep(1100 * time.Millisecond) // a commit date has whole seconds
	if got := s.do(codingOwner, "POST", path+"/draft", strings.Replace(body, codingDraftTitle, "different", 1), 409); !strings.Contains(fmt.Sprint(got), codingDraftTitle) {
		t.Fatal("no word about the title of the branch that can be there")
	}
	s.do(codingOwner, "POST", path+"/draft", body, 200)
	if s.published(g, task) != made {
		t.Fatal("the branch was not found again as it was made")
	}
}

// The same without a reconnect, but GitHub first does not say what the branch holds. The next retry publishes the first commit and leaves the branch alone.
func TestCodingDraftLostRefThenUnclearRead(t *testing.T) {
	s := newCodingDraftSite(t)
	g, task, path, body := s.draftTask(codingAddPatch("add", "new"))
	refs, reads := 0, 0
	g.Before = func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case strings.HasSuffix(r.URL.Path, "/git/refs"):
			if refs++; refs == 1 {
				g.Cut = len(g.Calls) // GitHub takes the ref, its answer is lost
			}
		case strings.HasSuffix(r.URL.Path, "/git/ref/heads/proxcloud/"+task.ID):
			if reads++; reads == 1 {
				w.WriteHeader(409)
				return true
			}
		}
		return false
	}
	s.do(codingOwner, "POST", path+"/draft", body, 503)
	made := g.Refs["proxcloud/"+task.ID]
	s.ageDraft(task.ID)
	time.Sleep(1100 * time.Millisecond) // a new commit date would differ
	s.do(codingOwner, "POST", path+"/draft", body, 503)
	s.do(codingOwner, "DELETE", path, "", 409)
	s.do(codingOwner, "POST", path+"/draft", body, 200)
	if made == "" || refs != 3 || reads != 2 || s.published(g, task) != made {
		t.Fatal("the first commit was not published", made, refs, reads)
	}
	if slices.ContainsFunc(g.Calls, func(call string) bool { return !strings.HasPrefix(call, "GET ") && !strings.HasPrefix(call, "POST ") }) {
		t.Fatal("changed the branch", g.Calls)
	}
}

// A refused title is free again once GitHub has said that there is no branch.
func TestCodingDraftRefusedRef(t *testing.T) {
	s := newCodingDraftSite(t)
	g, task, path, body := s.draftTask(codingAddPatch("add", "new"))
	g.Before = func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/git/refs") {
			return false
		}
		w.WriteHeader(422)
		return true
	}
	s.do(codingOwner, "POST", path+"/draft", body, 409)
	s.ageDraft(task.ID)
	s.do(codingOwner, "POST", path+"/draft", body, 409)
	g.Before = nil
	if got := s.do(codingOwner, "POST", path+"/draft", strings.Replace(body, codingDraftTitle, "different", 1), 200); got["state"] != coding.Published {
		t.Fatal("another title is not taken", got)
	}
}

func TestCodingDraftRechecksBeforeRef(t *testing.T) {
	s := newCodingDraftSite(t)
	for _, change := range []string{"task", "grant"} {
		g, task, path, body := s.draftTask(codingAddPatch("add", "new"))
		g.Before = func(_ http.ResponseWriter, r *http.Request) bool {
			if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/git/commits") {
				if change == "task" {
					s.end("p", task.ID, coding.Working, "")
				} else {
					_, err := s.h.cloud.DB().C(codingGrants).DeleteByID(s.ctx, "p")
					s.must(err)
				}
			}
			return false
		}
		s.do(codingOwner, "POST", path+"/draft", body, 409)
		if len(g.Commits) != 1 || len(g.Refs) != 1 || s.do(codingOwner, "GET", path, "", 200)["publishing"] != nil {
			t.Fatal("published over a changed", change)
		}
	}
}

func TestCodingDraftDuringSandboxCleanup(t *testing.T) {
	s := newCodingDraftSite(t)
	g, task, path, body := s.draftTask(codingAddPatch("add", "new"))
	s.end("p", task.ID, coding.Ready, "sandbox")
	g.Before = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/git/commits") {
			s.end("p", task.ID, coding.Ready, "")
		}
		return false
	}
	if got := s.do(codingOwner, "POST", path+"/draft", body, 200); got["sandboxId"] != nil {
		t.Fatal("published task still has a sandbox")
	}
	s.published(g, task)
}

func TestCodingDraftTimeout(t *testing.T) {
	s := newCodingDraftSite(t)
	for _, endpoint := range []string{"/git/blobs", "/git/refs", "/pulls"} {
		g, task, path, body := s.draftTask(codingAddPatch("add", "new"))
		http.DefaultTransport = roundTrip(func(r *http.Request) (*http.Response, error) {
			resp, err := g.RoundTrip(r)
			if r.Method == "POST" && strings.HasSuffix(r.URL.Path, endpoint) {
				resp.Body.Close()
				return nil, context.DeadlineExceeded
			}
			return resp, err
		})
		s.do(codingOwner, "POST", path+"/draft", body, 503)
		if endpoint == "/git/blobs" {
			s.do(codingOwner, "DELETE", path, "", 200)
			continue
		}
		s.do(codingOwner, "DELETE", path, "", 409)
		http.DefaultTransport = g
		s.do(codingOwner, "POST", path+"/draft", body, 200)
		s.published(g, task)
	}
}

func TestCodingDraftAdmission(t *testing.T) {
	s := newCodingDraftSite(t)
	arrived, resume := make(chan struct{}, 2), make(chan struct{})
	codes := make(chan int, 2)
	var paths, bodies []string
	for range 3 {
		_, _, path, body := s.draftTask(codingAddPatch("add", "new"))
		paths, bodies = append(paths, path+"/draft"), append(bodies, body)
	}
	http.DefaultTransport = roundTrip(func(r *http.Request) (*http.Response, error) {
		arrived <- struct{}{}
		select {
		case <-resume:
		case <-time.After(5 * time.Second):
		}
		return nil, context.DeadlineExceeded
	})
	for i := range 2 {
		go func() { code, _ := s.send(codingOwner, "POST", paths[i], bodies[i]); codes <- code }()
		select {
		case <-arrived:
		case <-time.After(5 * time.Second):
			t.Fatal("draft did not reach GitHub")
		}
	}
	defer func() { close(resume); <-codes; <-codes }()
	db := s.h.cloud.DB()
	s.must(db.WithAdvisoryLockWait(s.ctx, "vault:other", false, vaultProjectWait, func(context.Context) error { return nil }))
	s.must(WithPayerKept(s.ctx, db, "other", func(context.Context) error { return nil }))
	w := httptest.NewRecorder()
	s.router.ServeHTTP(w, httptest.NewRequest("POST", paths[2], strings.NewReader(bodies[2])).WithContext(httpx.WithRC(s.ctx, &codingOwner)))
	if w.Code != 503 || w.Header().Get("Retry-After") == "" || len(arrived) != 0 {
		t.Fatal("excess draft not refused before GitHub", w.Code, w.Header())
	}
}

func TestCodingDraftReleasedBranch(t *testing.T) {
	s := newCodingDraftSite(t)
	g, task, path, body := s.draftTask(codingAddPatch("add", "new"))
	g.Before = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != "POST" || !strings.HasSuffix(r.URL.Path, "/pulls") {
			return false
		}
		w.WriteHeader(422)
		return true
	}
	s.do(codingOwner, "POST", path+"/draft", body, 409)
	s.do(codingOwner, "DELETE", path, "", 409)
	s.ageDraft(task.ID)
	s.do(codingOwner, "POST", path+"/draft", body, 409)
	if len(g.Refs) != 2 || s.do(codingOwner, "GET", path, "", 200)["publishing"] != nil {
		t.Fatal("expected a released task with a branch")
	}
	// A new attempt has its own grace period, even though the commit is unchanged.
	s.do(codingOwner, "POST", path+"/draft", body, 409)
	s.do(codingOwner, "DELETE", path, "", 409)
	g.Before = nil
	s.do(codingOwner, "POST", path+"/draft", body, 200)
	s.published(g, task)
}

func TestCodingDraftLostGrant(t *testing.T) {
	s := newCodingDraftSite(t)
	g, task, path, body := s.draftTask(codingAddPatch("add", "new"))
	g.Before = func(_ http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/git/refs") {
			g.Cut = len(g.Calls)
		}
		return false
	}
	s.do(codingOwner, "POST", path+"/draft", body, 503)
	_, err := s.h.cloud.DB().C(codingGrants).DeleteByID(s.ctx, "p")
	s.must(err)
	s.do(codingOwner, "POST", path+"/draft", body, 409)
	s.do(codingOwner, "DELETE", path, "", 409)
	s.ageDraft(task.ID)
	s.do(codingOwner, "POST", path+"/draft", body, 409)
	s.do(codingOwner, "DELETE", path, "", 200)
	if len(g.Calls) != g.Cut {
		t.Fatal("contacted GitHub after the grant was removed")
	}
}

func TestCodingDraftOversizedBase(t *testing.T) {
	s := newCodingDraftSite(t)
	rest := "context\n" + strings.Repeat("x", coding.MaxPatch) + "\n"
	old := "before\n" + rest
	raw := fmt.Sprintf(`diff --git a/edit b/edit
index %s..%s 100644
--- a/edit
+++ b/edit
@@ -1,2 +1,2 @@
-before
+after
 context
`, coding.BlobID([]byte(old)), coding.BlobID([]byte("after\n"+rest)))
	g, task, path, body := s.draftTaskWithFiles(raw, map[string]githubapptest.File{"edit": {Mode: "100644", Content: old}})
	got := s.do(codingOwner, "POST", path+"/draft", body, 409)
	if !strings.Contains(fmt.Sprint(got), "Download the patch") || s.do(codingOwner, "GET", path, "", 200)["publishing"] != nil {
		t.Fatal("oversized base claimed the task or lost download advice")
	}
	s.ageDraft(task.ID) // An older version could have claimed this task before checking the file.
	s.do(codingOwner, "POST", path+"/draft", body, 409)
	s.do(codingOwner, "DELETE", path, "", 200)
	if g.Writes != 0 {
		t.Fatal("requested write access for an oversized file")
	}
}

func TestCodingDraftRefusals(t *testing.T) {
	s := newCodingDraftSite(t)
	raw := codingAddPatch("add", "new")
	g, task, path, body := s.draftTask(raw)
	store := s.h.coding.store
	noPush := func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/permission") {
			return false
		}
		io.WriteString(w, `{"permission":"read"}`)
		return true
	}
	g.Before = noPush
	s.do(codingOwner, "POST", path+"/draft", body, 409)
	if g.Writes != 0 || s.do(codingOwner, "GET", path, "", 200)["publishing"] != nil {
		t.Fatal("no push right: requested write access or claimed the task")
	}
	s.ageDraft(task.ID)
	g.Before = func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Retry-After", "23")
		w.WriteHeader(403)
		io.WriteString(w, "PRIVATE-MARKER")
		return true
	}
	w := httptest.NewRecorder()
	s.router.ServeHTTP(w, httptest.NewRequest("POST", path+"/draft", strings.NewReader(body)).WithContext(httpx.WithRC(s.ctx, &codingOwner)))
	if w.Code != 503 || w.Header().Get("Retry-After") != "23" || strings.Contains(w.Body.String(), "MARKER") {
		t.Fatal("rate limit did not give a safe wait time")
	}
	s.do(codingOwner, "DELETE", path, "", 409)
	// Unlike an oversized base file, an oversized write reply cannot rule out success.
	g.Before = func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/git/refs") {
			return false
		}
		w.WriteHeader(201)
		io.WriteString(w, strings.Repeat("x", coding.MaxPatch+1))
		return true
	}
	s.do(codingOwner, "POST", path+"/draft", body, 503)
	s.do(codingOwner, "DELETE", path, "", 409)
	g.Before = nil
	branch := "proxcloud/" + task.ID
	g.Refs[branch] = g.Base
	if got := s.do(codingOwner, "POST", path+"/draft", body, 409); !strings.Contains(fmt.Sprint(got), branch) {
		t.Fatal("missing branch to check on GitHub")
	}
	s.do(codingOwner, "DELETE", path, "", 409)
	if g.Refs[branch] != g.Base || len(g.Pulls) != 0 {
		t.Fatal("took another branch")
	}
	g.Before = noPush
	s.do(codingOwner, "POST", path+"/draft", body, 409)
	if s.do(codingOwner, "GET", path, "", 200)["publishing"] != nil {
		t.Fatal("old, definitively refused intent not cleared")
	}
	s.do(codingOwner, "DELETE", path, "", 200)

	// A change retained from an earlier turn can be published after a failed or stopped run.
	for _, state := range []string{coding.Failed, coding.Stopped} {
		g, task, path, body := s.draftTask(raw)
		_, err := store.Change(s.ctx, "p", task.ID, func(_ context.Context, row *coding.Task) error {
			row.State, row.Turn = state, 2
			return nil
		})
		s.must(err)
		g.Before = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method != "POST" || !strings.HasSuffix(r.URL.Path, "/pulls") {
				return false
			}
			w.WriteHeader(422)
			io.WriteString(w, `{"message":"Draft pull requests are not supported"}`)
			return true
		}
		got := s.do(codingOwner, "POST", path+"/draft", body, 200)
		pull := got["pull"].(map[string]any)
		if got["state"] != coding.Published || pull["number"] != 0.0 || pull["url"] != "https://github.com/org/example/compare/main...proxcloud/"+task.ID || len(g.Pulls) != 0 {
			t.Fatal("expected the branch comparison, not a normal pull request")
		}
	}
}
