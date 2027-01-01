//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/registryfront"
)

const lifecyclePath = "/project/pa/registry/lifecycle"
const lifecycleDraft = `{"policies":[{"repositories":"*","protect":["stable"],"rules":[{"tags":"*","olderThanDays":1}]}]}`
const lifecycleNewest = `{"policies":[{"repositories":"*","rules":[{"tags":"*","keepNewest":1}]}]}`

func TestRegistryLifecycleRightsAndRevision(t *testing.T) {
	f := newRegFixture(t)
	ctx := t.Context()
	mustInsert(t, f.db, "users", pgdoc.M{"sub": "reader", "email": "reader@example.org"})
	mustInsert(t, f.db, "roleDefinition", pgdoc.M{"_id": "ro", "organizationId": "oa", "name": "READER", "permissions": []string{"project:read", "project:cloud_resource:read"}})
	mustInsert(t, f.db, "organization_members", pgdoc.M{"organizationId": "oa", "sub": "reader", "roles": []string{"READER"}})
	if _, err := f.db.C("project").PushToArray(ctx, pgdoc.M{"_id": "pa"}, "memberships", pgdoc.M{"sub": "reader", "role": project.RoleMember}); err != nil {
		t.Fatal(err)
	}
	check := func(sub, method, suffix, body string, want int, part string) {
		t.Helper()
		code, answer := f.do(sub, method, lifecyclePath+suffix, body)
		if code != want || !strings.Contains(answer, part) {
			t.Fatalf("%s %s%s: %d %s", sub, method, suffix, code, answer)
		}
	}
	const save = `{"revision":0,"document":` + lifecycleDraft + `}`
	check(sbxB, "GET", "", "", 404, "")
	check("reader", "GET", "", "", 200, `"revision":0`)
	check("reader", "GET", "/runs", "", 200, `"total":0`)
	check("reader", "POST", "/preview", `{"document":{}}`, 503, "inventory")
	check("reader", "PUT", "", save, 403, "")
	for _, bad := range []string{`{}`, `{"revision":0}`, `{"document":{}}`, `{"document":null,"revision":0}`, `{"document":{},"revision":0,"revision":0}`, strings.Replace(save, "protect", "protec", 1), strings.Replace(save, "Days\":1", "Days\":0", 1), strings.Replace(save, "stable", strings.Repeat("a", 256<<10), 1)} {
		check(sbxA, "PUT", "", bad, 400, "")
	}
	check(sbxA, "PUT", "", `{"revision":0,"document":{"mirrors":{"other":{}}}}`, 400, "Unknown mirror")
	check("reader", "POST", "/preview", `{"document":{"mirrors":{"other":{}}}}`, 400, "Unknown mirror")
	var wg sync.WaitGroup
	var won, stale atomic.Int32
	for range 2 {
		wg.Go(func() {
			code, answer := f.do(sbxA, "PUT", lifecyclePath, save)
			switch code {
			case 200:
				won.Add(1)
			case 409:
				stale.Add(1)
			default:
				t.Errorf("concurrent save: %d %s", code, answer)
			}
		})
	}
	wg.Wait()
	if won.Load() != 1 || stale.Load() != 1 {
		t.Fatal("concurrent revision 0 writes did not have exactly one winner")
	}
	check("reader", "GET", "", "", 200, `"nextRunAt"`)
	check(sbxA, "PUT", "", save, 409, "Reload")
	f.addSecondRegistry(t)
	check(sbxA, "PUT", "", save, 400, "several registries")
	check(sbxA, "GET", "?serviceId=reg2", "", 200, `"revision":0`)
	check(sbxA, "GET", "?serviceId=reg", "", 200, `"olderThanDays":1`)
	check(sbxA, "PUT", "?serviceId=reg", `{"revision":1,"document":{}}`, 200, `"revision":2`)
	if count, err := f.db.C("auditEvent").Count(ctx, pgdoc.M{"projectId": "pa", "actor.id": sbxA, "resourceMetadata.field": "registryLifecycle"}); err != nil || count != 2 {
		t.Fatalf("change audit count %d: %v", count, err)
	}
}

func (s *siteRegistry) measureRegistry(front *registryfront.Front) {
	// Run walks once before waiting for the next five-minute interval.
	ctx, cancel := context.WithCancel(s.t.Context())
	cancel()
	front.Run(ctx)
	s.h.SyncRegistryUsage(s.t.Context())
}

func (s *siteRegistry) newLifecycleFront() *registryfront.Front {
	s.t.Helper()
	if s.storage == "" {
		s.storage = s.t.TempDir()
	}
	front, err := registryfront.New(registryfront.Config{Host: regHost, PortalURL: "https://portal.example.org", PassKey: s.pub, Zot: s.zot, Storage: s.storage, UploadsPerProject: 1, Log: slog.Default()})
	if err != nil {
		s.t.Fatal(err)
	}
	s.front = front
	return front
}

func (s *siteRegistry) lifecycleFront() *registryfront.Front {
	s.t.Helper()
	front := s.newLifecycleFront()
	s.measureRegistry(front)
	// A completed inventory and two days of uninterrupted history.
	if _, err := s.db.Pool.Exec(s.t.Context(), `UPDATE registry_tags SET doc=doc||CASE WHEN id='@reg' THEN jsonb_build_object('pullsSince',now()-interval '3 days') ELSE jsonb_build_object('pushedAt',now()-interval '2 days') END`); err != nil {
		s.t.Fatal(err)
	}
	return front
}

func (s *siteRegistry) lifecycleDue() {
	s.t.Helper()
	if ok, err := s.db.C("registry_lifecycle").SetByID(s.t.Context(), "reg/pa", pgdoc.M{"nextRunAt": time.Unix(0, 0)}, nil); err != nil || !ok {
		s.t.Fatalf("make due: %t %v", ok, err)
	}
}

func TestRegistryLifecycleResume(t *testing.T) {
	s := newSiteRegistry(t)
	ctx := t.Context()
	const repo = "pa/app"
	digest, _, _ := s.image(repo, "stable", "shared")
	for i := range 55 {
		s.retag(repo, digest, fmt.Sprintf("v%02d", i))
	}
	s.image("pa/base", "held", "other")
	s.deployment("fn", regHost+"/pa/base:held", "", "ACTIVE")
	front := s.lifecycleFront()
	var attempts atomic.Int32
	s.front = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			if r.Header.Get("If-Match") != digest || r.Header.Get("Seen") == "" || strings.Contains(r.URL.Path, "sha256:") {
				t.Errorf("not a checked tag delete: %s", r.URL.Path)
			}
			if attempts.Add(1) == 51 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		}
		front.ServeHTTP(w, r)
	})
	var preview struct {
		Data struct {
			Lines []struct {
				Tag, Repository, Digest string
				Policy, Rule            int
				FirstSeen               bool
			}
			Kept, Held map[string]int
		}
		Paging struct{ Total int }
	}
	code, body := s.do(sbxA, "POST", lifecyclePath+"/preview?offset=49&limit=2", `{"document":`+lifecycleDraft+`}`)
	if code != 200 || json.Unmarshal([]byte(body), &preview) != nil || preview.Paging.Total != 55 || len(preview.Data.Lines) != 2 || preview.Data.Kept["protected"] != 1 || preview.Data.Held["function"] != 1 {
		t.Fatalf("preview: %d %s", code, body)
	}
	if l := preview.Data.Lines[0]; l.Tag != "v49" || l.Repository != "app" || l.Digest != digest || l.Policy != 1 || l.Rule != 1 || !l.FirstSeen {
		t.Fatalf("line: %+v", l)
	}
	if code, body := s.do(sbxA, "PUT", lifecyclePath, `{"revision":0,"document":`+lifecycleDraft+`}`); code != 200 {
		t.Fatalf("save: %d %s", code, body)
	}
	s.h.RunRegistryLifecycle(ctx)
	if attempts.Load() != 0 {
		t.Fatal("ran in the first hour")
	}
	s.lifecycleDue()
	s.h.RunRegistryLifecycle(ctx)
	type summary struct {
		ID, Status                    string
		Total, Deleted, Kept, Unknown int
	}
	var current struct {
		Data struct {
			LastRun      summary
			HistorySince time.Time
			NextRunAt    *time.Time
		}
	}
	if code := s.get(sbxA, lifecyclePath, &current); code != 200 || current.Data.LastRun.Status != "running" || current.Data.LastRun.Deleted != 50 || current.Data.LastRun.Unknown != 1 || current.Data.HistorySince.IsZero() || attempts.Load() != 51 {
		t.Fatalf("interrupted run: %d %+v, attempts %d", code, current, attempts.Load())
	}
	id := current.Data.LastRun.ID
	// An identical re-push reported by a later poll and a new deployment
	// must both win over the saved list, even after the worker restarts.
	if _, err := s.db.Pool.Exec(ctx, `UPDATE registry_tags SET doc=doc||jsonb_build_object('pushedAt',now(),'firstSeen',false) WHERE id='reg/pa/app:v51'`); err != nil {
		t.Fatal(err)
	}
	s.deployment("new", regHost+"/pa/app:v52", "", "ACTIVE")
	s.h.SyncRegistryUsage(ctx)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() { s.h.RunRegistryLifecycle(ctx) })
	}
	wg.Wait()
	s.h.RunRegistryLifecycle(ctx)
	var detail struct {
		Data struct {
			Run   summary
			Lines []struct{ Tag, Status string }
		}
		Paging struct{ Total int }
	}
	path := lifecyclePath + "/runs/" + id
	if code := s.get(sbxA, path+"?limit=6&offset=49", &detail); code != 200 || detail.Data.Run.Status != "finished" || detail.Data.Run.ID != id || detail.Data.Run.Deleted != 52 || detail.Data.Run.Unknown != 1 || detail.Data.Run.Kept != 2 || detail.Paging.Total != 55 || len(detail.Data.Lines) != 6 {
		t.Fatalf("resumed: %d %+v", code, detail)
	}
	for i, want := range []string{"deleted", "unknown", "kept", "kept", "deleted", "deleted"} {
		if l := detail.Data.Lines[i]; l.Status != want || l.Tag != fmt.Sprintf("v%02d", 49+i) {
			t.Errorf("line %d: %+v", i, l)
		}
	}
	if attempts.Load() != 53 || !s.there(repo, "stable") || !s.there(repo, "v51") || !s.there(repo, "v52") || !s.there("pa/base", "held") || !s.there(repo, digest) || s.there(repo, "v54") {
		t.Fatal("unexpected tags after resume")
	}
	if count, err := s.db.C("auditEvent").Count(ctx, pgdoc.M{"actor.type": "SYSTEM", "resourceMetadata.runId": id}); err != nil || count != 1 {
		t.Fatalf("system audit count %d: %v", count, err)
	}
	if code, _ := s.do(sbxB, "GET", strings.Replace(path, "/pa/", "/pb/", 1), ""); code != 404 {
		t.Fatalf("another project's run: %d", code)
	}
	if _, err := s.db.C("registry_lifecycle_runs").SetByID(ctx, id, pgdoc.M{"startedAt": time.Unix(0, 0)}, nil); err != nil {
		t.Fatal(err)
	}
	if code, _ := s.do(sbxA, "GET", path, ""); code != 404 {
		t.Fatalf("expired run: %d", code)
	}
	s.h.RunRegistryLifecycle(ctx)
	if left, err := s.db.C("registry_lifecycle_batches").Count(ctx, pgdoc.M{"runId": id}); err != nil || left != 0 {
		t.Fatalf("expired batches: %d %v", left, err)
	}
}

func TestRegistryLifecycleBillAfterCleanup(t *testing.T) {
	s := newSiteRegistryOn(t, t.TempDir())
	ctx := t.Context()
	driver := s.biller()
	start := time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC)
	hour := 0
	s.h.SetRegistryClockForTest(func() time.Time { return start.Add(time.Duration(hour)*time.Hour + time.Minute) })
	const repo = "pa/app"
	digest, _, _ := s.image(repo, "v1", "release")
	front := s.lifecycleFront()
	charge := func(stored bool, total float64) {
		t.Helper()
		var usage struct{ Data struct{ UsedBytes int64 } }
		if code := s.get(sbxA, "/project/pa/registry", &usage); code != 200 || (usage.Data.UsedBytes > 0) != stored {
			t.Fatalf("usage: %d %+v, want stored=%t", code, usage, stored)
		}
		hour++
		if err := driver.Charge(ctx, pricing.TimeUnitHour, start.Add(time.Duration(hour)*time.Hour)); err != nil {
			t.Fatal(err)
		}
		var bills []pricing.Bill
		if err := s.db.C("bill").Find(ctx, pgdoc.M{"billingProfileId": "bpa"}, &bills); err != nil || len(bills) != 1 || len(bills[0].Items) != 1 {
			t.Fatalf("bills: %+v, %v", bills, err)
		}
		got := bills[0].Items[0].NetAmount.InexactFloat64()
		t.Logf("hour %d: %d bytes, bill %.2f USD", hour, usage.Data.UsedBytes, got)
		if got != total {
			t.Fatalf("bill: %v, want %v", got, total)
		}
	}
	charge(true, 0.01)
	if code, body := s.do(sbxA, "PUT", lifecyclePath, `{"revision":0,"document":`+lifecycleDraft+`}`); code != 200 {
		t.Fatalf("save: %d %s", code, body)
	}
	s.lifecycleDue()
	s.h.RunRegistryLifecycle(ctx)
	if s.there(repo, "v1") || !s.there(repo, digest) {
		t.Fatal("the worker should remove only the tag")
	}
	s.measureRegistry(front)
	charge(true, 0.02)
	for until := time.Now().Add(time.Minute); ; {
		if _, err := os.Stat(s.storage + "/" + repo); os.IsNotExist(err) {
			break
		} else if err != nil || time.Now().After(until) {
			t.Fatalf("Zot did not reclaim the empty repository: %v", err)
		}
		time.Sleep(250 * time.Millisecond)
	}
	s.measureRegistry(front)
	charge(false, 0.02)
}

func TestRegistryLifecycleChangedOrOff(t *testing.T) {
	s := newSiteRegistry(t)
	ctx := t.Context()
	const repo = "pa/app"
	digest, _, _ := s.image(repo, "a", "image")
	for _, tag := range []string{"b", "c", "d"} {
		s.retag(repo, digest, tag)
	}
	front := s.lifecycleFront()
	var deletes int
	s.front = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletes++
			w.WriteHeader(503)
			return
		}
		front.ServeHTTP(w, r)
	})
	for rev, doc := range []string{lifecycleDraft, strings.Replace(lifecycleDraft, "stable", "b", 1), `{}`} {
		if code, body := s.do(sbxA, "PUT", lifecyclePath, fmt.Sprintf(`{"revision":%d,"document":%s}`, rev, doc)); code != 200 {
			t.Fatalf("save %d: %d %s", rev, code, body)
		}
		s.h.RunRegistryLifecycle(ctx)
		if deletes != rev {
			t.Fatalf("save %d left the old run active: %d attempts", rev, deletes)
		}
		if rev < 2 {
			s.lifecycleDue()
			s.h.RunRegistryLifecycle(ctx)
		}
	}
	var runs struct {
		Data []struct {
			ID, Status string
			Unknown    int
		}
	}
	if code := s.get(sbxA, lifecyclePath+"/runs", &runs); code != 200 || len(runs.Data) != 2 {
		t.Fatalf("runs: %d %+v", code, runs)
	}
	for _, run := range runs.Data {
		if run.Status != "cancelled" || run.Unknown != 1 {
			t.Errorf("cancel: %+v", run)
		}
	}
}

func TestRegistryLifecyclePullAndPushFence(t *testing.T) {
	s := newSiteRegistry(t)
	ctx := t.Context()
	const repo = "pa/app"
	const path = "/v2/pa/app/manifests/"
	digest, _, _ := s.image(repo, "a", "image")
	for i := range 10 {
		s.retag(repo, digest, fmt.Sprintf("push%d", i))
	}
	s.image(repo, "z", "unused")
	front := s.lifecycleFront()
	_, headers, body := s.raw("GET", repo, path+"a", "", nil)
	s.before = func(method, url string) {
		if method != "DELETE" || url == path+"z" {
			return
		}
		action, kind, want := "push", registry.KindPortal, 201
		q := httptest.NewRequest("PUT", url, strings.NewReader(body))
		q.Header.Set("Content-Type", headers.Get("Content-Type"))
		if url == path+"a" {
			q = httptest.NewRequest("HEAD", url, nil)
			action, kind, want = "pull", registry.KindUser, 200
		}
		pass, _, err := registry.Sign(s.key, registry.Claims{Audience: regHost, Subject: kind, Portal: registry.PortalClaim{Kind: kind, Project: "pa"}, Access: []registry.Access{{Type: "repository", Name: repo, Actions: []string{action}}}}, time.Now(), nil)
		if err != nil {
			t.Fatal(err)
		}
		q.Header.Set("Authorization", "Bearer "+pass)
		w := httptest.NewRecorder()
		front.ServeHTTP(w, q)
		if w.Code != want {
			t.Fatalf("%s: %d %s", url, w.Code, w.Body)
		}
	}
	const save = `{"revision":0,"document":{"policies":[{"repositories":"*","rules":[{"tags":"push*","olderThanDays":1},{"tags":"*","notPulledDays":1}]}]}}`
	if code, body := s.do(sbxA, "PUT", lifecyclePath, save); code != 200 {
		t.Fatalf("save: %d %s", code, body)
	}
	s.lifecycleDue()
	s.h.RunRegistryLifecycle(ctx)
	var runs struct {
		Data []struct{ Deleted, Kept, Total int }
	}
	if code := s.get(sbxA, lifecyclePath+"/runs", &runs); code != 200 || len(runs.Data) != 1 || runs.Data[0].Kept != 11 || runs.Data[0].Deleted != 1 || !s.there(repo, "a") || s.there(repo, "z") {
		t.Fatalf("push/pull fence: %d %+v", code, runs)
	}
	for i := range 10 {
		if !s.there(repo, fmt.Sprintf("push%d", i)) {
			t.Errorf("lost identical push %d", i)
		}
	}
}

func TestRegistryLifecycleSignatureAndIndex(t *testing.T) {
	s := newSiteRegistry(t)
	ctx := t.Context()
	const repo = "pa/app"
	image, _, _ := s.image(repo, "release", "release")
	signature := strings.Replace(image, ":", "-", 1) + ".sig"
	s.image(repo, signature, "signature")
	s.image("pa/signatures", signature, "signature")
	part, size, _ := s.image(repo, "", "child")
	s.index(repo, "index", map[string]int{part: size})
	s.lifecycleFront()
	pulled := time.Now().UTC()
	mustInsert(t, s.db, "registry_pulls", pgdoc.M{"_id": "reg/" + repo + "@" + part, "projectId": "pa", "serviceId": "reg", "repository": repo, "digest": part, "lastPulledAt": pulled})
	// The age rule needs no pull history to decide. Its first page still
	// needs the child pull, but should not read images from the next page.
	s.before = func(method, path string) {
		if strings.HasSuffix(path, "/manifests/"+image) {
			t.Errorf("read an image outside the preview page: %s", path)
		}
	}
	for range 2 { // cold and warm cache
		var preview struct {
			Data struct {
				Lines []struct {
					Tag          string
					LastPulledAt time.Time
				}
			}
		}
		code, body := s.do(sbxA, "POST", lifecyclePath+"/preview?limit=1", `{"document":`+lifecycleDraft+`}`)
		if code != 200 || json.Unmarshal([]byte(body), &preview) != nil || len(preview.Data.Lines) != 1 || preview.Data.Lines[0].Tag != "index" || !preview.Data.Lines[0].LastPulledAt.Equal(pulled) {
			t.Fatalf("child pull in age preview: %d %s", code, body)
		}
	}
	s.before = nil
	const save = `{"revision":0,"document":{"policies":[{"repositories":"*","rules":[{"tags":"*","notPulledDays":1}]}]}}`
	if code, body := s.do(sbxA, "PUT", lifecyclePath, save); code != 200 {
		t.Fatalf("save: %d %s", code, body)
	}
	s.lifecycleDue()
	s.h.RunRegistryLifecycle(ctx)
	if s.there(repo, "release") || s.there(repo, signature) || !s.there("pa/signatures", signature) || !s.there(repo, "index") || !s.there(repo, image) {
		t.Fatal("a signature must follow only its own last tag, a pull of the child must keep the index, and the digest must remain")
	}
}

// Measure the portal's work, including its database, without making this suite
// wait for thousands of sequential writes on the registry volume.
func TestRegistryLifecycleLargeList(t *testing.T) {
	f := newRegFixture(t)
	ctx := t.Context()
	const count = 10000
	for _, name := range []string{"registry_tags", "registry_pulls"} {
		if err := f.db.C(name).Ensure(ctx); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	mustInsert(t, f.db, "registry_tags", pgdoc.M{"_id": "@reg", "seen": "front.1", "supportedAt": now, "nextScan": now.Add(time.Hour), "pullsSince": now.Add(-24 * time.Hour)})
	if _, err := f.db.Pool.Exec(ctx, `INSERT INTO registry_tags(id, doc) SELECT 'reg/pa/app:v'||i, jsonb_build_object('projectId','pa','serviceId','reg','repository','pa/app','tag','v'||i,'digest','sha256:'||lpad(to_hex(i),64,'0'),'pushedAt',now()-i*interval '1 second') FROM generate_series(1,$1::int) AS i`, count); err != nil {
		t.Fatal(err)
	}
	var calls, lists int
	f.h.SetRegistryHTTPForTest(&http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Method == "GET" && r.URL.Path == "/v2/pa/app/tags/list" {
			lists++
			names := make([]string, count)
			for i := range names {
				names[i] = fmt.Sprintf(`"v%d"`, i+1)
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"tags":[` + strings.Join(names, ",") + `]}`))}, nil
		}
		if r.Method == "GET" && r.URL.Path == "/activity" && !r.URL.Query().Has("ack") {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"seen":"front.1","signatureAliases":true}`))}, nil
		}
		calls++
		if r.Method != "DELETE" || r.Header.Get("Seen") != "front.1" || r.Header.Get("If-Match") != fmt.Sprintf("sha256:%064x", calls+1) || r.URL.Path != fmt.Sprintf("/v2/pa/app/manifests/v%d", calls+1) {
			t.Fatalf("request %d: %s %s", calls, r.Method, r.URL.Path)
		}
		return &http.Response{StatusCode: 202, Body: http.NoBody}, nil
	})})
	const save = `{"revision":0,"document":` + lifecycleNewest + `}`
	if code, body := f.do(sbxA, "PUT", lifecyclePath, save); code != 200 {
		t.Fatalf("save: %d %s", code, body)
	}
	if _, err := f.db.C("registry_lifecycle").SetByID(ctx, "reg/pa", pgdoc.M{"nextRunAt": time.Unix(0, 0)}, nil); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	f.h.RunRegistryLifecycle(ctx)
	t.Logf("%d tags, %d checked requests in %s", count, calls, time.Since(started))
	if n, err := f.db.C("registry_lifecycle_batches").Count(ctx, nil); err != nil || n != 200 || calls != count-1 || lists != 1 {
		t.Fatalf("%d batches, %d calls, %d lists: %v", n, calls, lists, err)
	}
	if n, err := f.db.C("registry_tags").Count(ctx, pgdoc.M{"projectId": "pa"}); err != nil || n != 1 {
		t.Fatalf("%d tags left: %v", n, err)
	}
}

// Interrupt checked deletes with real usage polls. Set REGISTRY_LARGE_RUN=1
// to time a 10,000-tag project on Zot instead of the small regression case.
func TestRegistryLifecycleAcrossPolls(t *testing.T) {
	s := newSiteRegistry(t)
	ctx := t.Context()
	repos, tags, every := 1, 3, 2
	if os.Getenv("REGISTRY_LARGE_RUN") == "1" {
		repos, tags, every = 100, 100, 1000
	}
	for i := range repos {
		repo := fmt.Sprintf("pa/app%d", i)
		s.image(repo, "v0", repo)
		_, header, body := s.raw("GET", repo, "/v2/"+repo+"/manifests/v0", "", nil)
		for j := 1; j < tags; j++ {
			s.manifest(repo, fmt.Sprintf("v%d", j), header.Get("Content-Type"), []byte(body))
		}
	}
	s.lifecycleFront()
	if code, body := s.do(sbxA, "PUT", lifecyclePath, `{"revision":0,"document":`+lifecycleDraft+`}`); code != 200 {
		t.Fatalf("save: %d %s", code, body)
	}
	s.lifecycleDue()
	attempts, polls := 0, 0
	s.before = func(method, path string) {
		if method == "DELETE" {
			attempts++
			if (attempts-1)%every == 0 {
				polls++
				s.h.SyncRegistryUsage(ctx)
			}
		}
	}
	started := time.Now()
	s.h.RunRegistryLifecycle(ctx)
	t.Logf("%d tags, %d delete attempts across %d polls in %s", repos*tags, attempts, polls, time.Since(started))
	var runs struct {
		Data []struct {
			Status         string
			Total, Deleted int
		}
	}
	if code := s.get(sbxA, lifecyclePath+"/runs", &runs); code != 200 || len(runs.Data) != 1 || runs.Data[0].Status != "finished" || runs.Data[0].Total != repos*tags || runs.Data[0].Deleted != repos*tags || attempts != repos*tags+polls {
		t.Fatalf("after poll: %d %+v", code, runs)
	}
	for i := range repos {
		repo := fmt.Sprintf("pa/app%d", i)
		code, _, body := s.raw("GET", repo, "/v2/"+repo+"/tags/list", "", nil)
		var list struct{ Tags []string }
		if code != 200 || json.Unmarshal([]byte(body), &list) != nil || len(list.Tags) != 0 {
			t.Fatalf("%s still has tags: %d %s", repo, code, body)
		}
	}
}

func TestRegistryLifecycleKeepNewestAfterManualDelete(t *testing.T) {
	s := newSiteRegistry(t)
	ctx := t.Context()
	const repo = "pa/app"
	digest, _, _ := s.image(repo, "old", "shared")
	s.retag(repo, digest, "new")
	s.lifecycleFront()
	if _, err := s.db.Pool.Exec(ctx, `UPDATE registry_tags SET doc=doc||jsonb_build_object('pushedAt',now()) WHERE id='reg/pa/app:new'`); err != nil {
		t.Fatal(err)
	}
	if code, body := s.do(sbxA, "DELETE", "/project/pa/registry/tags?repository=app&tag=new", ""); code != 200 {
		t.Fatalf("delete: %d %s", code, body)
	}
	const draft = `{"document":` + lifecycleNewest + `}`
	if code, body := s.do(sbxA, "POST", lifecyclePath+"/preview", draft); code != 200 || !strings.Contains(body, `"total":0`) || !strings.Contains(body, `"newest":1`) {
		t.Fatalf("deleted tag counted as newest: %d %s", code, body)
	}
	// Restore the same digest without a push note. Inventory must recover
	// the name with a new first-seen date, not reuse its removed row.
	s.retag(repo, digest, "new")
	if _, err := s.db.C("registry_tags").SetByID(ctx, "@reg", pgdoc.M{"nextScan": time.Unix(1, 0)}, nil); err != nil {
		t.Fatal(err)
	}
	s.h.SyncRegistryUsage(ctx)
	if code, body := s.do(sbxA, "POST", lifecyclePath+"/preview", draft); code != 200 || !strings.Contains(body, `"total":1`) || !strings.Contains(body, `"tag":"old"`) {
		t.Fatalf("restored tag did not count as newest: %d %s", code, body)
	}
}

func TestRegistryLifecycleDeleteBeforePoll(t *testing.T) {
	s := newSiteRegistry(t)
	ctx := t.Context()
	const repo = "pa/app"
	digest, _, _ := s.image(repo, "old", "shared")
	s.retag(repo, digest, "existing")
	front := s.lifecycleFront()
	_, header, manifest := s.raw("GET", repo, "/v2/pa/app/manifests/old", "", nil)
	pass, _, err := registry.Sign(s.key, registry.Claims{Audience: regHost, Subject: registry.KindPortal, Portal: registry.PortalClaim{Kind: registry.KindPortal}, Access: []registry.Access{{Type: "repository", Name: repo, Actions: []string{"push"}}}}, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tag := range []string{"new", "existing", "tmp"} {
		req := httptest.NewRequest("PUT", "/v2/pa/app/manifests/"+tag, strings.NewReader(manifest))
		req.Header.Set("Content-Type", header.Get("Content-Type"))
		req.Header.Set("Authorization", "Bearer "+pass)
		w := httptest.NewRecorder()
		front.ServeHTTP(w, req)
		if w.Code != 201 {
			t.Fatalf("push %s: %d %s", tag, w.Code, w.Body)
		}
		if tag == "new" {
			s.h.SyncRegistryUsage(ctx)
			continue
		}
		// One name already has a row; the other has never been polled.
		if code, body := s.do(sbxA, "DELETE", "/project/pa/registry/tags?repository=app&tag="+tag, ""); code != 200 || s.there(repo, tag) {
			t.Fatalf("delete %s: %d %s", tag, code, body)
		}
	}
	s.h.SyncRegistryUsage(ctx)
	if code, body := s.do(sbxA, "POST", lifecyclePath+"/preview", `{"document":`+lifecycleNewest+`}`); code != 200 || !strings.Contains(body, `"total":1`) || !strings.Contains(body, `"tag":"old"`) || !strings.Contains(body, `"newest":1`) {
		t.Errorf("deleted names counted as newest: %d %s", code, body)
	}
	if code, body := s.do(sbxA, "PUT", lifecyclePath, `{"revision":0,"document":`+lifecycleNewest+`}`); code != 200 {
		t.Fatalf("save: %d %s", code, body)
	}
	s.lifecycleDue()
	s.h.RunRegistryLifecycle(ctx)
	if !s.there(repo, "new") || s.there(repo, "old") {
		t.Fatal("keepNewest must keep only the newest live tag")
	}
}

func TestRegistryLifecycleFirstInventoryAcrossPolls(t *testing.T) {
	s := newSiteRegistry(t)
	ctx := t.Context()
	const repo = "pa/app"
	s.image(repo, "v000", "legacy")
	_, header, manifest := s.raw("GET", repo, "/v2/pa/app/manifests/v000", "", nil)
	for i := 1; i <= 250; i++ {
		s.manifest(repo, fmt.Sprintf("v%03d", i), header.Get("Content-Type"), []byte(manifest))
	}
	front := s.newLifecycleFront()
	// Stop just after the first 250 names commit. The next poll must not
	// give the last tag a later date just because of its name.
	s.front = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "HEAD" && strings.HasSuffix(r.URL.Path, "/v250") {
			w.WriteHeader(503)
			return
		}
		front.ServeHTTP(w, r)
	})
	s.measureRegistry(front)
	filter := pgdoc.M{"repository": repo, "firstSeen": true}
	if n, err := s.db.C("registry_tags").Count(ctx, filter); err != nil || n != 250 {
		t.Fatalf("checkpoint: %d tags, %v", n, err)
	}
	s.front = front
	s.h.SyncRegistryUsage(ctx)
	if dates, err := s.db.C("registry_tags").Distinct(ctx, "pushedAt", filter); err != nil || len(dates) != 1 {
		t.Errorf("first inventory dates: %v, %v", dates, err)
	}
	if code, body := s.do(sbxA, "POST", lifecyclePath+"/preview?limit=1", `{"document":`+lifecycleNewest+`}`); code != 200 || !strings.Contains(body, `"total":0`) || !strings.Contains(body, `"newest":251`) {
		t.Fatalf("split first-seen group: %d %s", code, body)
	}
}

func TestRegistryLifecycleExpiredList(t *testing.T) {
	s := newSiteRegistry(t)
	ctx := t.Context()
	const repo = "pa/app"
	digest, _, _ := s.image(repo, "old", "shared")
	s.retag(repo, digest, "new")
	front := s.lifecycleFront()
	if _, err := s.db.Pool.Exec(ctx, `UPDATE registry_tags SET doc=doc||jsonb_build_object('pushedAt',now()) WHERE id='reg/pa/app:new'`); err != nil {
		t.Fatal(err)
	}
	if code, body := s.do(sbxA, "PUT", lifecyclePath, `{"revision":0,"document":`+lifecycleNewest+`}`); code != 200 {
		t.Fatalf("save: %d %s", code, body)
	}
	s.lifecycleDue()
	s.front = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("check") {
			w.WriteHeader(503)
			return
		}
		front.ServeHTTP(w, r)
	})
	s.h.RunRegistryLifecycle(ctx)
	s.front = front
	if res, err := s.db.Pool.Exec(ctx, `UPDATE registry_lifecycle_runs SET doc=doc||jsonb_build_object('startedAt',now()-interval '25 hours') WHERE doc->>'status'='running'`); err != nil || res.RowsAffected() != 1 {
		t.Fatalf("age paused list: %v %v", res, err)
	}
	if code, body := s.do(sbxA, "DELETE", "/project/pa/registry/tags?repository=app&tag=new", ""); code != 200 {
		t.Fatalf("delete: %d %s", code, body)
	}
	s.h.RunRegistryLifecycle(ctx)
	var runs struct {
		Data []struct {
			Status string
			Total  int
		}
	}
	if code := s.get(sbxA, lifecyclePath+"/runs", &runs); code != 200 || len(runs.Data) != 2 || runs.Data[1].Status != "cancelled" || runs.Data[1].Total != 1 || runs.Data[0].Status != "finished" || runs.Data[0].Total != 0 || !s.there(repo, "old") {
		t.Fatalf("did not replan with old as the newest live tag: %d %+v", code, runs)
	}
}

func TestRegistryLifecycleHistoryChildPull(t *testing.T) {
	s := newSiteRegistry(t)
	ctx := t.Context()
	const repo = "pa/app"
	part, size, _ := s.image(repo, "", "child")
	s.index(repo, "index", map[string]int{part: size})
	s.lifecycleFront()
	pulled := time.Now().UTC()
	mustInsert(t, s.db, "registry_pulls", pgdoc.M{"_id": "reg/" + repo + "@" + part, "projectId": "pa", "serviceId": "reg", "repository": repo, "digest": part, "lastPulledAt": pulled})
	// No preview or tag list to warm the index cache before this age rule.
	if code, body := s.do(sbxA, "PUT", lifecyclePath, `{"revision":0,"document":`+lifecycleDraft+`}`); code != 200 {
		t.Fatalf("save: %d %s", code, body)
	}
	s.lifecycleDue()
	s.h.RunRegistryLifecycle(ctx)
	var runs struct{ Data []struct{ ID string } }
	if code := s.get(sbxA, lifecyclePath+"/runs", &runs); code != 200 || len(runs.Data) != 1 {
		t.Fatalf("runs: %d %+v", code, runs)
	}
	var detail struct {
		Data struct {
			Lines []struct {
				Tag, Status  string
				LastPulledAt time.Time
			}
		}
	}
	if code := s.get(sbxA, lifecyclePath+"/runs/"+runs.Data[0].ID, &detail); code != 200 || len(detail.Data.Lines) != 1 || detail.Data.Lines[0].Tag != "index" || detail.Data.Lines[0].Status != "deleted" || !detail.Data.Lines[0].LastPulledAt.Equal(pulled) {
		t.Fatalf("child pull in age run: %d %+v", code, detail)
	}
}

// The pull of a part is only shown in the history: a registry that cannot answer that read does not hold up the run.
func TestRegistryLifecycleHistoryReadFails(t *testing.T) {
	s := newSiteRegistry(t)
	ctx := t.Context()
	const repo = "pa/app"
	part, size, _ := s.image(repo, "", "child")
	s.index(repo, "index", map[string]int{part: size})
	front := s.lifecycleFront()
	mustInsert(t, s.db, "registry_pulls", pgdoc.M{"_id": "reg/" + repo + "@" + part, "projectId": "pa", "serviceId": "reg", "repository": repo, "digest": part, "lastPulledAt": time.Now().UTC()})
	if code, body := s.do(sbxA, "PUT", lifecyclePath, `{"revision":0,"document":`+lifecycleDraft+`}`); code != 200 {
		t.Fatalf("save: %d %s", code, body)
	}
	s.lifecycleDue()
	failed := false
	s.front = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/manifests/sha256:") {
			failed = true
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		front.ServeHTTP(w, r)
	})
	s.h.RunRegistryLifecycle(ctx)
	var runs struct {
		Data []struct {
			Status  string
			Deleted int
		}
	}
	if code := s.get(sbxA, lifecyclePath+"/runs", &runs); !failed || code != 200 || len(runs.Data) != 1 || runs.Data[0].Status != "finished" || runs.Data[0].Deleted != 1 {
		t.Fatalf("a failed read for the history: read tried %v, %d %+v", failed, code, runs)
	}
}

func TestRegistryLifecycleFrontRollback(t *testing.T) {
	s := newSiteRegistry(t)
	ctx := t.Context()
	s.image("pa/app", "v1", "release")
	front := s.lifecycleFront()
	if code, body := s.do(sbxA, "PUT", lifecyclePath, `{"revision":0,"document":`+lifecycleDraft+`}`); code != 200 {
		t.Fatalf("save: %d %s", code, body)
	}
	s.lifecycleDue()
	s.front = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			t.Fatal("sent a delete to a registry without checked removal")
		}
		w.WriteHeader(http.StatusNotFound)
	})
	s.h.RunRegistryLifecycle(ctx)
	if !s.there("pa/app", "v1") {
		t.Fatal("old front lost the release")
	}
	// The first activity-aware front ignores check=1 and resends the
	// same unacknowledged batch. Matching Seen alone is not enough.
	s.front = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			t.Fatal("sent a delete to a front without signature alias checks")
		}
		r.URL.RawQuery = ""
		front.ServeHTTP(w, r)
	})
	s.h.RunRegistryLifecycle(ctx)
	s.front = front
	s.h.RunRegistryLifecycle(ctx)
	if s.there("pa/app", "v1") {
		t.Fatal("did not resume after recovery")
	}
}

// The deletion of the project begins while a save of its rules waits: nothing is written for a project that is going.
func TestRegistryLifecycleSaveOnAProjectBeingDeleted(t *testing.T) {
	f := newRegFixture(t)
	type answer struct {
		code int
		body string
	}
	saved := make(chan answer, 1)
	if err := f.db.WithTx(t.Context(), func(ctx context.Context) error {
		if err := f.db.LockXact(ctx, "registry:pa"); err != nil {
			return err
		}
		go func() {
			code, body := f.do(sbxA, "PUT", lifecyclePath, `{"revision":0,"document":`+lifecycleDraft+`}`)
			saved <- answer{code, body}
		}()
		if err := untilOneWaits(f.db, func() bool { return len(saved) > 0 }); err != nil {
			return err
		}
		_, err := f.db.C("project").SetByID(ctx, "pa", pgdoc.M{"status": project.StatusDeleteInProgress}, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := <-saved; got.code != http.StatusNotFound {
		t.Errorf("saved: %d %s", got.code, got.body)
	}
	if n, err := f.db.C("registry_lifecycle").Count(t.Context(), pgdoc.M{}); err != nil || n != 0 {
		t.Errorf("%d rules kept, %v", n, err)
	}
}
