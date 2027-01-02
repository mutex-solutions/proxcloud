//go:build integration

package integration

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/cephcred"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/syncjob"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// cutKube is a database cluster with one clock for its marker Secrets, which lists every Application of a provider.
type cutKube struct {
	*sweepKube
	made time.Time
}

func (k *cutKube) ListSecrets(ctx context.Context, ns, selector string) ([]map[string]any, error) {
	out, err := k.sweepKube.ListSecrets(ctx, ns, selector)
	for _, secret := range out {
		secret["metadata"].(map[string]any)["creationTimestamp"] = k.made.UTC().Format(time.RFC3339)
	}
	return out, err
}

func (k *cutKube) ListApplications(ctx context.Context, ns, selector string) ([]map[string]any, error) {
	if strings.Contains(selector, dbaas.LabelProject+"=") {
		return k.sweepKube.ListApplications(ctx, ns, selector)
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	var out []map[string]any
	for _, app := range k.apps {
		out = append(out, app)
	}
	return out, nil
}

// cutDatabaseRig is project pa on one database provider.
func cutDatabaseRig(t *testing.T) (*sbxFixture, *cutKube) {
	t.Helper()
	f := newSbxFixture(t, nil)
	kube := &cutKube{sweepKube: newSweepKube("pa"), made: time.Now().Add(-time.Hour)}
	kube.apps = map[string]map[string]any{}
	f.h.SetDbaas(func(es *externalservice.ExternalService) (*dbaas.Service, error) {
		s := dbaas.NewWithAPI(kube, es.DbaasConfig(), es.ID)
		s.SetCleanupStore(f.rows)
		return s, nil
	})
	mustInsert(t, f.db, "externalService", pgdoc.M{"_id": "db", "name": "db", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "dbaas", "region": "r1", "argocd": pgdoc.M{"namespace": "argocd", "chartVersion": "0.6.0"},
			"database": pgdoc.M{"engines": pgdoc.M{"postgresql": pgdoc.M{"versions": []any{"18"}, "replicas": []any{1}}}}}})
	f.setProject(pgdoc.M{"services": []pgdoc.M{{"serviceId": "db", "provider": "dbaas", "region": "r1"}}})
	return f, kube
}

func (f *sbxFixture) setProject(doc pgdoc.M) {
	f.t.Helper()
	if _, err := f.db.C("project").SetByID(context.Background(), "pa", doc, nil); err != nil {
		f.t.Fatal(err)
	}
}

// status is the project's as it is stored.
func (f *sbxFixture) status() string {
	f.t.Helper()
	p, err := f.projs.FindByID(context.Background(), "pa")
	if err != nil || p == nil {
		f.t.Fatal(p, err)
	}
	return p.Status
}

// doUntil is do for a caller that can hang up.
func (f *sbxFixture) doUntil(ctx context.Context, method, path, body string) (int, string) {
	req := httptest.NewRequestWithContext(httpx.WithRC(ctx, &httpx.RequestContext{Sub: sbxA}), method, path, strings.NewReader(body))
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

const cutCreate = `{"type":"DATABASE_CLUSTER","data":{"name":"orders","engine":"postgresql","version":"18","replicas":1,"cpu":1,"memoryGiB":2,"storageGiB":10}}`

// running names the databases on the cluster.
func (k *cutKube) running() (ids []string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for id := range k.apps {
		ids = append(ids, id)
	}
	return ids
}

// A database is on the cluster with its row or not at all: a caller that hangs up does not cut the create, and a row that
// cannot be written takes the database along.
func TestDatabaseCreateEndsWithItsRow(t *testing.T) {
	f, kube := cutDatabaseRig(t)
	ctx, hangUp := context.WithCancel(t.Context())
	defer hangUp()
	kube.onApply = hangUp
	if code, body := f.doUntil(ctx, http.MethodPost, "/project/pa/cloud?serviceId=db", cutCreate); code != http.StatusOK {
		t.Errorf("the caller hung up: %d %s", code, body)
	}
	ids := kube.running()
	if len(ids) != 1 {
		t.Fatalf("on the cluster: %v", ids)
	}
	if row, err := f.rows.FindByServiceIDAndExternalID(t.Context(), "db", ids[0]); err != nil || row == nil {
		t.Errorf("the database has no row: %v", err)
	}

	rename := func(from, to string) {
		if _, err := f.db.Pool.Exec(context.Background(), `ALTER TABLE "`+from+`" RENAME TO "`+to+`"`); err != nil {
			t.Error(err)
		}
	}
	kube.onApply = func() { rename("cloudResource", "away") }
	code, body := f.do(sbxA, http.MethodPost, "/project/pa/cloud?serviceId=db", cutCreate)
	rename("away", "cloudResource")
	if left := kube.running(); code < 500 || !slices.Equal(left, ids) {
		t.Errorf("no row could be written: %d %s, on the cluster %v, want only %v", code, body, left, ids)
	}
}

// A create that was cut after it applied its Application has no row, and the deletion of its project deletes it all the same.
func TestTeardownFindsADatabaseWithoutItsRow(t *testing.T) {
	f, kube := cutDatabaseRig(t)
	if code, body := f.do(sbxA, http.MethodPost, "/project/pa/cloud?serviceId=db", cutCreate); code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	id := kube.running()[0]
	kube.synced(id)
	if _, err := f.db.C("cloudResource").DeleteMany(t.Context(), pgdoc.M{"externalId": id}); err != nil {
		t.Fatal(err)
	}
	f.setProject(pgdoc.M{"status": project.StatusDeleteInProgress})

	// The row cannot be made while the cluster does not say what the database is, and the project does not end without it.
	kube.change(func() { kube.lbDown = id })
	if err := f.h.TeardownProject(t.Context(), "pa"); err == nil || f.status() != project.StatusDeleteInProgress || len(kube.running()) != 1 {
		t.Fatalf("a database that could not be read: %v, project %s, on the cluster %v", err, f.status(), kube.running())
	}
	if p, err := f.projs.FindByID(t.Context(), "pa"); err != nil || !strings.Contains(p.ProvisionFailures["db"].Message, id) {
		t.Errorf("the operator does not read which database it is: %+v, %v", p.ProvisionFailures, err)
	}
	kube.change(func() { kube.lbDown = "" })
	for range 3 {
		if err := f.h.TeardownProject(t.Context(), "pa"); err == nil {
			break
		}
	}
	if f.status() != project.StatusDeleted || len(kube.running()) != 0 {
		t.Fatalf("project %s, on the cluster %v", f.status(), kube.running())
	}
}

// liveClusters is a management cluster that lists the Applications it holds.
type liveClusters struct{ *cascadeKube }

func (k liveClusters) ListApplications(ctx context.Context, ns, _ string) ([]map[string]any, error) {
	var out []map[string]any
	for _, id := range []string{"pc-c-a"} {
		if app, err := k.GetApplication(ctx, ns, id); err != nil {
			return nil, err
		} else if app != nil {
			out = append(out, app)
		}
	}
	return out, nil
}

func TestTeardownFindsAClusterWithoutItsRow(t *testing.T) {
	f := newSbxFixture(t, nil)
	kube := liveClusters{&cascadeKube{apps: map[string]bool{"pc-c-a": false}, markers: map[string]bool{}, machines: map[string]bool{}}}
	f.h.SetKamaji(func(es *externalservice.ExternalService) (*kamaji.Service, error) {
		return kamaji.NewWithAPI(kube, es.KamajiConfig(), es.ID), nil
	})
	mustInsert(t, f.db, "externalService", pgdoc.M{"_id": "k8s", "name": "k8s", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "kamaji", "region": "r1"}})
	mustInsert(t, f.db, "project", pgdoc.M{"_id": "p1", "name": "p1", "status": project.StatusDeleteInProgress,
		"services": []pgdoc.M{{"serviceId": "k8s", "provider": "kamaji", "region": "r1"}}})
	err := f.h.TeardownProject(t.Context(), "p1")
	p, ferr := f.projs.FindByID(t.Context(), "p1")
	if ferr != nil || p == nil {
		t.Fatal(p, ferr)
	}
	if err == nil || p.Status != project.StatusDeleteInProgress || !kube.apps["pc-c-a"] {
		t.Fatalf("project %s, %v, cluster deleted %t", p.Status, err, kube.apps["pc-c-a"])
	}
	kube.mu.Lock()
	delete(kube.apps, "pc-c-a")
	kube.mu.Unlock()
	if err := f.h.TeardownProject(t.Context(), "p1"); err != nil {
		t.Fatalf("after the cluster is gone: %v", err)
	}
}

// What an earlier deletion left running is named to the operator, and nothing is done to it.
func TestSweepNamesWhatRunsForADeletedProject(t *testing.T) {
	f, kube := cutDatabaseRig(t)
	if code, body := f.do(sbxA, http.MethodPost, "/project/pa/cloud?serviceId=db", cutCreate); code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	id := kube.running()[0]
	var logs bytes.Buffer
	job := syncjob.New(f.projs, f.es, f.rows, slog.New(slog.NewTextHandler(&logs, nil))).WithDbaasFactory(func(es *externalservice.ExternalService) (*dbaas.Service, error) {
		return dbaas.NewWithAPI(kube, es.DbaasConfig(), es.ID), nil
	})
	job.SweepDatabases(t.Context())
	if strings.Contains(logs.String(), id) {
		t.Errorf("a database of a live project: %s", logs.String())
	}
	f.setProject(pgdoc.M{"status": project.StatusDeleted})
	job.SweepDatabases(t.Context())
	if !strings.Contains(logs.String(), "still runs for a project that is deleted") || !strings.Contains(logs.String(), id) || len(kube.running()) != 1 {
		t.Errorf("on the cluster %v, the log: %s", kube.running(), logs.String())
	}
}

// cephProject puts project pa on a Ceph store behind handler, with its own key X and the extra key Y.
func (f *sbxFixture) cephProject(handler http.Handler, more ...pgdoc.M) (creds *cephcred.Repo, extra *cephcred.KeyRepo, app *cephcred.S3Key) {
	f.t.Helper()
	enc := textcrypt.New("test-key")
	creds, extra = cephcred.New(f.db, enc), cephcred.NewKeyRepo(f.db, enc)
	f.h.SetCephCreds(creds, extra)
	srv := httptest.NewServer(handler)
	f.t.Cleanup(srv.Close)
	mustInsert(f.t, f.db, "externalService", pgdoc.M{"_id": "s3", "name": "S3", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "ceph-s3", "region": "r1", "s3Endpoint": srv.URL, "adminApiUrl": srv.URL + "/admin"},
		"secret": pgdoc.M{"adminAccessKey": enc.Encrypt("admin"), "adminSecretKey": enc.Encrypt("admin-secret")}})
	f.setProject(pgdoc.M{"services": append([]pgdoc.M{{"serviceId": "s3", "provider": "ceph-s3", "region": "r1"}}, more...)})
	if err := creds.Save(f.t.Context(), &cephcred.Credential{ProjectID: "pa", ServiceID: "s3", RGWUID: "pc-pa", AccessKey: "X", SecretKey: "secret-X"}); err != nil {
		f.t.Fatal(err)
	}
	app = &cephcred.S3Key{ProjectID: "pa", ServiceID: "s3", Name: "app", RGWUID: "pc-pa-app", AccessKey: "Y", SecretKey: "secret-Y"}
	if err := extra.Save(f.t.Context(), app); err != nil {
		f.t.Fatal(err)
	}
	return creds, extra, app
}

// The first pass purges the store's user and waits for a database. The second one finds no user, which is no failure.
func TestTeardownPurgesACephUserOnce(t *testing.T) {
	f, kube := cutDatabaseRig(t)
	store := &keyStore{keys: map[string][]string{"pc-pa": {"X"}, "pc-pa-app": {"Y"}}}
	f.cephProject(store, pgdoc.M{"serviceId": "db", "provider": "dbaas", "region": "r1"})
	if err := kube.ApplySecret(t.Context(), dbaas.NamespaceFor("pa"), dbaas.MarkerSecretName("pc-d-0000000c"), nil,
		map[string]string{dbaas.LabelProject: "pa", dbaas.LabelService: "db", dbaas.LabelManagedBy: dbaas.ManagedByValue}, nil); err != nil {
		t.Fatal(err)
	}
	kube.made = time.Now()
	f.setProject(pgdoc.M{"status": project.StatusDeleteInProgress})
	for range 2 {
		if err := f.h.TeardownProject(t.Context(), "pa"); err == nil || !strings.Contains(err.Error(), "still finalizing") || len(store.of("pc-pa")) != 0 {
			t.Fatalf("while a database goes: %v, keys at the store %v", err, store.of("pc-pa"))
		}
	}
	kube.made = time.Now().Add(-time.Hour)
	if err := f.h.TeardownProject(t.Context(), "pa"); err != nil || f.status() != project.StatusDeleted {
		t.Fatalf("the last pass: %v, project %s", err, f.status())
	}
}

// The caller hangs up when the store has just made the new key. The rotation goes on, and the portal has the new key before the
// old one goes.
func TestS3RotationOutlivesItsCaller(t *testing.T) {
	f := newSbxFixture(t, nil)
	store := &keyStore{keys: map[string][]string{"pc-pa": {"X"}, "pc-pa-app": {"Y"}}}
	hangUp, removes := func() {}, func() {}
	creds, extra, app := f.cephProject(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			defer hangUp()
		case http.MethodDelete:
			removes()
		}
		store.ServeHTTP(w, r)
	}))
	for path, c := range map[string]struct {
		uid    string
		stored func() string
	}{
		"/project/pa/s3-credentials/rotate": {"pc-pa", func() string {
			got, err := creds.Get(t.Context(), "pa", "s3")
			if err != nil || got == nil {
				t.Fatal(got, err)
			}
			return got.AccessKey
		}},
		"/project/pa/s3-keys/" + app.ID + "/rotate": {"pc-pa-app", func() string {
			got, err := extra.Get(t.Context(), app.ID)
			if err != nil || got == nil {
				t.Fatal(got, err)
			}
			return got.AccessKey
		}},
	} {
		old, atRemoval := c.stored(), ""
		ctx, cancel := context.WithCancel(t.Context())
		hangUp, removes = cancel, func() { atRemoval = c.stored() }
		code, body := f.doUntil(ctx, http.MethodPost, path, "")
		cancel()
		if at := store.of(c.uid); code != http.StatusOK || !slices.Equal(at, []string{c.stored()}) || atRemoval == old {
			t.Errorf("%s: %d %s, keys at the store %v, the portal has %s and had %s when the old one went", path, code, body, at, c.stored(), atRemoval)
		}
	}
}
