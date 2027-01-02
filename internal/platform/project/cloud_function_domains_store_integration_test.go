//go:build integration

package project

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/acme"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/function"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// domainSite gives the provider its public edge and the API a certificate authority for tests, the only one.
func (e *fnEnv) domainSite() {
	e.t.Helper()
	e.set(pgdoc.M{"publicEdge": pgdoc.M{"domain": "edge.example.net", "address": "192.0.2.1"}})
	e.h.SetLBCertificates(e.db.C("lb_certificates"), fnTestKeys(e.t))
	e.h.SetCertificateOrders(&acme.Engine{Authorities: []acme.Authority{{ID: "test"}}})
}

// Two API replicas with independent connection pools, and two locations.
func domainReplicas(t *testing.T) (*fnEnv, *Handler) {
	t.Helper()
	e := newFnEnv(t)
	e.publicOn("p", "foreign")
	e.domainSite()
	var es externalservice.ExternalService
	if found, err := e.db.C("externalService").Get(e.ctx, "svc", &es); err != nil || !found {
		t.Fatal(err)
	}
	es.ID = "svc2"
	sb := es.Config["sandbox"].(map[string]any)
	sb["domain"] = "private.example.net"
	mapAt(sb, "functions", "publicEdge")["domain"] = "edge2.example.net"
	if _, err := e.db.C("externalService").InsertOne(e.ctx, es); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"p", "foreign"} {
		if _, err := e.db.C("project").SetByID(e.ctx, id, pgdoc.M{"services": []any{pgdoc.M{"serviceId": "svc"}, pgdoc.M{"serviceId": "svc2"}}}, nil); err != nil {
			t.Fatal(err)
		}
	}
	db, err := pgdoc.Connect(e.ctx, e.db.Pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close(e.ctx) })
	return e, &Handler{svc: NewService(NewRepo(db), org.NewRepo(db), nil, nil, nil), cloud: cloud.NewRepo(db),
		esSvc: externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("")),
		fns:   db.C("functions"), functionFor: e.h.functionFor, fnScheduler: true,
		lbCerts: db.C("lb_certificates"), lbCertKeys: e.h.lbCertKeys, certOrders: e.h.certOrders}
}

func (e *fnEnv) domainFunction(projectID, serviceID string) *functionDoc {
	e.t.Helper()
	id := function.NewID()
	fn := &functionDoc{ID: id, ProjectID: projectID, ServiceID: serviceID, Host: function.NewHost(id, "fn.example"),
		Spec: function.Spec{Name: id, Exposure: function.ExposurePublic}}
	if _, err := e.h.fns.InsertOne(e.ctx, fn); err != nil {
		e.t.Fatal(err)
	}
	return fn
}

// unreadable makes every read of a table fail while f runs, as a database that is away for a moment does.
func (e *fnEnv) unreadable(table string, f func()) {
	e.t.Helper()
	if err := e.db.C(table).Ensure(e.ctx); err != nil {
		e.t.Fatal(err)
	}
	rename := func(from, to string) {
		e.t.Helper()
		if _, err := e.db.Pool.Exec(e.ctx, `ALTER TABLE "`+table+`" RENAME COLUMN `+from+` TO `+to); err != nil {
			e.t.Fatal(err)
		}
	}
	rename("doc", "away")
	defer rename("away", "doc")
	f()
}

func (e *fnEnv) domainNow() time.Time {
	e.t.Helper()
	now, err := lifecycleClock(e.ctx, e.db)
	if err != nil {
		e.t.Fatal(err)
	}
	return now
}

func (e *fnEnv) domain(fn *functionDoc, name string) functionDomain {
	e.t.Helper()
	d, err := e.h.putFunctionDomain(e.ctx, fn, name)
	if err != nil {
		e.t.Fatal(err)
	}
	return d
}

func TestFunctionDomainClaims(t *testing.T) {
	e, other := domainReplicas(t)
	ctx := e.ctx
	a, b := e.domainFunction("p", "svc"), e.domainFunction("foreign", "svc2")
	const host = "api.example.org"
	store := externalservice.ExternalService{ID: "s3", Type: externalservice.TypeCloud, Config: map[string]any{
		"provider": "rustfs", "s3Endpoint": "https://s3.example.net:9000", "s3WebsiteEndpoint": "http://sites.example.net"}}
	vault := externalservice.ExternalService{ID: "vault", Type: externalservice.TypeCloud, Config: map[string]any{
		"provider": "vault", "vault": map[string]any{"host": "vault.example.net"}}}
	for _, es := range []externalservice.ExternalService{store, vault} {
		if _, err := e.db.C("externalService").InsertOne(ctx, es); err != nil {
			t.Fatal(err)
		}
	}
	for _, reserved := range []string{"x.private.example.net", "edge.example.net", "x.edge2.example.net", "s3.example.net", "shop.sites.example.net", "vault.example.net", "x.vault.example.net"} {
		if _, err := e.h.putFunctionDomain(ctx, a, reserved); err == nil {
			t.Fatalf("allowed %s", reserved)
		}
	}
	d := e.domain(a, "API.Example.ORG.")
	if id, err := hex.DecodeString(d.ID); err != nil || len(id) != 16 || d.Hostname != host || d.Claim != "" || d.target("edge.example.net") != "xfd-"+d.ID+".edge.example.net" {
		t.Fatalf("draft: %+v", d)
	}
	if again, err := other.putFunctionDomain(ctx, a, host); err != nil || again.ID != d.ID {
		t.Fatalf("idempotent add: %+v %v", again, err)
	}
	if _, err := other.putFunctionDomain(ctx, a, "else.example.org"); err != errFunctionDomainConflict {
		t.Fatalf("replacement: %v", err)
	}
	if _, found, err := other.functionDomainOf(ctx, b.ProjectID, a.ID); err != nil || found {
		t.Fatalf("foreign read: %t %v", found, err)
	}
	forged := *a
	forged.ProjectID = b.ProjectID
	if _, err := other.putFunctionDomain(ctx, &forged, host); err == nil {
		t.Fatal("accepted another project's function")
	}
	d2 := e.domain(b, host)
	if d2.ID == d.ID {
		t.Fatal("draft reserved the name or reused a target")
	}
	now := e.domainNow()
	errs := make(chan error, 2)
	go func() { errs <- e.h.tryClaimFunctionDomain(ctx, d.ID, now) }()
	go func() { errs <- other.tryClaimFunctionDomain(ctx, d2.ID, now) }()
	if x, y := <-errs, <-errs; !(x == nil && y == errFunctionDomainInUse || y == nil && x == errFunctionDomainInUse) {
		t.Fatalf("competing claims: %v / %v", x, y)
	}
	s := e.h.functionDomains()
	var winner functionDomain
	if found, err := s.FindOne(ctx, pgdoc.M{"claim": host}, &winner); err != nil || !found || winner.LastGoodAt == nil || !winner.LastGoodAt.Equal(now) {
		t.Fatalf("winner: %+v %v", winner, err)
	}
	loser := d2
	if winner.ID == d2.ID {
		loser = d
	}
	if ok, err := other.updateFunctionDomain(ctx, loser.ID, pgdoc.M{"reasonCode": "IN_USE"}, nil); err != nil || !ok {
		t.Fatalf("conflict left the transaction aborted: %v", err)
	}
	if err := e.h.markFunctionDomainsRemoving(ctx, pgdoc.M{"_id": winner.ID}); err != nil {
		t.Fatal(err)
	}
	if ok, err := other.updateFunctionDomain(ctx, winner.ID, pgdoc.M{"lastGoodAt": now}, nil); err != nil || ok {
		t.Fatalf("updated a tombstone: %t %v", ok, err)
	}
	if _, err := s.SetByID(ctx, winner.ID, pgdoc.M{"deletingAt": now.Add(-time.Hour)}, nil); err != nil {
		t.Fatal(err)
	}
	if err := other.tryClaimFunctionDomain(ctx, loser.ID, now); err != errFunctionDomainInUse {
		t.Fatalf("expired tombstone released its name: %v", err)
	}
	if present, err := other.FunctionDomainsExist(ctx, winner.ServiceID); err != nil || !present {
		t.Fatalf("provider lost its draining binding: %v", err)
	}
	if _, err := s.DeleteByID(ctx, winner.ID); err != nil { // retirement completed
		t.Fatal(err)
	}
	if err := other.tryClaimFunctionDomain(ctx, loser.ID, now); err != nil {
		t.Fatal(err)
	}
}

// A run records the zone of a second edge while a name below it is being claimed at the first: the claim waits and is
// then refused, so that the new zone never takes away a domain in service.
func TestFunctionDomainClaimWaitsForEdge(t *testing.T) {
	e, other := domainReplicas(t)
	ctx := e.ctx
	d := e.domain(e.domainFunction("p", "svc"), "api.apps.example.org")
	now := e.domainNow()
	claimed := make(chan error, 1)
	if err := e.db.WithTx(ctx, func(tx context.Context) error {
		if err := e.db.LockXact(tx, FunctionDomainZonesLock); err != nil {
			return err
		}
		if _, err := e.db.C("externalService").SetByID(tx, "svc2", pgdoc.M{"config.sandbox.functions.publicEdge.domain": "apps.example.org"}, nil); err != nil {
			return err
		}
		go func() { claimed <- other.tryClaimFunctionDomain(ctx, d.ID, now) }()
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			var waits bool
			if err := e.db.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND NOT granted)`).Scan(&waits); err != nil || waits {
				return err
			}
		}
		t.Error("the claim did not wait for the edge")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-claimed; err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("claimed below the zone of another edge: %v", err)
	}
	if names, err := ClaimedFunctionDomains(ctx, e.db); err != nil || len(names) != 0 {
		t.Fatalf("claims: %v %v", names, err)
	}
}

func TestFunctionDomainCaps(t *testing.T) {
	e, other := domainReplicas(t)
	ctx, s := e.ctx, e.h.functionDomains()
	for i := range 4 {
		e.domain(e.domainFunction("p", "svc"), fmt.Sprintf("draft%d.example.org", i))
	}
	// One project slot remains, even with callers on different providers.
	errCh := make(chan error, 2)
	for i, h := range []*Handler{e.h, other} {
		fn := e.domainFunction("p", []string{"svc", "svc2"}[i])
		go func() {
			_, err := h.putFunctionDomain(ctx, fn, "last.example.org")
			errCh <- err
		}()
	}
	if x, y := <-errCh, <-errCh; !(x == nil && y == errFunctionDomainProjectLimit || y == nil && x == errFunctionDomainProjectLimit) {
		t.Fatalf("project limit: %v / %v", x, y)
	}
	var retiring functionDomain
	if ok, err := s.FindOne(ctx, pgdoc.M{"hostname": "draft0.example.org"}, &retiring); err != nil || !ok {
		t.Fatal(err)
	}
	if err := e.h.markFunctionDomainsRemoving(ctx, pgdoc.M{"_id": retiring.ID}); err != nil {
		t.Fatal(err)
	}
	next := e.domainFunction("p", "svc")
	if _, err := e.h.putFunctionDomain(ctx, next, "extra.example.org"); err != errFunctionDomainProjectLimit {
		t.Fatalf("new tombstone freed a slot: %v", err)
	}
	now := e.domainNow()
	if _, err := s.SetByID(ctx, retiring.ID, pgdoc.M{"deletingAt": now.Add(-functionDomainFence)}, nil); err != nil {
		t.Fatal(err)
	}
	d1 := e.domain(next, "extra.example.org")
	d2 := e.domain(e.domainFunction("foreign", "svc"), "race.example.org")
	// 31 claims, several drafts and an expired claim. Only one more claim fits.
	for i := range 32 {
		id := fmt.Sprintf("taken%d", i)
		d := functionDomain{ID: id, FunctionID: id, ServiceID: "svc", ProjectID: id, Hostname: id + ".example.org", Claim: id + ".example.org", CreatedAt: now}
		if i == 0 {
			past := now.Add(-functionDomainFence)
			d.DeletingAt = &past
		}
		if _, err := s.InsertOne(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	now = e.domainNow()
	go func() { errCh <- e.h.tryClaimFunctionDomain(ctx, d1.ID, now) }()
	go func() { errCh <- other.tryClaimFunctionDomain(ctx, d2.ID, now) }()
	if x, y := <-errCh, <-errCh; !(x == nil && y == errFunctionDomainEdgeFull || y == nil && x == errFunctionDomainEdgeFull) {
		t.Fatalf("edge limit: %v / %v", x, y)
	}
	// Never-checked drafts first, then the oldest checks, bounded per pass.
	for i := range 18 {
		id := fmt.Sprintf("new%d", i)
		checked := now.Add(time.Duration(i) * time.Second)
		d := functionDomain{ID: id, FunctionID: id, ServiceID: "third", ProjectID: id, CheckedAt: &checked, CreatedAt: now}
		if i == 17 {
			d.CheckedAt = nil
		}
		if _, err := s.InsertOne(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	if drafts, err := other.functionDomainDrafts(ctx, "third"); err != nil || len(drafts) != 16 || drafts[0].ID != "new17" || drafts[1].ID != "new0" || drafts[15].ID != "new14" {
		t.Fatalf("draft selection: %+v %v", drafts, err)
	}
}

func TestFunctionDomainStaleProof(t *testing.T) {
	e, other := domainReplicas(t)
	ctx := e.ctx
	fn := e.domainFunction("p", "svc")
	d := e.domain(fn, "api.example.org")
	prove := e.domainNow()
	for _, set := range []pgdoc.M{{"suspended": true}, {"suspended": false, "exposure": "private"}, {"exposure": "public", "serviceId": "svc2"}} {
		if _, err := e.h.fns.SetByID(ctx, fn.ID, set, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := other.putFunctionDomain(ctx, fn, d.Hostname); err == nil {
			t.Fatalf("admitted stale function: %v", set)
		}
		if err := other.tryClaimFunctionDomain(ctx, d.ID, prove); err == nil {
			t.Fatalf("claimed with stale function: %v", set)
		}
	}
	if _, err := e.h.fns.SetByID(ctx, fn.ID, pgdoc.M{"serviceId": "svc"}, nil); err != nil {
		t.Fatal(err)
	}
	e.publicOn("foreign")
	if err := other.tryClaimFunctionDomain(ctx, d.ID, prove); err == nil {
		t.Fatal("ignored provider allowlist change")
	}
	e.publicOn("p")
	e.project(pgdoc.M{"status": StatusDeleteInProgress})
	if _, err := other.putFunctionDomain(ctx, fn, d.Hostname); err == nil {
		t.Fatal("admitted a deleting project")
	}
	e.project(pgdoc.M{"status": StatusEnabled})
	if err := e.h.markFunctionDomainsRemoving(ctx, pgdoc.M{"_id": d.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := other.putFunctionDomain(ctx, fn, d.Hostname); err != errFunctionDomainConflict {
		t.Fatalf("revived tombstone: %v", err)
	}
	if _, err := e.h.functionDomains().DeleteByID(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	fresh := e.domain(fn, d.Hostname)
	if fresh.ID == d.ID || other.tryClaimFunctionDomain(ctx, d.ID, prove) == nil {
		t.Fatal("accepted a previous binding's proof")
	}
	abort := errors.New("abort deletion")
	if err := e.db.WithTx(ctx, func(tc context.Context) error {
		if err := e.h.dropFunctionRecords(tc, pgdoc.M{"_id": fn.ID}, prove); err != nil {
			return err
		}
		return abort
	}); err != abort {
		t.Fatal(err)
	}
	if left, found, err := other.functionDomainOf(ctx, "p", fn.ID); err != nil || !found || left.DeletingAt != nil {
		t.Fatalf("domain retired outside the function transaction: %+v %v", left, err)
	}
	if err := e.h.dropFunctionRecords(ctx, pgdoc.M{"_id": fn.ID}, prove); err != nil {
		t.Fatal(err)
	}
	if left, found, err := other.functionDomainOf(ctx, "p", fn.ID); err != nil || !found || left.ID != fresh.ID || left.Claim != "" || left.DeletingAt == nil {
		t.Fatalf("function delete: %+v %v", left, err)
	}
	if _, err := other.putFunctionDomain(ctx, fn, d.Hostname); err == nil {
		t.Fatal("admitted a deleted function")
	}
}

// A site without the table can still delete a function and a project, and save a provider, also while the transaction
// of another first delete is open.
func TestFunctionDomainTableMissing(t *testing.T) {
	e := newFnEnv(t)
	first, second := e.domainFunction("p", "svc"), e.domainFunction("p", "svc")
	if _, err := e.db.Pool.Exec(e.ctx, "DROP TABLE function_domains"); err != nil {
		t.Fatal(err)
	}
	drop := func(ctx context.Context, fn *functionDoc) error {
		return e.h.dropFunctionRecords(ctx, pgdoc.M{"_id": fn.ID}, time.Now().UTC())
	}
	if err := e.db.WithTx(e.ctx, func(held context.Context) error {
		if err := drop(held, first); err != nil {
			return err
		}
		for name, call := range map[string]func(context.Context) error{
			"function delete":  func(ctx context.Context) error { return drop(ctx, second) },
			"project teardown": func(ctx context.Context) error { return e.h.retireProjectFunctionDomains(ctx, "p") },
			"provider save": func(ctx context.Context) error {
				return e.db.WithTx(ctx, func(tc context.Context) error {
					left, err := e.h.FunctionDomainsExist(tc, "svc")
					if left {
						return errors.New("a domain in a table that is not there")
					}
					return err
				})
			},
		} {
			ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second) // a transaction of its own, which must not wait for the held one
			if err := call(ctx); err != nil {
				t.Errorf("%s: %v", name, err)
			}
			cancel()
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if e.row(first.ID) != nil || e.row(second.ID) != nil {
		t.Error("a function's record is still there")
	}
}

func TestFunctionDomainProjectTeardown(t *testing.T) {
	e := newFnEnv(t)
	ctx, s := e.ctx, e.h.functionDomains()
	e.h.sandboxFor = func(*externalservice.ExternalService) (*sandbox.Service, error) {
		return sandbox.NewWithAPI(noSandboxes{}, sandbox.Config{}, "svc"), nil
	}
	e.publicOn("p")
	fn := e.fn(e.ready(`{"name":"active","image":"nginx:1","exposure":"public"}`))
	e.domainSite()
	d := e.domain(&fn, "api.example.org")
	if err := e.h.tryClaimFunctionDomain(ctx, d.ID, e.domainNow()); err != nil {
		t.Fatal(err)
	}
	e.h.SetLBCertificates(nil, nil) // the teardown below is of a project without a certificate
	e.h.SetCertificateOrders(nil)
	e.project(pgdoc.M{"organizationId": "removing"})
	orgs := org.NewRepo(e.db)
	if _, err := orgs.Insert(ctx, &org.Organization{ID: "removing"}); err != nil {
		t.Fatal(err)
	}
	for _, project := range []string{"p", "foreign"} {
		if _, err := s.InsertOne(ctx, functionDomain{ID: project, ProjectID: project, ServiceID: "svc", FunctionID: "orphan-" + project}); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.h.retireProjectFunctionDomains(ctx, "p"); err == nil {
		t.Fatal("swept before project deletion committed")
	}
	e.project(pgdoc.M{"status": StatusDeleteInProgress})
	e.cluster.fail = map[string]error{"DeleteNamespace": errors.New("unavailable")}
	var since *time.Time
	for _, fail := range []bool{true, false} {
		want := "functions or their namespace"
		if !fail {
			e.cluster.fail = nil
			want = "release their domains"
		}
		if err := e.h.TeardownProject(ctx, "p"); err == nil || !strings.Contains(err.Error(), want) || deletionWaits(err) == fail {
			t.Fatalf("expected %q during domain retirement: %v", want, err)
		}
		if (e.row(fn.ID) != nil) != fail {
			t.Fatalf("function row did not follow namespace deletion, failure=%t", fail)
		}
		if got, ok, err := e.h.functionDomainOf(ctx, "p", fn.ID); err != nil || !ok || got.DeletingAt == nil || got.Claim != d.Hostname || since != nil && !since.Equal(*got.DeletingAt) {
			t.Fatalf("claim or deletion time changed: %+v %v", got, err)
		} else {
			since = got.DeletingAt
		}
		if n, err := s.Count(ctx, pgdoc.M{"projectId": "p", "deletingAt": pgdoc.M{"$ne": nil}}); err != nil || n != 2 {
			t.Fatalf("marked %d bindings: %v", n, err)
		}
		if _, err := orgs.DeleteOrganization(ctx, "removing"); !errors.Is(err, org.ErrHasProjects) {
			t.Fatalf("organization deletion: %v", err)
		}
	}
	// Simulate completed retirement. Project then organization may go.
	if _, err := s.DeleteMany(ctx, pgdoc.M{"projectId": "p"}); err != nil {
		t.Fatal(err)
	}
	if err := e.h.TeardownProject(ctx, "p"); err != nil {
		t.Fatal(err)
	}
	if err := e.h.svc.repo.Delete(ctx, "p"); err != nil {
		t.Fatal(err)
	}
	if _, err := orgs.DeleteOrganization(ctx, "removing"); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.Exists(ctx, pgdoc.M{"_id": "foreign", "deletingAt": nil}); err != nil || !ok {
		t.Fatalf("unrelated binding changed: %v", err)
	}
}

// What admits a domain, one condition at a time. The replicas of the public proxy are not among them: with none
// reporting a domain stays. Without an authority nothing new is admitted, and what is there stays eligible.
func TestFunctionDomainEligible(t *testing.T) {
	e := newFnEnv(t)
	e.publicOn("p")
	e.domainSite()
	fn := e.domainFunction("p", "svc")
	d := e.domain(fn, "api.example.org")
	eligible := func(why string, want bool) {
		t.Helper()
		if got, err := e.h.functionDomainEligible(e.ctx, d); err != nil || got != want {
			t.Fatalf("%s: eligible=%t, %v", why, got, err)
		}
		if _, err := e.h.putFunctionDomain(e.ctx, fn, d.Hostname); (err == nil) != want {
			t.Fatalf("%s: admission %v", why, err)
		}
	}
	set := func(kv pgdoc.M) {
		t.Helper()
		if _, err := e.h.fns.SetByID(e.ctx, fn.ID, kv, nil); err != nil {
			t.Fatal(err)
		}
	}
	block := e.block
	edge := block["publicEdge"]
	for _, c := range []struct {
		why       string
		off, back func()
	}{
		{"no public edge", func() { e.set(pgdoc.M{"publicEdge": nil}) }, func() { e.set(pgdoc.M{"publicEdge": edge}) }},
		{"project off the list", func() { e.publicOn("other") }, func() { e.publicOn("p") }},
		{"public access off", func() { e.set(pgdoc.M{"public": pgdoc.M{"enabled": false, "allowedProjects": []any{"p"}}}) }, func() { e.publicOn("p") }},
		{"functions off", func() { e.set(pgdoc.M{"enabled": false}) }, func() { e.set(pgdoc.M{"enabled": true}) }},
		{"provider disabled", func() { e.provider(externalservice.StatusDisabled, block) }, func() { e.set(nil) }},
		{"project cannot be billed", func() { e.project(pgdoc.M{"status": StatusDisabled}) }, func() { e.project(pgdoc.M{"status": StatusEnabled}) }},
		{"project deleting", func() { e.project(pgdoc.M{"status": StatusDeleteInProgress}) }, func() { e.project(pgdoc.M{"status": StatusEnabled}) }},
		{"scheduler off", func() { e.h.SetFunctionScheduler(false) }, func() { e.h.SetFunctionScheduler(true) }},
		{"function private", func() { set(pgdoc.M{"exposure": "private"}) }, func() { set(pgdoc.M{"exposure": "public"}) }},
		{"function suspended", func() { set(pgdoc.M{"suspended": true}) }, func() { set(pgdoc.M{"suspended": false}) }},
	} {
		eligible("before "+c.why, true)
		c.off()
		eligible(c.why, false)
		c.back()
	}
	eligible("no replica has reported", true)

	orders := e.h.certOrders
	for why, off := range map[string]func(){
		"no authority":         func() { e.h.SetCertificateOrders(nil) },
		"no certificate store": func() { e.h.SetLBCertificates(nil, nil) },
	} {
		off()
		if _, err := e.h.putFunctionDomain(e.ctx, fn, d.Hostname); err != errFunctionDomainsNotReady {
			t.Errorf("%s: %v", why, err)
		}
		if ok, err := e.h.functionDomainEligible(e.ctx, d); err != nil || !ok {
			t.Errorf("%s took a domain away: %t %v", why, ok, err)
		}
		e.h.SetLBCertificates(e.db.C("lb_certificates"), fnTestKeys(t))
		e.h.SetCertificateOrders(orders)
	}
	eligible("the test authority alone", true)

	// The public count is of recent public reports only.
	now := time.Now().UTC()
	for id, p := range map[string]fnProxy{
		"svc/a": {At: now}, "svc/b": {At: now}, "svc/old/public": {At: now.Add(-fnProxyKeep), Public: true}, "svc/one/public": {At: now, Public: true},
	} {
		p.ServiceID = "svc"
		if err := e.h.fnProxies().Upsert(e.ctx, id, p); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := e.h.FunctionPublicProxiesReporting(e.ctx, "svc"); err != nil || n != 1 {
		t.Fatalf("public replicas: %d %v", n, err)
	}
	if n, err := e.h.FunctionProxiesReporting(e.ctx, "svc"); err != nil || n != 2 {
		t.Fatalf("private replicas: %d %v", n, err)
	}
}
