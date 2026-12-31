//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// sbxSites is newPauseFixture with a second place for sandboxes: the provider sbx (Proxmox pve, cluster a) that every
// project of the fixture is on, and sbx2 (Proxmox pve2, cluster b, a bucket of its own), to which attach adds project pa.
type sbxSites struct {
	*sbxFixture
	a, b     *pauseCluster
	bucketB  *s3Bucket
	key      string // pa's, from before the attach
	downSite string // the provider whose cluster cannot be reached
}

func newSbxSites(t *testing.T) *sbxSites {
	t.Helper()
	f, pc, key, _ := newPauseFixture(t)
	ctx := context.Background()
	s := &sbxSites{sbxFixture: f, a: pc, key: key, bucketB: &s3Bucket{objects: map[string][]byte{}}}
	s.b = &pauseCluster{sbxCluster: newSbxCluster(), pods: map[string]map[string]any{}}
	s.b.autoReady = true
	f.h.SetSandbox(func(es *externalservice.ExternalService) (*sandbox.Service, error) {
		if es.ID == s.downSite {
			return nil, errors.New("no route to the cluster")
		}
		return sandbox.NewWithAPI(map[string]*pauseCluster{"sbx": s.a, "sbx2": s.b}[es.ID], es.SandboxConfig(), es.ID), nil
	})
	s3 := httptest.NewServer(s.bucketB)
	t.Cleanup(s3.Close)
	mustInsert(t, f.db, "externalService", pgdoc.M{"_id": "sbx2", "name": "sbx2", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "sandbox", "region": "az2", "sandbox": pgdoc.M{"envd": true, "domain": "sbx2.example.org", "proxmoxServiceId": "pve2",
			"templateRegistry": "192.0.2.226/t", "buildStorage": pgdoc.M{"endpoint": s3.URL, "bucket": "b", "region": "us-east-1"},
			"templates": pgdoc.M{"base": pgdoc.M{"image": "base:1", "cpu": 1, "memoryGiB": 1}}}},
		"secret": pgdoc.M{"buildStorageAccessKey": "a", "buildStorageSecretKey": "s", "proxyWakeToken": "wake-secret"}})
	if _, err := f.db.C("externalService").SetByID(ctx, "sbx", pgdoc.M{"config.sandbox.proxmoxServiceId": "pve"}, nil); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"pve", "pve2"} {
		mustInsert(t, f.db, "externalService", pgdoc.M{"_id": id, "name": id, "type": externalservice.TypeCloud, "status": externalservice.StatusPublic, "config": pgdoc.M{"provider": "proxmox", "region": id}})
		if _, err := f.db.C("project").PushToArray(ctx, pgdoc.M{"_id": "pa"}, "services", pgdoc.M{"serviceId": id, "provider": "proxmox", "region": id}); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func (s *sbxSites) attach() error {
	es, err := s.es.Get(context.Background(), "sbx2")
	if err != nil {
		s.t.Fatal(err)
	}
	_, err = s.h.AttachByOperator(context.Background(), "pa", es)
	return err
}

// old takes the provider out of every key and template of the project, as a release without the field leaves them.
func (s *sbxSites) old() {
	s.t.Helper()
	for _, c := range []string{"sandbox_api_keys", "sandbox_templates"} {
		if _, err := s.db.C(c).SetFields(context.Background(), pgdoc.M{"projectId": "pa"}, nil, []string{"serviceId"}); err != nil {
			s.t.Fatal(err)
		}
	}
}

// on lists the providers that the records of the project in a table name ("" = none), sorted.
func (s *sbxSites) on(table string) string {
	s.t.Helper()
	var rows []struct{ ServiceID string }
	if err := s.db.C(table).Find(context.Background(), pgdoc.M{"projectId": "pa"}, &rows); err != nil {
		s.t.Fatal(err)
	}
	var out []string
	for _, r := range rows {
		out = append(out, r.ServiceID)
	}
	slices.Sort(out)
	return strings.Join(out, ",")
}

func (s *sbxSites) status(service, status string) {
	s.t.Helper()
	if _, err := s.db.C("externalService").SetByID(context.Background(), service, pgdoc.M{"status": status}, nil); err != nil {
		s.t.Fatal(err)
	}
}

// want makes a request and checks its status and a part of its answer, which it returns.
func (s *sbxSites) want(what string, status int, part string) func(int, string) string {
	return func(code int, body string) string {
		s.t.Helper()
		if code != status || !strings.Contains(body, part) {
			s.t.Fatalf("%s: %d %s, want %d with %q", what, code, body, status, part)
		}
		return body
	}
}

func field(t *testing.T, body, name string) string {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	if d, ok := out["data"].(map[string]any); ok {
		out = d
	}
	v, _ := out[name].(string)
	if v == "" {
		t.Fatalf("no %s in %s", name, body)
	}
	return v
}

// between makes a request and runs change after the request has read its key or template and before it reads the project:
// it waits there for a lock on the table.
func (s *sbxSites) between(change func(), request func() (int, string)) (code int, body string) {
	s.t.Helper()
	ctx := context.Background()
	tx, err := s.db.Pool.Begin(ctx)
	if err != nil {
		s.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `LOCK TABLE project IN ACCESS EXCLUSIVE MODE`); err != nil {
		s.t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); code, body = request() }()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var waits bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE NOT granted AND relation = 'project'::regclass)`).Scan(&waits); err != nil {
			s.t.Fatal(err)
		}
		if waits {
			break
		}
		if time.Now().After(deadline) {
			s.t.Fatal("the request never read the project")
		}
	}
	change()
	if err := tx.Rollback(ctx); err != nil {
		s.t.Fatal(err)
	}
	<-done
	return code, body
}

func (s *sbxSites) envd(service string, on bool) {
	s.t.Helper()
	if _, err := s.db.C("externalService").SetByID(context.Background(), service, pgdoc.M{"config.sandbox.envd": on}, nil); err != nil {
		s.t.Fatal(err)
	}
}

// uploadURL is where the context of a template's build goes.
func (s *sbxSites) uploadURL(key, template string) string {
	s.t.Helper()
	at, err := url.Parse(field(s.t, s.want("upload URL", 201, "")(s.e2b(key, "GET", "/templates/"+template+"/files/0123456789abcdef", "")), "url"))
	if err != nil {
		s.t.Fatal(err)
	}
	return at.RequestURI()
}

func TestSandboxLocationCounts(t *testing.T) {
	s := newSbxSites(t)
	if err := s.attach(); err != nil {
		t.Fatal(err)
	}
	for id, data := range map[string]pgdoc.M{
		"active": {"status": "RUNNING"},
		"ended":  {"status": "DELETED"},
		"build":  {"status": "RUNNING", "kind": "build"},
	} {
		mustInsert(t, s.db, "cloudResource", pgdoc.M{"projectId": "pa", "serviceId": "sbx2", "externalId": id, "type": cloud.TypeSandbox, "data": data})
	}
	body := s.want("location counts", 200, "pve2")(s.do(sbxA, "GET", "/project/pa/resource-types", ""))
	var places struct {
		Data []struct {
			Location string
			Counts   map[string]int
		}
	}
	if err := json.Unmarshal([]byte(body), &places); err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, place := range places.Data {
		counts[place.Location] = place.Counts[cloud.TypeSandbox]
	}
	if counts["pve"] != 0 || counts["pve2"] != 1 {
		t.Fatalf("only the active sandbox should count: %v", counts)
	}
	if rows, err := s.rows.FindByProjectAndService(t.Context(), "pa", "sbx2"); err != nil || len(rows) != 3 {
		t.Fatalf("billing read: %d rows, want 3: %v", len(rows), err)
	}
}

const sbxCreateBase = `{"templateID":"base","timeout":300}`

// An API key starts sandboxes where it was made, and nowhere else when that place is switched off; one from before the
// field stays where it worked when its project gets a second place, and the attach waits until that is written.
func TestSandboxKeyStaysInItsLocation(t *testing.T) {
	s := newSbxSites(t)
	ctx := context.Background()

	// One provider: an old key works before anything is written, and the start of the API writes where it is, once.
	s.old()
	s.want("old key, one provider", 201, `"domain":"sbx.example.org"`)(s.e2b(s.key, "POST", "/sandboxes", sbxCreateBase))
	up, _ := requestBuild(t, s.sbxFixture, s.key, "up")
	at := s.uploadURL(s.key, up)
	s.old()
	s.want("upload of an old template, one provider", 200, "")(s.do("", "PUT", at, "tar"))
	s.want("the URL of one context for another", 403, "invalid upload URL")(s.do("", "PUT", strings.Replace(at, "0123456789abcdef", "fedcba9876543210", 1), "tar"))
	for range 2 {
		if err := s.h.StampSandboxRecords(ctx); err != nil {
			t.Fatal(err)
		}
		if got := s.on("sandbox_api_keys"); got != "sbx" {
			t.Fatalf("the key is on %q", got)
		}
	}

	// The attach writes it as well, for what an API of the older release made meanwhile, also while the provider is
	// switched off, and without it the project does not get the second one.
	s.old()
	if _, err := s.db.Pool.Exec(ctx, `CREATE FUNCTION no() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'read only'; END $$;
		CREATE TRIGGER no BEFORE UPDATE ON sandbox_api_keys FOR EACH ROW EXECUTE FUNCTION no()`); err != nil {
		t.Fatal(err)
	}
	if err := s.attach(); err == nil || !strings.Contains(err.Error(), "read only") {
		t.Fatalf("attached although the old key does not say where it is: %v", err)
	}
	p, err := s.projs.FindByID(ctx, "pa")
	if err != nil || p.HasService("sbx2") || len(s.b.ns) != 0 {
		t.Fatalf("a refused attach left something: %v, namespaces %v, %v", p.ServiceIDs(), s.b.ns, err)
	}
	if _, err := s.db.Pool.Exec(ctx, `DROP TRIGGER no ON sandbox_api_keys`); err != nil {
		t.Fatal(err)
	}
	s.status("sbx", externalservice.StatusDisabled)
	if err := s.attach(); err != nil {
		t.Fatal(err)
	}
	s.status("sbx", externalservice.StatusPublic)
	if got := s.on("sandbox_api_keys"); got != "sbx" {
		t.Fatalf("the key is on %q", got)
	}

	// A key that an older replica made after the attach is given its place by its first call, not by the job.
	s.old()
	s.want("late key", 201, `"domain":"sbx.example.org"`)(s.e2b(s.key, "POST", "/sandboxes", sbxCreateBase))
	if got := s.on("sandbox_api_keys"); got != "sbx" {
		t.Fatalf("the key is on %q", got)
	}

	// With two places a new key, and a sandbox of the native API, has to say which.
	keys, native := "/project/pa/sandbox-api-keys", `{"type":"SANDBOX","data":{"template":"base"}}`
	s.want("key without a place", 400, "sbx, sbx2")(s.do(sbxA, "POST", keys, `{}`))
	s.want("key for a service of another kind", 400, "sbx, sbx2")(s.do(sbxA, "POST", keys+"?serviceId=pve2", `{}`))
	s.want("key for a service that is not the project's", 400, "not attached")(s.do(sbxA, "POST", keys+"?serviceId=other", `{}`))
	key2 := field(t, s.want("key in b", 200, `"serviceId":"sbx2"`)(s.do(sbxA, "POST", keys+"?serviceId=sbx2", `{}`)), "key")
	s.want("the list says where", 200, `"serviceId":"sbx2"`)(s.do(sbxA, "GET", keys, ""))
	for at, own := range map[string]string{"pve": "sbx", "pve2": "sbx2"} {
		body := s.want("keys at "+at, 200, `"serviceId":"`+own+`"`)(s.do(sbxA, "GET", keys+"?location="+at, ""))
		if strings.Count(body, `"serviceId"`) != 1 {
			t.Errorf("keys at %s: %s", at, body)
		}
	}
	s.want("unknown key location", 400, "location")(s.do(sbxA, "GET", keys+"?location=other", ""))
	s.want("sandbox without a place", 400, "sbx, sbx2")(s.do(sbxA, "POST", "/project/pa/cloud", native))
	before := s.b.count()
	s.want("sandbox in b", 200, `"serviceId":"sbx2"`)(s.do(sbxA, "POST", "/project/pa/cloud?serviceId=sbx2", native))
	id2 := field(t, s.want("key of b", 201, `"domain":"sbx2.example.org"`)(s.e2b(key2, "POST", "/sandboxes", sbxCreateBase)), "sandboxID")
	if got := s.b.count(); got != before+2 {
		t.Fatalf("%d sandboxes in b, want %d", got, before+2)
	}
	s.want("a sandbox of b with the key of a", 404, "")(s.e2b(s.key, "GET", "/sandboxes/"+id2, ""))

	// a is switched off: nothing of it starts in b.
	s.status("sbx", externalservice.StatusDisabled)
	before = s.b.count()
	s.want("key of a, switched off", 503, "")(s.e2b(s.key, "POST", "/sandboxes", sbxCreateBase))
	s.want("no place named, a switched off", 400, "sbx, sbx2")(s.do(sbxA, "POST", "/project/pa/cloud", native))
	s.want("the key of a still reads", 200, "")(s.e2b(s.key, "GET", "/sandboxes", ""))
	if got := s.b.count(); got != before {
		t.Fatalf("%d sandboxes in b, want %d: something of a started there", got, before)
	}
	s.want("key of b", 201, "")(s.e2b(key2, "POST", "/sandboxes", sbxCreateBase))

	// A key whose provider the project is no longer on is refused as well.
	if _, err := s.db.C("project").PullFromArray(ctx, pgdoc.M{"_id": "pa"}, "services", pgdoc.M{"serviceId": "sbx"}); err != nil {
		t.Fatal(err)
	}
	s.want("key of a provider that is gone", 503, "")(s.e2b(s.key, "GET", "/sandboxes", ""))
}

// A request that read a key or a template just before the attach wrote the provider into it, and the project after it, goes
// by what is written: the first place is switched off, and nothing goes to the second.
func TestSandboxRecordReadBeforeItsLocationWasWritten(t *testing.T) {
	s := newSbxSites(t)
	ctx := context.Background()
	app, _ := requestBuild(t, s.sbxFixture, s.key, "app")
	at := s.uploadURL(s.key, app)
	if err := s.attach(); err != nil {
		t.Fatal(err)
	}
	written := func() {
		for _, c := range []string{"sandbox_api_keys", "sandbox_templates"} {
			if _, err := s.db.C(c).SetFields(ctx, pgdoc.M{"projectId": "pa"}, pgdoc.M{"serviceId": "sbx"}, nil); err != nil {
				t.Fatal(err)
			}
		}
		s.status("sbx", externalservice.StatusDisabled)
	}
	before := s.b.count()
	s.old()
	s.want("create", 503, "")(s.between(written, func() (int, string) { return s.e2b(s.key, "POST", "/sandboxes", sbxCreateBase) }))
	s.status("sbx", externalservice.StatusPublic)
	s.old()
	s.want("upload", 503, "")(s.between(written, func() (int, string) { return s.do("", "PUT", at, "tar") }))
	if got := s.b.count(); got != before || len(s.bucketB.objects) != 0 {
		t.Fatalf("b has %d sandboxes, want %d, and the uploads %v", got, before, s.bucketB.objects)
	}
}

// Templates, their uploads and builds, and snapshots are one place's: seen, changed and deleted only there.
func TestSandboxTemplatesStayInTheirLocation(t *testing.T) {
	s := newSbxSites(t)
	ctx := context.Background()
	app1, _ := requestBuild(t, s.sbxFixture, s.key, "app")
	console := "/project/pa/sandbox-templates"
	s.envd("sbx", false)
	s.want("the only place has no templates", 503, "does not offer")(s.do(sbxA, "GET", console, ""))
	s.envd("sbx", true)
	s.old()
	s.want("the only place, named", 200, app1)(s.do(sbxA, "GET", console+"?serviceId=sbx", ""))
	s.want("a service that is not the project's", 400, "not attached")(s.do(sbxA, "GET", console+"?serviceId=sbx2", ""))
	if err := s.attach(); err != nil {
		t.Fatal(err)
	}
	if got := s.on("sandbox_templates"); got != "sbx" {
		t.Fatalf("the template is on %q", got)
	}
	key2 := field(t, s.want("key", 200, "")(s.do(sbxA, "POST", "/project/pa/sandbox-api-keys?serviceId=sbx2", `{}`)), "key")

	// The same name in both places is two templates.
	app2, build2 := requestBuild(t, s.sbxFixture, key2, "app")
	if app1 == app2 || s.on("sandbox_templates") != "sbx,sbx2" {
		t.Fatalf("templates %s and %s on %s", app1, app2, s.on("sandbox_templates"))
	}
	for _, x := range []struct{ key, own, other string }{{s.key, app1, app2}, {key2, app2, app1}} {
		if body := s.want("list", 200, x.own)(s.e2b(x.key, "GET", "/templates", "")); strings.Contains(body, x.other) {
			t.Fatalf("a template of the other place in %s", body)
		}
		s.want("by name", 200, x.own)(s.e2b(x.key, "GET", "/templates/app", ""))
		s.want("the other one's id", 404, "")(s.e2b(x.key, "GET", "/templates/"+x.other, ""))
		s.want("delete the other one", 404, "")(s.e2b(x.key, "DELETE", "/templates/"+x.other, ""))
	}

	// The upload has no key: the template says into which bucket. Its build runs in its own cluster.
	s.want("upload", 200, "")(s.do("", "PUT", s.uploadURL(key2, app2), "tar"))
	if _, ok := s.bucketB.objects["/b/pa/"+app2+"/0123456789abcdef.tar"]; !ok {
		t.Fatalf("the context is not in b's bucket: %v", s.bucketB.objects)
	}
	s.want("build", 202, "")(s.e2b(key2, "POST", "/v2/templates/"+app2+"/builds/"+build2, `{"fromImage":"docker.io/library/alpine:3.20","steps":[]}`))
	if len(s.a.pods) != 0 || len(s.b.pods) != 1 {
		t.Fatalf("%d build pods in a, %d in b", len(s.a.pods), len(s.b.pods))
	}
	// Nobody polls: the job records the build of b's cluster.
	s.h.SyncSandboxBuilds(ctx)
	s.want("the job reads b's cluster", 200, `"buildStatus":"ready"`)(s.e2b(key2, "GET", "/templates/"+app2, ""))
	s.want("start from it", 201, "")(s.e2b(key2, "POST", "/sandboxes", `{"templateID":"app","timeout":300}`))
	s.want("a's has no build", 400, "no ready build")(s.e2b(s.key, "POST", "/sandboxes", `{"templateID":"app","timeout":300}`))

	// A snapshot is where its sandbox is.
	id := field(t, s.want("create", 201, "")(s.e2b(key2, "POST", "/sandboxes", sbxCreateBase)), "sandboxID")
	snap := field(t, s.want("snapshot", 201, "")(s.e2b(key2, "POST", "/sandboxes/"+id+"/snapshots", `{"name":"snap"}`)), "snapshotID")
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if cr, _ := s.rows.FindByServiceIDAndExternalID(ctx, "sbx2", snap); cr != nil && cr.Type == cloud.TypeSandboxSnapshot {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the snapshot is not billed in b")
		}
	}
	s.want("snapshots of b", 200, snap)(s.e2b(key2, "GET", "/snapshots", ""))
	if _, body := s.e2b(s.key, "GET", "/snapshots", ""); strings.Contains(body, snap) {
		t.Fatalf("b's snapshot with the key of a: %s", body)
	}
	// Nor does a key of b see or end a paused sandbox of a.
	mustInsert(t, s.db, "sandbox_paused", pgdoc.M{"_id": "sbx-0123456789abcdef", "projectId": "pa", "serviceId": "sbx", "saved": pgdoc.M{}})
	if _, body := s.e2b(key2, "GET", "/sandboxes", ""); strings.Contains(body, "sbx-0123456789abcdef") {
		t.Fatalf("a's paused sandbox with the key of b: %s", body)
	}
	s.want("paused in a, key of b", 404, "")(s.e2b(key2, "DELETE", "/sandboxes/sbx-0123456789abcdef", ""))
	s.want("paused in a, key of a", 200, "sbx-0123456789abcdef")(s.e2b(s.key, "GET", "/sandboxes", ""))

	// One paused in b wakes there: the token of b's proxy is accepted, and the wake gets as far as the hold on resumes.
	mustInsert(t, s.db, "sandbox_paused", pgdoc.M{"_id": "sbx-fedcba9876543210", "projectId": "pa", "serviceId": "sbx2",
		"saved": pgdoc.M{"metadata": pgdoc.M{"annotations": pgdoc.M{sandbox.AnnotationAutoResume: "true"}}}})
	s.want("wake in b", 403, sandbox.ErrManagedSavedStartHeld.Error())(s.wake("sbx-fedcba9876543210", `{"port":8000}`))

	// The console: all, or one location's; what is done with a template runs where it is.
	lists := func(query string, ids ...string) {
		t.Helper()
		body := s.want("list"+query, 200, "")(s.do(sbxA, "GET", console+query, ""))
		for _, id := range []string{app1, app2} {
			if strings.Contains(body, id) != slices.Contains(ids, id) {
				t.Errorf("list%s: want %v, got %s", query, ids, body)
			}
		}
	}
	lists("", app1, app2)
	lists("?location=pve", app1)
	lists("?location=pve2", app2)
	lists("?serviceId=sbx", app1)
	lists("?serviceId=sbx2", app2)
	lists("?serviceId=pve2", app1, app2) // of another kind: it says nothing here
	lists("?serviceId=sbx2&location=pve")
	s.want("list of a service that is not the project's", 400, "not attached")(s.do(sbxA, "GET", console+"?serviceId=other", ""))
	s.want("unknown location", 400, "location")(s.do(sbxA, "GET", console+"?location=sbx", ""))
	s.want("empty location", 400, "location")(s.do(sbxA, "GET", console+"?location=", ""))
	s.status("sbx2", externalservice.StatusDisabled) // nobody loses sight of what is in a place that is switched off
	lists("?location=pve", app1, app2)
	s.status("sbx2", externalservice.StatusPublic)
	s.envd("sbx", false) // a place without templates of its own does not take away the other's
	lists("", app1, app2)
	lists("?location=pve2", app2)
	lists("?serviceId=sbx2", app2)
	s.want("the list of the place without templates", 503, "does not offer")(s.do(sbxA, "GET", console+"?location=pve", ""))
	s.want("the list of the service without templates", 503, "does not offer")(s.do(sbxA, "GET", console+"?serviceId=sbx", ""))
	s.envd("sbx", true)
	s.want("capabilities of no place", 400, "sbx, sbx2")(s.do(sbxA, "GET", console+"/capabilities", ""))
	s.want("capabilities", 200, "")(s.do(sbxA, "GET", console+"/capabilities?serviceId=sbx2", ""))
	s.want("a name of two", 400, "sbx, sbx2")(s.do(sbxA, "DELETE", console+"/app", ""))
	s.want("no such template", 404, "")(s.do(sbxA, "DELETE", console+"/nothing", ""))
	s.want("alias by id", 200, "second")(s.do(sbxA, "POST", console+"/"+app2+"/aliases", `{"aliases":["second"]}`))
	s.want("the alias is b's", 404, "")(s.e2b(s.key, "GET", "/templates/aliases/second", ""))

	// The service that a request names is the only one it touches: a DELETE sent twice does not take a's after b's.
	s.want("a's id, b named", 404, "")(s.do(sbxA, "DELETE", console+"/"+app1+"?serviceId=sbx2", ""))
	s.want("delete b's", 200, "")(s.do(sbxA, "DELETE", console+"/app?serviceId=sbx2", ""))
	s.want("delete b's again", 404, "")(s.do(sbxA, "DELETE", console+"/app?serviceId=sbx2", ""))
	s.want("a's is there", 200, app1)(s.e2b(s.key, "GET", "/templates/app", ""))

	// The limit on templates is each place's.
	for i := range 20 {
		mustInsert(t, s.db, "sandbox_templates", pgdoc.M{"_id": fmt.Sprintf("full%d", i), "projectId": "pa", "serviceId": "sbx2", "name": fmt.Sprintf("full%d", i)})
	}
	s.want("b is full", 429, "in one sandbox location")(s.e2b(key2, "POST", "/v3/templates", `{"name":"more"}`))
	s.want("a is not", 202, "")(s.e2b(s.key, "POST", "/v3/templates", `{"name":"more"}`))
	if _, err := s.db.C("sandbox_templates").DeleteMany(ctx, pgdoc.M{"name": pgdoc.M{"$regex": "^(full|more)"}}); err != nil {
		t.Fatal(err)
	}

	// A record of the older release that still ran is a's for the first one that looks, also when that is b.
	mustInsert(t, s.db, "sandbox_templates", pgdoc.M{"_id": "late", "projectId": "pa", "name": "late"})
	s.want("late, key of b", 404, "")(s.e2b(key2, "GET", "/templates/late", ""))
	s.want("late, key of a", 200, "late")(s.e2b(s.key, "GET", "/templates/late", ""))
	// One that is written just after the look (here: the provider does not stay in it) is nobody's until the next one.
	if _, err := s.db.Pool.Exec(ctx, `CREATE FUNCTION again() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN OLD; END $$;
		CREATE TRIGGER again BEFORE UPDATE ON sandbox_templates FOR EACH ROW WHEN (OLD.id = 'again') EXECUTE FUNCTION again()`); err != nil {
		t.Fatal(err)
	}
	mustInsert(t, s.db, "sandbox_templates", pgdoc.M{"_id": "again", "projectId": "pa", "name": "again"})
	s.want("just written, key of b", 404, "")(s.e2b(key2, "GET", "/templates/again", ""))
	mustInsert(t, s.db, "sandbox_templates", pgdoc.M{"_id": "later", "projectId": "pa", "name": "later"})
	s.h.SyncSandboxBuilds(ctx)
	var later struct{ ServiceID string }
	if _, err := s.db.C("sandbox_templates").Get(ctx, "later", &later); err != nil || later.ServiceID != "sbx" {
		t.Fatalf("after the job: %+v %v", later, err)
	}
	if _, err := s.db.C("sandbox_templates").DeleteByID(ctx, "later"); err != nil {
		t.Fatal(err)
	}

	// The project goes while a's cluster is down: b removes its own and leaves a's to a, also one that an older replica
	// saved without its provider.
	if _, err := s.db.C("sandbox_templates").SetByID(ctx, app1, nil, []string{"serviceId"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"pve", "pve2"} { // no Proxmox client here
		if _, err := s.db.C("project").PullFromArray(ctx, pgdoc.M{"_id": "pa"}, "services", pgdoc.M{"serviceId": id}); err != nil {
			t.Fatal(err)
		}
	}
	s.downSite = "sbx"
	if err := s.h.TeardownProject(ctx, "pa"); err == nil {
		t.Fatal("the teardown claims to be done with a down")
	}
	if got := s.on("sandbox_templates"); got != ",sbx,sbx" {
		t.Fatalf("left after b's teardown: %q", got)
	}
	if _, err := s.db.Pool.Exec(ctx, `DROP TRIGGER again ON sandbox_templates`); err != nil {
		t.Fatal(err)
	}
	s.downSite = ""
	if err := s.h.TeardownProject(ctx, "pa"); err != nil {
		t.Fatal(err)
	}
	if got := s.on("sandbox_templates"); got != "" {
		t.Fatalf("left: %q", got)
	}
}
