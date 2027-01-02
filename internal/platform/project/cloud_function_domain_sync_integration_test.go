//go:build integration

package project

import (
	"context"
	"crypto/elliptic"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/mutex-solutions/proxcloud/internal/acme"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/function"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/lbgw"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve/lbcerttest"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
)

const domainPrivateDiagnostic = "private provider diagnostic"

type functionDomainKube struct {
	*fnCluster
	t         *testing.T
	rv        int
	attempts  int
	data      string
	labels    map[string]any
	down      bool
	failWrite bool
	conflict  func()
}

func (k *functionDomainKube) GetCore(_ context.Context, kind, ns, name string) (map[string]any, error) {
	if kind != "secrets" || ns != sandbox.SharedAccountNS || name != function.DomainSnapshotSecret {
		k.t.Errorf("read outside the snapshot Secret")
	}
	if k.down {
		return nil, &kamajik8s.APIError{Status: http.StatusServiceUnavailable, Message: domainPrivateDiagnostic}
	}
	return map[string]any{"type": "Opaque", "metadata": map[string]any{"resourceVersion": strconv.Itoa(k.rv), "labels": k.labels},
		"data": map[string]any{function.DomainSnapshotKey: k.data}}, nil
}

func (k *functionDomainKube) MergePatchCore(ctx context.Context, kind, ns, name string, patch map[string]any) error {
	k.attempts++
	data := mapAt(patch, "data")
	if kind != "secrets" || ns != sandbox.SharedAccountNS || name != function.DomainSnapshotSecret ||
		len(patch) != 2 || len(data) != 1 || digAnyStr(patch, "metadata", "resourceVersion") != strconv.Itoa(k.rv) {
		k.t.Errorf("patch did not target just the named snapshot key at its current resourceVersion")
	}
	if change := k.conflict; change != nil {
		k.conflict = nil
		k.rv++
		change()
		return &kamajik8s.APIError{Status: http.StatusConflict, Message: domainPrivateDiagnostic}
	}
	if k.failWrite {
		return &kamajik8s.APIError{Status: http.StatusServiceUnavailable, Message: domainPrivateDiagnostic}
	}
	k.rv++
	k.data = digAnyStr(data, function.DomainSnapshotKey)
	return ctx.Err()
}

func (k *functionDomainKube) entries() []function.DomainEntry {
	k.t.Helper()
	raw, err := base64.StdEncoding.DecodeString(k.data)
	if err != nil {
		k.t.Fatal("snapshot encoding was invalid")
	}
	snapshot, err := function.ParseDomainSnapshot(raw, "edge.example.net", time.Now())
	if err != nil {
		k.t.Fatal(err)
	}
	return snapshot.Entries
}

func domainResolver(t *testing.T, d functionDomain) (*dnsnames.Engine, *atomic.Int32) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var state atomic.Int32
	server := &dns.Server{Listener: listener, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
		m := new(dns.Msg).SetReply(q)
		switch state.Load() {
		case 0:
			m.Answer = []dns.RR{&dns.CNAME{Hdr: dns.RR_Header{Name: d.Hostname + ".", Rrtype: dns.TypeCNAME, Class: dns.ClassINET}, Target: d.target("edge.example.net") + "."}}
		case 1:
			return // timeout, not a negative response
		case 2:
			m.Rcode = dns.RcodeNameError
		default:
			m.Rcode = dns.RcodeServerFailure
		}
		_ = w.WriteMsg(m)
	})}
	go func() { _ = server.ActivateAndServe() }()
	t.Cleanup(func() { _ = server.Shutdown(); _ = listener.Close() })
	return &dnsnames.Engine{Resolvers: func(context.Context, string) ([]string, error) { return []string{listener.Addr().String()}, nil }}, &state
}

func TestFunctionDomainReconciliation(t *testing.T) {
	e, other := domainReplicas(t)
	h, ctx := e.h, e.ctx
	installers := map[string]any{"installation": "pi-1", "app.kubernetes.io/managed-by": "proxcloud-platform"}
	kube := &functionDomainKube{fnCluster: e.cluster, t: t, rv: 1, labels: installers}
	h.functionFor = func(es *externalservice.ExternalService) (*function.Service, error) {
		if es.ID == "svc" {
			return function.NewWithAPI(kube, es.SandboxConfig(), es.ID), nil
		}
		return function.NewWithAPI(e.cluster, es.SandboxConfig(), es.ID), nil
	}
	other.functionFor = h.functionFor
	for _, replica := range []*Handler{h, other} {
		db := replica.fns.DB()
		replica.SetSDNLock(lock.New(db))
		replica.RegisterFunctionDomainCertificates()
		jobs := durablejobs.New(db)
		engine := &acme.Engine{DB: db, Jobs: jobs, Authorities: []acme.Authority{{ID: "test"}}, Site: func(context.Context) (acme.Site, error) {
			return acme.Site{}, errors.New(domainPrivateDiagnostic) // Ensure commits, then its optional guidance fails.
		}}
		if err := jobs.Ensure(ctx); err != nil {
			t.Fatal(err)
		}
		if err := engine.Ensure(ctx); err != nil {
			t.Fatal(err)
		}
		replica.SetCertificateOrders(engine)
	}
	for _, store := range []*pgdoc.Store{h.lbCerts, h.certPlaces(), h.certWatches(), e.db.C("lbGatewayState")} {
		if err := store.Ensure(ctx); err != nil {
			t.Fatal(err)
		}
	}
	fn := e.domainFunction("p", "svc")
	native := e.domainFunction("foreign", "svc")
	d := e.domain(fn, "api.example.org")
	dnsEngine, dnsState := domainResolver(t, d)
	h.dnsNames, other.dnsNames = dnsEngine, dnsEngine
	pass := func() { h.reconcileFunctionDomainEdge(ctx, "svc") }
	get := func() functionDomain {
		t.Helper()
		row, found, err := h.functionDomainOf(ctx, d.ProjectID, d.FunctionID)
		if err != nil || !found {
			t.Fatalf("binding missing: %v", err)
		}
		return row
	}
	set := func(store *pgdoc.Store, id string, fields pgdoc.M) {
		t.Helper()
		if ok, err := store.SetByID(ctx, id, fields, nil); !ok || err != nil {
			t.Fatalf("could not move fixture state: %v", err)
		}
	}
	pass()
	var place CertificatePlace
	if found, err := h.certPlaces().FindOne(ctx, pgdoc.M{"owner": d.certificateOwner(), "projectId": d.ProjectID}, &place); err != nil || !found {
		t.Fatalf("the proved draft did not get a certificate place: %v", err)
	}
	if got := get(); got.Claim != d.Hostname || got.PublishedUntil != nil || kube.attempts != 0 {
		t.Fatal("ownership alone published a route")
	}
	orders, err := h.certOrders.Open(ctx, d.ProjectID)
	if err != nil || len(orders) != 1 {
		t.Fatalf("initial order missing: %v", err)
	}
	order := orders[place.CertificateID]
	set(e.db.C("certificateOrder"), order.ID, pgdoc.M{"reason": acme.ReasonDoor, "message": domainPrivateDiagnostic, "records": []string{domainPrivateDiagnostic}})
	pass()
	if get().ReasonCode != "CERT_DNS" {
		t.Fatal("waiting on DNS-01 did not give safe guidance")
	}

	issue := func(o acme.Order) string {
		t.Helper()
		cert := lbcerttest.New(t, lbcerttest.EC(t, elliptic.P256()), e.domainNow().Add(90*24*time.Hour), d.Hostname)
		if err := e.db.WithTx(ctx, func(tc context.Context) error { return h.PublishCertificate(tc, &o, cert.Chain, cert.Key) }); err != nil {
			t.Fatal(err)
		}
		return cert.Leaf.SerialNumber.String()
	}
	watch, _, err := h.certWatchPass(ctx)
	if err != nil {
		t.Fatal(err)
	}
	serial := issue(order)
	check := func(want string) {
		t.Helper()
		entries := kube.entries()
		if want == "" && len(entries) == 0 {
			return
		}
		if len(entries) != 1 || entries[0].BindingID != d.ID || entries[0].FunctionID != fn.ID {
			t.Fatalf("unexpected snapshot bindings (count %d)", len(entries))
		}
		cert, err := entries[0].Certificate()
		if err != nil || cert.Leaf.SerialNumber.String() != want {
			t.Fatal("snapshot has the wrong certificate serial")
		}
	}
	set(e.db.C("certificateOrder"), order.ID, pgdoc.M{"result": acme.Issued})
	pass()
	check(serial)

	h.DeliverCertificates(ctx)
	if found, err := h.certPlaces().Get(ctx, place.ID, &place); err != nil || !found {
		t.Fatalf("certificate place missing after delivery: %v", err)
	}
	if place.Applied != (CertificateVersion{}) || place.Error != "See the custom domain under Functions" {
		t.Fatal("function domain delivery did not stay passive")
	}
	certs, err := h.certRows(ctx)
	if err != nil || len(certs) != 1 {
		t.Fatalf("expected one certificate for alarm checks: %v", err)
	}
	alarmID := certAlarmKey(certs[0].ID, certs[0].generation()) + "/place/" + d.certificateOwner()
	alarmNow := e.domainNow()
	for _, at := range []time.Time{alarmNow, alarmNow.Add(25 * time.Hour)} {
		if err := h.certAlarmPass(ctx, certs, nil, watch, at); err != nil {
			t.Fatal(err)
		}
		if any, err := h.certAlarms().Exists(ctx, pgdoc.M{"_id": alarmID}); err != nil || any {
			t.Errorf("unexpected function domain place alarm after %s: %v", at.Sub(alarmNow), err)
		}
	}

	old := get()
	if old.PublishedUntil == nil || old.CertificateNotAfter == nil || old.PublishedUntil.After(old.LastGoodAt.Add(functionDomainProofTTL)) {
		t.Fatal("publication status was not bounded by DNS proof and material")
	}

	dnsState.Store(1)
	pass()
	check(serial)
	if row := get(); row.ReasonCode != "DNS_UNAVAILABLE" || row.PublishedUntil == nil || !row.PublishedUntil.Equal(*old.PublishedUntil) {
		t.Fatal("resolver timeout either withdrew or extended the previous proof")
	}
	dnsState.Store(0)
	kube.failWrite = true
	pass()
	kube.failWrite = false
	if row := get(); row.ReasonCode != "DELIVERY" || row.PublishedUntil == nil || row.CertificateNotAfter == nil ||
		!row.PublishedUntil.Equal(*old.PublishedUntil) || !row.CertificateNotAfter.Equal(*old.CertificateNotAfter) {
		t.Fatal("failed write advanced publication status")
	}

	// A removal whose audit event hangs is given up, and does not hold up the route of another domain.
	now := e.domainNow()
	if _, err := h.functionDomains().InsertOne(ctx, functionDomain{ID: "lost", FunctionID: native.ID, ProjectID: native.ProjectID, ServiceID: "svc", Hostname: "lost.example.org",
		Claim: "lost.example.org", CreatedAt: now, CheckedAt: &now, WrongSince: new(now.Add(-functionDomainMaxAge))}); err != nil {
		t.Fatal(err)
	}
	blocker, err := e.db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(ctx) }()
	if _, err := blocker.Exec(ctx, `LOCK TABLE "auditEvent" IN SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	pass()
	check(serial)
	if row := get(); row.ReasonCode != "" || row.PublishedUntil == nil || !row.PublishedUntil.After(*old.PublishedUntil) {
		t.Fatalf("a hanging removal held up the route of another domain: %+v", row)
	}
	var lost functionDomain
	if found, err := h.functionDomains().Get(ctx, "lost", &lost); err != nil || !found || lost.DeletingAt != nil || lost.ReasonCode != "DNS_LOST" {
		t.Fatalf("removed without its audit event: %v %v %+v", found, err, lost)
	}
	if err := blocker.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	pass()
	if found, err := h.functionDomains().Get(ctx, "lost", &lost); err != nil || !found || lost.DeletingAt == nil {
		t.Fatalf("kept once its audit event could be stored: %v %v %+v", found, err, lost)
	}
	if _, err := h.functionDomains().DeleteOne(ctx, pgdoc.M{"_id": "lost"}); err != nil {
		t.Fatal(err)
	}

	// A Secret of that name which the installer did not make for this installation gets no keys.
	kept, writes := kube.data, kube.attempts
	for _, labels := range []map[string]any{nil, {"installation": "pi-1"}, {"app.kubernetes.io/managed-by": "proxcloud-platform"},
		{"installation": "pi-2", "app.kubernetes.io/managed-by": "proxcloud-platform"}} {
		kube.labels = labels
		pass()
		if kube.attempts != writes || kube.data != kept {
			t.Fatalf("wrote into a Secret with the labels %v", labels)
		}
	}
	kube.labels = installers

	// A read that fails says nothing about the domain: the published list stays, and so does what the record says of it.
	h.billing = billing.NewRepo(e.db)
	e.project(pgdoc.M{"billingProfileId": "bp"})
	was := get()
	for _, table := range []string{"functions", "project", "billingProfile", "certificatePlace", "lb_certificates", "certificateWatch"} {
		e.unreadable(table, pass)
		if row := get(); kube.attempts != writes || kube.data != kept || row.ReasonCode != was.ReasonCode || !row.PublishedUntil.Equal(*was.PublishedUntil) {
			t.Fatalf("%s could not be read: %d writes, reason %q", table, kube.attempts-writes, row.ReasonCode)
		}
	}
	h.billing = nil
	pass()
	check(serial)
	// A certificate that does not open is a clear no, for its domain alone.
	var sealed lbCertificate
	if found, err := h.lbCerts.Get(ctx, place.CertificateID, &sealed); err != nil || !found {
		t.Fatalf("certificate missing: %v", err)
	}
	set(h.lbCerts, place.CertificateID, pgdoc.M{"sealed": "AAAA"})
	pass()
	check("")
	if get().ReasonCode != "CERT_UNAVAILABLE" {
		t.Fatal("the unreadable certificate was not refused")
	}
	set(h.lbCerts, place.CertificateID, pgdoc.M{"sealed": sealed.Sealed})
	pass()
	check(serial)

	// A Kubernetes conflict rebuilds against current DB state, not the previous encoded snapshot.
	before := kube.attempts
	kube.conflict = func() { e.publicOn("foreign") }
	pass()
	check("")
	if kube.attempts != before+2 || get().ReasonCode != "NOT_ELIGIBLE" {
		t.Fatal("conflict did not reread the Secret and eligibility")
	}
	e.publicOn("p", "foreign")
	set(h.fns, fn.ID, pgdoc.M{"suspended": true})
	pass()
	check("")
	set(h.fns, fn.ID, pgdoc.M{"suspended": false})

	// A renewal retry can still use the store's incumbent. A real store refusal cannot.
	if err := h.certOrder(ctx, place.CertificateID, true); err != nil {
		t.Fatal(err)
	}
	orders, err = h.certOrders.Open(ctx, d.ProjectID)
	if err != nil || len(orders) != 1 {
		t.Fatalf("renewal order missing: %v", err)
	}
	renewal := orders[place.CertificateID]
	set(e.db.C("certificateOrder"), renewal.ID, pgdoc.M{"reason": acme.ReasonUnreachable, "message": domainPrivateDiagnostic})
	pass()
	check(serial)
	if get().ReasonCode != "CA_RETRY" {
		t.Fatal("renewal retry did not give a stable reason")
	}
	set(h.certWatches(), certWatchID, pgdoc.M{"heldSince": e.domainNow()})
	pass()
	check("")
	if get().ReasonCode != "CERT_UNAVAILABLE" {
		t.Fatal("the held certificate was not refused")
	}
	serial = issue(renewal)
	set(h.lbCerts, place.CertificateID, pgdoc.M{"notAfter": e.domainNow().Add(-time.Second)})
	pass()
	check("")
	set(h.lbCerts, place.CertificateID, pgdoc.M{"notAfter": e.domainNow().Add(time.Hour)})
	pass()
	check(serial)
	assertFunctionDomainCertPrivate(e, d, place.CertificateID)
	staleSnapshot := kube.data

	// Conclusive loss is immediate; an unknown result cannot revive it. Long gaps break the retirement clock.
	dnsState.Store(2)
	pass()
	check("")
	if row := get(); row.LastGoodAt != nil || row.WrongSince == nil || row.ReasonCode != "DNS_LOST" {
		t.Fatal("conclusive loss did not withdraw proof")
	}
	dnsState.Store(3)
	pass()
	check("")
	if get().WrongSince != nil {
		t.Fatal("an inconclusive answer did not break continuous mismatch")
	}
	dnsState.Store(2)
	now = e.domainNow()
	set(h.functionDomains(), d.ID, pgdoc.M{"wrongSince": now.Add(-functionDomainMaxAge), "checkedAt": now.Add(-6 * time.Minute)})
	pass()
	if get().DeletingAt != nil {
		t.Fatal("retired after a gap in observation")
	}
	set(h.functionDomains(), d.ID, pgdoc.M{"wrongSince": now.Add(-functionDomainMaxAge), "checkedAt": now.Add(-time.Minute)})
	pass()
	if got := get(); got.DeletingAt == nil || got.Claim == "" {
		t.Fatal("continuous loss did not start retirement with the claim fenced")
	}

	kube.down, kube.data = true, staleSnapshot // the edge goes away still holding an earlier snapshot
	pass()
	if get().DeletingAt == nil {
		t.Fatal("cluster failure changed the fence")
	}
	e.h.sandboxFor = func(*externalservice.ExternalService) (*sandbox.Service, error) {
		return sandbox.NewWithAPI(noSandboxes{}, sandbox.Config{}, "svc"), nil
	}
	// The claim still needs its DNS and certificate, not the project's running VM.
	compute := &buildFake{vms: map[int]*buildFakeVM{500: {pool: "pc-p", status: "running"}}, tasks: map[string]int{},
		reads: map[string]any{"/api2/json/pools/pc-p": pgdoc.M{"poolid": "pc-p", "members": []pgdoc.M{{"type": "qemu", "node": "pve1", "vmid": 500}}}}}
	srv := httptest.NewServer(compute)
	defer srv.Close()
	h.SetProxmox(func(es *externalservice.ExternalService) (*pve.Service, error) {
		return pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "test", Secret: "test"}, es.ID, "pc-")
	})
	dns := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`[]`)) }))
	defer dns.Close()
	providers := e.db.C("externalService")
	if err := providers.Upsert(ctx, "compute", pgdoc.M{"type": "CLOUD", "config": pgdoc.M{"provider": "proxmox"}}); err != nil {
		t.Fatal(err)
	}
	if err := providers.Upsert(ctx, "dns", pgdoc.M{"type": "CLOUD", "config": pgdoc.M{"provider": "powerdns", "apiUrl": dns.URL,
		"nameservers": []string{"ns.example.org"}}, "secret": h.esSvc.EncryptSecret(map[string]any{"apiKey": "test"})}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.cloud.Insert(ctx, &cloud.CloudResource{ProjectID: "p", ServiceID: "compute", ExternalID: "500", Type: cloud.TypeServer}); err != nil {
		t.Fatal(err)
	}
	zone, err := h.cloud.Insert(ctx, &cloud.CloudResource{ProjectID: "p", ServiceID: "dns", ExternalID: "example.org.", Type: cloud.TypeDNSZone})
	if err != nil {
		t.Fatal(err)
	}
	e.project(pgdoc.M{"organizationId": "removing", "status": StatusDeleteInProgress, "services": []pgdoc.M{{"serviceId": "svc"}, {"serviceId": "compute"}, {"serviceId": "dns"}}})
	orgs := org.NewRepo(e.db)
	if _, err := orgs.Insert(ctx, &org.Organization{ID: "removing"}); err != nil {
		t.Fatal(err)
	}
	if err := h.TeardownProject(ctx, "p"); !deletionWaits(err) || !strings.Contains(err.Error(), "release their domains") {
		t.Fatalf("teardown did not respect retirement fence: %v", err)
	}
	if _, deletes := compute.counts(); deletes != 1 {
		t.Fatal("the running VM waited for domain retirement")
	}
	compute.set(func(f *buildFake) { f.reads["/api2/json/pools/pc-p"] = pgdoc.M{"poolid": "pc-p", "members": []any{}} })
	if project, err := h.svc.GetProjectByID(ctx, "p"); err != nil || project.Status != StatusDeleteInProgress {
		t.Fatalf("project left deletion too early: %v", err)
	}
	if rows, err := h.cloud.FindAllByProjectID(ctx, "p"); err != nil || len(rows) != 1 || rows[0].ID != zone.ID {
		t.Fatalf("only the DNS zone should remain during retirement: %v", err)
	}
	if found, err := h.certPlaces().Get(ctx, place.ID, &place); err != nil || !found || place.DeletingAt != nil {
		t.Fatalf("certificate place closed before retirement: %v", err)
	}
	set(h.functionDomains(), d.ID, pgdoc.M{"deletingAt": e.domainNow().Add(-functionDomainFence)})
	// Independent replicas race while the provider's cluster credentials cannot be used.
	var both sync.WaitGroup
	for _, replica := range []*Handler{h, other} {
		both.Go(func() { replica.ReconcileFunctionDomains(ctx) })
	}
	both.Wait()
	for store, filter := range map[*pgdoc.Store]pgdoc.M{
		h.functionDomains(): {"_id": d.ID}, h.certPlaces(): {"owner": d.certificateOwner()}, h.lbCerts: {"_id": place.CertificateID},
	} {
		if any, err := store.Exists(ctx, filter); err != nil || any {
			t.Fatalf("retirement left a row in %s: %v", store.Name(), err)
		}
	}
	if open, err := h.certOrders.Open(ctx, d.ProjectID); err != nil || len(open) != 0 {
		t.Fatalf("retirement left an open order: %v", err)
	}
	if err := h.TeardownProject(ctx, "p"); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.repo.Delete(ctx, "p"); err != nil {
		t.Fatal(err)
	}
	if _, err := orgs.DeleteOrganization(ctx, "removing"); err != nil {
		t.Fatal(err)
	}
	if got := e.fn(native.ID); got.Host != native.Host || got.Exposure != function.ExposurePublic {
		t.Fatal("an unrelated native function changed")
	}
	kube.down = false
	before = kube.attempts
	h.ReconcileFunctionDomains(ctx)
	check("")
	if kube.attempts != before+1 {
		t.Fatal("an applied edge with zero bindings was not scrubbed on recovery")
	}
	// An expired draft at a vanished provider needs neither a client nor a certificate place.
	if _, err := h.functionDomains().InsertOne(ctx, functionDomain{ID: "stale-draft", FunctionID: native.ID,
		ProjectID: native.ProjectID, ServiceID: "missing-provider", CreatedAt: e.domainNow().Add(-8 * 24 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	h.ReconcileFunctionDomains(ctx)
	if any, err := h.functionDomains().Exists(ctx, pgdoc.M{"_id": "stale-draft"}); err != nil || any {
		t.Fatalf("expired draft kept after its provider disappeared: %v", err)
	}
}

// A domain goes by itself only seven days after its CNAME was last right, and each one that goes leaves one audit event.
func TestFunctionDomainExpiry(t *testing.T) {
	e, _ := domainReplicas(t)
	h, ctx, s := e.h, e.ctx, e.h.functionDomains()
	h.SetSDNLock(lock.New(e.db))
	d := e.domain(e.domainFunction("p", "svc"), "api.example.org")
	var state *atomic.Int32
	h.dnsNames, state = domainResolver(t, d)
	for i := range 32 { // the location is full
		id := "taken" + strconv.Itoa(i)
		host := id + ".example.org"
		if _, err := s.InsertOne(ctx, functionDomain{ID: id, FunctionID: id, ServiceID: "svc", ProjectID: "foreign", Hostname: host, Claim: host, CreatedAt: d.CreatedAt}); err != nil {
			t.Fatal(err)
		}
	}
	set := func(id string, fields pgdoc.M) {
		t.Helper()
		if ok, err := s.SetByID(ctx, id, fields, nil); !ok || err != nil {
			t.Fatalf("could not move fixture state: %v", err)
		}
	}
	pass := func(id string) (row functionDomain, found bool) {
		t.Helper()
		h.ReconcileFunctionDomains(ctx)
		found, err := s.Get(ctx, id, &row)
		if err != nil {
			t.Fatal(err)
		}
		return row, found
	}
	now := e.domainNow()
	set(d.ID, pgdoc.M{"createdAt": now.Add(-8 * 24 * time.Hour), "checkedAt": now.Add(-time.Minute), "reasonCode": "EDGE_FULL"})
	if row, found := pass(d.ID); !found || row.ReasonCode != "EDGE_FULL" || row.LastGoodAt == nil || row.removalAt() != nil {
		t.Fatalf("a draft with the right CNAME on a full location: %v %+v", found, row)
	}
	state.Store(3)
	if row, found := pass(d.ID); !found || row.ReasonCode != "DNS_UNAVAILABLE" || row.removalAt() == nil {
		t.Fatalf("one check without an answer: %v %+v", found, row)
	}
	state.Store(2)
	if row, found := pass(d.ID); !found || row.ReasonCode != "DNS_MISSING" {
		t.Fatalf("one check without the CNAME: %v %+v", found, row)
	}
	now = e.domainNow()
	set(d.ID, pgdoc.M{"lastGoodAt": now.Add(-functionDomainMaxAge), "reasonCode": "EDGE_FULL"})
	for _, silent := range []int32{1, 3} { // a timeout and SERVFAIL
		state.Store(silent)
		if row, found := pass(d.ID); !found || row.ReasonCode != "DNS_UNAVAILABLE" {
			t.Fatalf("seven days are over and DNS gives no answer (%d): %v %+v", silent, found, row)
		}
	}
	if _, expired := h.checkFunctionDomainDrafts(ctx, "svc", "", false); len(expired) != 0 { // the provider could not be read
		t.Fatalf("seven days are over and the provider was not read: %+v", expired)
	}

	// A removal that cannot be recorded does not happen, and the next pass makes up for it.
	state.Store(2)
	now = e.domainNow()
	set("taken0", pgdoc.M{"wrongSince": now.Add(-functionDomainMaxAge), "checkedAt": now.Add(-time.Minute)})
	if _, err := e.db.Pool.Exec(ctx, `CREATE FUNCTION refuse_expire() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected'; END $$;
		CREATE TRIGGER refuse_expire BEFORE INSERT ON "auditEvent" FOR EACH ROW WHEN (NEW.doc->>'action' = 'EXPIRE') EXECUTE FUNCTION refuse_expire()`); err != nil {
		t.Fatal(err)
	}
	if row, found := pass(d.ID); !found || row.DeletingAt != nil {
		t.Fatalf("a draft was removed without its audit event: %v %+v", found, row)
	}
	var kept functionDomain
	if found, err := s.Get(ctx, "taken0", &kept); err != nil || !found || kept.DeletingAt != nil {
		t.Fatalf("a proved name was removed without its audit event: %v %v %+v", found, err, kept)
	}
	// As many of them as one pass checks do not keep a later draft, whose CNAME is right by now, from its check.
	for i := range 16 {
		id := "stuck" + strconv.Itoa(i)
		if _, err := s.InsertOne(ctx, functionDomain{ID: id, FunctionID: id, ServiceID: "svc", ProjectID: "foreign", Hostname: id + ".example.org",
			CreatedAt: now.Add(-functionDomainMaxAge), CheckedAt: new(now.Add(-time.Hour))}); err != nil {
			t.Fatal(err)
		}
	}
	state.Store(0) // right for d alone
	pass(d.ID)
	if row, found := pass(d.ID); !found || row.ReasonCode != "EDGE_FULL" {
		t.Fatalf("drafts that cannot be removed kept another one from its check: %v %+v", found, row)
	}
	if n, err := s.Count(ctx, pgdoc.M{"projectId": "foreign", "claim": nil}); err != nil || n != 16 {
		t.Fatalf("drafts removed without their audit events: %d left, %v", n, err)
	}
	if _, err := s.DeleteMany(ctx, pgdoc.M{"projectId": "foreign", "claim": nil}); err != nil {
		t.Fatal(err)
	}
	state.Store(2)
	set(d.ID, pgdoc.M{"lastGoodAt": now.Add(-functionDomainMaxAge)})
	if _, err := e.db.Pool.Exec(ctx, `DROP FUNCTION refuse_expire CASCADE`); err != nil {
		t.Fatal(err)
	}
	if row, found := pass(d.ID); found {
		t.Fatalf("kept seven days after its CNAME was last right: %+v", row)
	}
	if row, found := pass("taken0"); !found || row.DeletingAt == nil {
		t.Fatalf("a proved name kept after seven days of a wrong CNAME: %v %+v", found, row)
	}

	var events []map[string]any // committed with the removals, so there is nothing to wait for
	if err := e.db.C("auditEvent").Find(ctx, pgdoc.M{"action": "EXPIRE"}, &events); err != nil {
		t.Fatal(err)
	}
	expired := map[string]int{}
	for _, ev := range events {
		expired[digAnyStr(ev, "resourceMetadata", "bindingId")]++
	}
	if len(expired) != 2 || expired[d.ID] != 1 || expired["taken0"] != 1 {
		t.Errorf("audit events of the removals: %v", expired)
	}
}

func assertFunctionDomainCertPrivate(e *fnEnv, d functionDomain, cert string) {
	t := e.t
	t.Helper()
	h, ctx := e.h, e.ctx
	newFakeApps(h)
	if _, err := h.CertificateCheck(ctx, d.ProjectID, "app/unrelated/web", CertificateAsk{CertificateID: cert, Names: []string{d.Hostname}}); statusOf(err) != http.StatusBadRequest {
		t.Fatalf("a different place could borrow the scoped certificate: %v", err)
	}
	spec := &pve.LBSpec{Listeners: []pve.LBListener{{Port: 443, Protocol: "tls", Certificates: []string{cert}}}}
	if _, _, why, err := h.lbResolveCerts(ctx, d.ProjectID, nil, spec, true); err != nil || why == "" {
		t.Fatal("a project load balancer could borrow the scoped certificate")
	}
	services := []lbgw.Service{{Annotations: map[string]string{lbgw.OwnPrefix + lbgw.KnobCertificate: cert}}}
	if rows, err := h.lbClusterProjectCerts(ctx, d.ProjectID, services); err != nil || len(rows) != 0 {
		t.Fatal("a Kubernetes Service could borrow the scoped certificate")
	}
	path := "/project/p/certificates"
	for _, req := range []struct{ method, suffix, body string }{
		{"GET", "", ""}, {"GET", "/" + cert, ""}, {"DELETE", "/" + cert, ""},
		{"PUT", "/" + cert, `{"acme":{}}`}, {"POST", "/" + cert + "/renew", `{}`}, {"POST", "/" + cert + "/renew", `{"revokeNow":true}`},
	} {
		code, body := e.raw("owner-p", req.method, path+req.suffix, req.body)
		want := http.StatusNotFound
		if req.suffix == "" {
			want = http.StatusOK
		}
		if code != want || strings.Contains(body, cert) || strings.Contains(body, d.Hostname) || strings.Contains(body, domainPrivateDiagnostic) || strings.Contains(body, "PRIVATE KEY") {
			t.Errorf("scoped certificate exposed or request not refused: %s %d, want %d", req.method, code, want)
		}
	}
}
