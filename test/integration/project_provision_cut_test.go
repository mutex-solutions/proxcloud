//go:build integration

package integration

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/cephcred"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// cutRig is a project handler with an object store (Ceph) and a DNS provider, which are provisioned in this order.
type cutRig struct {
	db    *pgdoc.DB
	h     *project.Handler
	repo  *project.Repo
	creds *cephcred.Repo

	mu     sync.Mutex
	purged []string // the store users that were purged
}

func newCutRig(t *testing.T) *cutRig {
	t.Helper()
	g := &cutRig{db: freshPG(t)}
	rgw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path != "/admin/user":
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodDelete:
			g.mu.Lock()
			defer g.mu.Unlock()
			uid := r.URL.Query().Get("uid")
			if g.purged = append(g.purged, uid); uid != "pc-made" {
				http.Error(w, `{"Code":"NoSuchUser"}`, http.StatusNotFound)
			}
		default:
			_, _ = w.Write([]byte(`{"user_id":"u","keys":[{"user":"u","access_key":"a","secret_key":"s"}]}`))
		}
	}))
	t.Cleanup(rgw.Close)
	enc := textcrypt.New("test-key")
	mustInsert(t, g.db, "externalService", pgdoc.M{"_id": "s3", "name": "s3", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "ceph-s3", "s3Endpoint": rgw.URL, "adminApiUrl": rgw.URL + "/admin", "region": "r1", "uidPrefix": "pc-"},
		"secret": pgdoc.M{"adminAccessKey": enc.Encrypt("AK"), "adminSecretKey": enc.Encrypt("SK")}})
	mustInsert(t, g.db, "externalService", pgdoc.M{"_id": "dns", "name": "dns", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "powerdns", "apiUrl": "http://127.0.0.1:1", "region": "r1"}})
	g.repo, g.creds = project.NewRepo(g.db), cephcred.New(g.db, enc)
	g.h = project.NewHandler(project.NewService(g.repo, nil, nil, nil, nil), nil, nil, nil, nil, nil, cloud.NewRepo(g.db),
		externalservice.NewService(externalservice.NewRepo(g.db), enc), nil, nil, "r1")
	g.h.SetCephCreds(g.creds, cephcred.NewKeyRepo(g.db, enc))
	return g
}

func (g *cutRig) load(t *testing.T, id string) *project.Project {
	t.Helper()
	p, err := g.repo.FindByID(t.Context(), id)
	if err != nil || p == nil {
		t.Fatalf("project %s: %v %v", id, p, err)
	}
	return p
}

// open opens the project; with cut the process dies right after the first binding is stored.
func (g *cutRig) open(t *testing.T, id string, cut bool) {
	t.Helper()
	p := g.load(t, id)
	if !cut {
		if err := g.h.EnableAndBootstrap(t.Context(), p); err != nil {
			t.Fatal(err)
		}
		return
	}
	g.h.SetAfterBindForTest(func(context.Context, string) error { panic("the process died") })
	defer g.h.SetAfterBindForTest(nil)
	defer func() {
		if recover() == nil {
			t.Fatal("the provisioning was not cut")
		}
	}()
	_ = g.h.EnableAndBootstrap(t.Context(), p)
}

// A process that dies during the first provisioning leaves what was not done on the project, and a later open does it.
func TestProvisioningCutOffIsFinishedByALaterOpen(t *testing.T) {
	g := newCutRig(t)
	mustInsert(t, g.db, "project", pgdoc.M{"_id": "p1", "name": "p", "status": project.StatusEnabled, "services": []any{}})
	g.open(t, "p1", true)
	p := g.load(t, "p1")
	if !p.HasService("s3") || p.HasService("dns") || p.ProvisionFailures["dns"].Message == "" || p.ProvisionFailures["dns"].At.IsZero() {
		t.Fatalf("after the cut: services %v, unfinished %+v", p.ServiceIDs(), p.ProvisionFailures)
	}
	// It may still run in another process, so an open right after does not wait for it.
	g.open(t, "p1", false)
	if g.load(t, "p1").HasService("dns") {
		t.Fatal("tried again inside the retry window")
	}
	cut := p.ProvisionFailures
	for id, f := range cut {
		f.At = f.At.Add(-time.Hour)
		cut[id] = f
	}
	if err := g.repo.SetProvisionFailures(t.Context(), "p1", cut); err != nil {
		t.Fatal(err)
	}
	g.open(t, "p1", false)
	if p = g.load(t, "p1"); !p.HasService("dns") || len(p.ServiceIDs()) != 2 || len(p.ProvisionFailures) != 0 {
		t.Fatalf("after the retry: services %v, unfinished %+v", p.ServiceIDs(), p.ProvisionFailures)
	}

	// One that died before its first binding works nowhere, and does not wait for the retry window.
	unfinished := project.ProvisionFailure{Message: cut["dns"].Message, At: time.Now().UTC()}
	mustInsert(t, g.db, "project", pgdoc.M{"_id": "p2", "name": "p", "status": project.StatusEnabled, "services": []any{}})
	if err := g.repo.SetProvisionFailures(t.Context(), "p2", map[string]project.ProvisionFailure{"s3": unfinished, "dns": unfinished}); err != nil {
		t.Fatal(err)
	}
	g.open(t, "p2", false)
	if p = g.load(t, "p2"); len(p.ServiceIDs()) != 2 || len(p.ProvisionFailures) != 0 {
		t.Fatalf("a project on nothing: services %v, unfinished %+v", p.ServiceIDs(), p.ProvisionFailures)
	}
}

// The store user and its stored key are made before the binding. The deletion takes them without one, and a store that
// never had the user holds up nothing.
func TestTeardownTakesAStoreUserWithoutABinding(t *testing.T) {
	g := newCutRig(t)
	ctx := t.Context()
	for _, id := range []string{"made", "never"} {
		mustInsert(t, g.db, "project", pgdoc.M{"_id": id, "name": id, "status": project.StatusDeleteInProgress, "services": []any{},
			"provisionFailures": pgdoc.M{"s3": pgdoc.M{"message": "cut", "at": time.Now().UTC()}, "removed": pgdoc.M{"message": "cut", "at": time.Now().UTC()}}})
	}
	if err := g.creds.Save(ctx, &cephcred.Credential{ProjectID: "made", ServiceID: "s3", RGWUID: "pc-made", AccessKey: "a", SecretKey: "s"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"made", "never"} {
		if err := g.h.TeardownProject(ctx, id); err != nil {
			t.Fatalf("teardown of %s: %v", id, err)
		}
		if p := g.load(t, id); p.Status != project.StatusDeleted || p.HasServices() {
			t.Errorf("%s is %s with the bindings %v", id, p.Status, p.Services)
		}
	}
	if cred, err := g.creds.Get(ctx, "made", "s3"); err != nil || cred != nil || !slices.Equal(g.purged, []string{"pc-made", "pc-never"}) {
		t.Errorf("the stored key is %v (%v), purged were %v", cred, err, g.purged)
	}
}

// The pool and the default security group are made before the binding. The deletion takes them without one, also when a
// pass got no further than the pool, and waits while a provisioning of the project still runs.
func TestTeardownTakesAPoolWithoutABinding(t *testing.T) {
	ctx := t.Context()
	g := newWFWRig(t)
	g.h.SetSDNLock(lock.New(g.db))
	for _, table := range []string{"cloudResource", "pvePublicIp"} {
		if _, err := g.db.C(table).DeleteMany(ctx, pgdoc.M{}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := g.db.C("project").SetByID(ctx, "p1", pgdoc.M{"status": project.StatusDeleteInProgress, "services": []any{},
		"provisionFailures": pgdoc.M{"pve": pgdoc.M{"message": "cut", "at": time.Now().UTC()}}}, nil); err != nil {
		t.Fatal(err)
	}

	release, free, err := g.db.TryAdvisoryLock(ctx, "project-attach:p1")
	if err != nil || !free {
		t.Fatal(free, err)
	}
	defer release()
	err = g.h.TeardownProject(ctx, "p1")
	if w := g.wrote(); err == nil || !strings.Contains(err.Error(), "waiting for a provisioning") || len(w) != 0 {
		t.Fatalf("teardown beside a provisioning: %v, wrote %v", err, w)
	}
	release()

	g.mu.Lock()
	g.answer = func(read string) (string, bool) { return "", read == "/cluster/firewall/groups" }
	g.mu.Unlock()
	err = g.h.TeardownProject(ctx, "p1")
	if w := g.wrote(); err == nil || !slices.Contains(w, "DELETE /pools/pc-p1") || slices.Contains(w, "DELETE /cluster/firewall/groups/glegacy") {
		t.Fatalf("teardown without an answer about the groups: %v, wrote %v", err, w)
	}
	g.mu.Lock()
	g.answer = nil
	g.mu.Unlock()
	err = g.h.TeardownProject(ctx, "p1")
	if w := g.wrote(); err != nil || !slices.Contains(w, "DELETE /cluster/firewall/groups/glegacy") {
		t.Fatalf("the next teardown: %v, wrote %v", err, w)
	}
	p, err := project.NewRepo(g.db).FindByID(ctx, "p1")
	if err != nil || p == nil || p.Status != project.StatusDeleted || p.HasServices() {
		t.Fatalf("the project is %+v, %v", p, err)
	}
}
