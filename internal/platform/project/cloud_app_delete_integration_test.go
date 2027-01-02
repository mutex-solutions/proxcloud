//go:build integration

package project

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/reversedns"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// memZone is a DNS zone in memory. While fail is set its server answers that.
type memZone struct {
	mu   sync.Mutex
	sets map[string][]string // "name type" to its values
	fail error
}

func (z *memZone) list() (out []powerdns.RRSet) {
	for key, values := range z.sets {
		name, typ, _ := strings.Cut(key, " ")
		set := powerdns.RRSet{Name: name, Type: typ, TTL: 300}
		for _, v := range values {
			set.Records = append(set.Records, powerdns.Record{Content: v})
		}
		out = append(out, set)
	}
	return out
}

func (z *memZone) Records(context.Context) ([]powerdns.RRSet, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	return z.list(), z.fail
}

func (z *memZone) Change(_ context.Context, _ []powerdns.RRSet, changes []powerdns.Change) ([]powerdns.RRSet, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	if z.fail != nil {
		return nil, z.fail
	}
	for _, c := range changes {
		key := strings.TrimSuffix(c.Name, ".") + ". " + c.Type
		left := slices.DeleteFunc(slices.Clone(z.sets[key]), func(v string) bool { return slices.Contains(c.Remove, v) })
		if left = append(left, c.Add...); len(left) == 0 {
			delete(z.sets, key)
		} else {
			z.sets[key] = left
		}
	}
	return z.list(), nil
}

func (z *memZone) down(err error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	z.fail = err
}

func (z *memZone) has(name string) bool {
	z.mu.Lock()
	defer z.mu.Unlock()
	return len(z.sets[name+". A"]) > 0
}

var errZoneDown = errors.New("the DNS server does not answer")

type appDeleteFixture struct {
	t      *testing.T
	ctx    context.Context
	db     *pgdoc.DB
	jobs   *durablejobs.Store
	fake   *buildFake
	h, h2  *Handler // two replicas
	es     *externalservice.ExternalService
	zone   *memZone // of project p1
	site   *memZone // of this cloud
	runner *ServerJobRunner

	connection string // the row by which the project has zone
}

func newAppDeleteFixture(t *testing.T) *appDeleteFixture {
	ctx := t.Context()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 50, "p2": 50})
	x := &appDeleteFixture{t: t, ctx: ctx, db: db, jobs: jobs, zone: &memZone{sets: map[string][]string{}}, site: &memZone{sets: map[string][]string{}},
		fake: &buildFake{vms: map[int]*buildFakeVM{9000: {name: "debian", status: "stopped", template: true}}, tasks: map[string]int{}, reads: map[string]any{}}}
	srv := httptest.NewServer(x.fake)
	t.Cleanup(srv.Close)
	x.set("externalService", "svc", pgdoc.M{"config.network": pgdoc.M{"publicNetworks": []pgdoc.M{{"id": "internet", "cidr": "203.0.113.0/24",
		"gateway": "203.0.113.1", "ranges": []string{"203.0.113.10-203.0.113.200"}}}}})
	for _, p := range []string{"p1", "p2"} {
		x.set("project", p, pgdoc.M{"services": []pgdoc.M{{"serviceId": "svc"}}})
	}
	keys, err := textcrypt.NewBlobKeys("key", map[string]string{"key": strings.Repeat("k", 32)})
	x.must(err)
	for _, h := range []**Handler{&x.h, &x.h2} {
		*h = serverJobHandler(ctx, t, db, jobs, srv.URL)
		powerReadHandler(t, ctx, db, *h)
		(*h).SetSDNLock(lock.New(db))
		(*h).SetLBCertificates(db.C("lb_certificates"), keys)
		(*h).dnsNames = dnsnames.NewEngine(db.C("dns_name"), func(_ context.Context, project string) ([]dnsnames.Place, error) {
			if project == dnsnames.Site {
				return []dnsnames.Place{{Key: "site", Name: "cloud.example.", Ending: "cloud.example", Backend: x.site}}, nil
			}
			return []dnsnames.Place{{Key: dnsnames.HostedKey("z1"), Row: x.connection, Name: "example.org.", Backend: x.zone}}, nil
		}, func(context.Context, string) ([]string, error) { return nil, nil })
		x.must((*h).dnsNames.EnsureTable(ctx))
		(*h).SetDNSCredentials(dnsnames.NewCredentials(db.C("dns_credential"), keys))
		x.must((*h).dnsCreds.Store.Ensure(ctx))
		x.must((*h).SetApps(ctx, nil, db, keys))
	}
	newFakeApps(x.h)
	x.must(x.h.cloud.Ensure(ctx))
	x.es, err = x.h.esSvc.Get(ctx, "svc")
	x.must(err)
	x.runner = &ServerJobRunner{Jobs: jobs, Handler: x.h, Workers: 1, Poll: 50 * time.Millisecond, Lease: time.Minute}
	return x
}

func (x *appDeleteFixture) must(err error) {
	x.t.Helper()
	if err != nil {
		x.t.Fatal(err)
	}
}

func (x *appDeleteFixture) set(table, id string, fields pgdoc.M) {
	x.t.Helper()
	ok, err := x.db.C(table).SetByID(x.ctx, id, fields, nil)
	x.must(err)
	if !ok {
		x.t.Fatalf("no %s %s", table, id)
	}
}

func (x *appDeleteFixture) count(table string, filter pgdoc.M) int {
	x.t.Helper()
	n, err := x.db.C(table).Count(x.ctx, filter)
	x.must(err)
	return int(n)
}

// wantCount fails the test unless table has n rows for filter.
func (x *appDeleteFixture) wantCount(what, table string, filter pgdoc.M, n int) {
	x.t.Helper()
	if got := x.count(table, filter); got != n {
		x.t.Fatalf("%s: %d rows in %s, want %d", what, got, table, n)
	}
}

type testApp struct {
	id, name   string
	row        *cloud.CloudResource
	server     *cloud.CloudResource
	vmid, uuid string
	public     *PublicIP
}

// queue records an app whose server was ordered and not built.
func (x *appDeleteFixture) queue(name string) *testApp {
	x.t.Helper()
	pool := &externalservice.PVEPublicNetwork{ID: "vnet1", CIDR: "10.9.0.0/24", Gateway: "10.9.0.1", Ranges: []string{"10.9.0.10-10.9.0.200"}}
	server, _ := queueServerJob(x.ctx, x.t, x.h, "p1", name, func(p *pveServerPlan) { p.Pool = pool })
	id := fmt.Sprintf("%012x", time.Now().UnixNano()&0xffffffffffff)
	now := time.Now().UTC()
	a := &appRow{ID: id, Name: name, App: "site", Status: "INSTALLING", Roles: []appRole{{Name: "web", ServerRowID: server.ID}}}
	row := &cloud.CloudResource{ExternalID: "app-" + id, ProjectID: "p1", ServiceID: "svc", Type: cloud.TypeApp, CreatedAt: &now}
	x.must(setAppRow(row, a))
	row, err := x.h.cloud.Insert(x.ctx, row)
	x.must(err)
	_, err = x.h.appInstances.InsertOne(x.ctx, &appInstance{ID: id, ProjectID: "p1", ServiceID: "svc", RowID: row.ID, Run: appRun{ID: "run", JobID: "job"}})
	x.must(err)
	return &testApp{id: id, name: name, row: row, server: server}
}

// install is an app at rest: its server, its two addresses, its certificate's place, a name of the customer's domain and one
// of this cloud. noted: a run wrote down which VM and which addresses they are.
func (x *appDeleteFixture) install(name string, noted bool) *testApp {
	x.t.Helper()
	app := x.queue(name)
	did, err := x.runner.RunOnce(x.ctx)
	x.must(err)
	app.server, err = x.h.cloud.FindByID(x.ctx, app.server.ID)
	x.must(err)
	if !did || app.server == nil || app.server.PendingCreate() {
		x.t.Fatalf("the server was not built: %+v", app.server)
	}
	app.vmid, app.uuid = app.server.ExternalID, strAny(app.server.Data["pveUUID"])
	if app.uuid == "" {
		x.t.Fatal("the create left no uuid in its row")
	}
	// The row that the create's look at the disks leaves (pveSyncVolumes); the fake has no inventory that it would believe.
	vmid, _ := strconv.Atoi(app.vmid)
	_, err = x.h.cloud.Insert(x.ctx, &cloud.CloudResource{ProjectID: "p1", ServiceID: "svc", ExternalID: "local:vm-" + app.vmid + "-disk-0", Type: cloud.TypeVolume,
		CreatedAt: app.server.CreatedAt, Data: map[string]any{"volume": map[string]any{"vmid": vmid, "pveUUID": app.uuid, "size": 10}}})
	x.must(err)
	app.public, err = x.h.publicIPs.Allocate(allocateFor(x.ctx, app.server.ID), "svc", "p1", app.vmid, publicNIC, x.es.PVENetworkConfig().PublicNetworks[0])
	x.must(err)
	x.dns("p1", "app/"+app.id, name+".example.org", app.public.IP)
	x.dns(dnsnames.Site, "app/"+app.row.ID, name+".cloud.example", app.public.IP)
	if noted {
		a := x.app(app)
		a.Status = "RUNNING"
		a.Roles[0].ServerID, a.Roles[0].UUID = app.vmid, app.uuid
		allocs, err := x.h.publicIPs.ForRow(x.ctx, "p1", app.server.ID)
		x.must(err)
		for _, alloc := range allocs {
			a.Roles[0].Addresses = append(a.Roles[0].Addresses, appAddress{ID: alloc.ID, CreatedAt: *alloc.CreatedAt})
		}
		x.must(x.h.appSave(x.ctx, app.row, a))
	}
	x.wantCount("installed", "pvePublicIp", pgdoc.M{"rowId": app.server.ID}, 2)
	x.wantCount("installed", "cloudResource", pgdoc.M{"type": cloud.TypeVolume, "data.volume.pveUUID": app.uuid}, 1)
	return app
}

func (x *appDeleteFixture) dns(project, owner, name, ip string) {
	x.t.Helper()
	items, err := x.h.DNSNames().Ensure(x.ctx, project, owner, []dnsnames.Want{{FQDN: name, Type: "A", Values: []string{ip}}})
	x.must(err)
	zone := x.zone
	if project == dnsnames.Site {
		zone = x.site
	}
	if !zone.has(name) {
		x.t.Fatalf("%s was not written: %+v", name, items)
	}
}

// app is the row of app as it is stored.
func (x *appDeleteFixture) app(app *testApp) *appRow {
	x.t.Helper()
	row, err := x.h.cloud.FindByID(x.ctx, app.row.ID)
	x.must(err)
	if row == nil {
		x.t.Fatalf("app %s has no row any more", app.name)
	}
	a, err := appOfRow(row)
	x.must(err)
	app.row = row
	return a
}

// del is the customer's delete on a replica.
func (x *appDeleteFixture) del(h *Handler, project string, app *testApp, rc *httpx.RequestContext) *httptest.ResponseRecorder {
	router := chi.NewRouter()
	h.Routes(router)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodDelete, "/project/"+project+"/cloud/"+app.row.ID, nil)
	router.ServeHTTP(w, r.WithContext(httpx.WithRC(x.ctx, rc)))
	return w
}

func (x *appDeleteFixture) wantDel(app *testApp, status int, says string) {
	x.t.Helper()
	if w := x.del(x.h, "p1", app, &httpx.RequestContext{Sub: "alice"}); w.Code != status || !strings.Contains(w.Body.String(), says) {
		x.t.Fatalf("delete of %s: %d %s, want %d %q", app.name, w.Code, w.Body, status, says)
	}
}

func (x *appDeleteFixture) vm(id string) *buildFakeVM {
	x.fake.mu.Lock()
	defer x.fake.mu.Unlock()
	n, _ := strconv.Atoi(id)
	if vm := x.fake.vms[n]; vm != nil {
		c := *vm
		return &c
	}
	return nil
}

// gone checks that nothing of the app is left and that each thing that was billed has its history row.
func (x *appDeleteFixture) gone(app *testApp) {
	x.t.Helper()
	x.wantCount(app.name, "cloudResource", pgdoc.M{"_id": app.row.ID}, 0)
	x.wantCount(app.name, "app_instance", pgdoc.M{"_id": app.id}, 0)
	x.wantCount(app.name, "dns_name", pgdoc.M{"owner": pgdoc.M{"$in": []string{"app/" + app.id, "app/" + app.row.ID}}}, 0)
	x.wantCount(app.name, "cloudResource", pgdoc.M{"_id": app.server.ID}, 0)
	x.wantCount(app.name, "cloudResourceHistory", pgdoc.M{"cloudResourceId": app.row.ID}, 1)
	if app.uuid == "" {
		return
	}
	if vm := x.vm(app.vmid); vm != nil && vm.uuid == app.uuid {
		x.t.Fatalf("the VM of %s is left", app.name)
	}
	if x.zone.has(app.name+".example.org") || x.site.has(app.name+".cloud.example") {
		x.t.Fatalf("a DNS record of %s is left", app.name)
	}
	x.wantCount(app.name, "pvePublicIp", pgdoc.M{"_id": app.public.ID, "createdAt": *app.public.CreatedAt}, 0)
	x.wantCount(app.name, "cloudResourceHistory", pgdoc.M{"cloudResourceId": app.server.ID}, 1)
	x.wantCount(app.name, "cloudResourceHistory", pgdoc.M{"type": cloud.TypeVolume, "data.volume.pveUUID": app.uuid}, 1)
	x.wantCount(app.name, "cloudResourceHistory", pgdoc.M{"type": cloud.TypeFloatingIP, "createdAt": *app.public.CreatedAt}, 1)
	x.wantCount(app.name, "cloudResource", pgdoc.M{"type": pgdoc.M{"$in": []string{cloud.TypeVolume, cloud.TypeFloatingIP}}, "data.volume.pveUUID": app.uuid}, 0)
}

// refuse makes the database refuse one kind of write until the answer is called.
func (x *appDeleteFixture) refuse(table, on, when string) (allow func()) {
	x.t.Helper()
	name := pgx.Identifier{table}.Sanitize()
	_, err := x.db.Pool.Exec(x.ctx, fmt.Sprintf(`CREATE OR REPLACE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected'; END $$;
	CREATE TRIGGER refuse_write BEFORE %s ON %s FOR EACH ROW WHEN (%s) EXECUTE FUNCTION refuse()`, on, name, when))
	x.must(err)
	return func() {
		x.t.Helper()
		_, err := x.db.Pool.Exec(x.ctx, `DROP TRIGGER refuse_write ON `+name)
		x.must(err)
	}
}

func TestAppDelete(t *testing.T) {
	x := newAppDeleteFixture(t)
	alice := &httpx.RequestContext{Sub: "alice"}

	// What the customer has beside the app stays: a record at another name and one beside ours, a security group, a network.
	x.zone.sets["mail.example.org. A"] = []string{"198.51.100.7"}
	for typ, id := range map[string]string{cloud.TypeSecurityGroup: "sg", cloud.TypeNetwork: "net1"} {
		_, err := x.h.cloud.Insert(x.ctx, &cloud.CloudResource{ProjectID: "p1", ServiceID: "svc", ExternalID: id, Type: typ, Data: map[string]any{}})
		x.must(err)
	}

	// Nobody else may, and an app whose server is being built is left as it is.
	building := x.queue("building")
	before := x.app(building)
	for _, c := range []struct {
		project string
		rc      *httpx.RequestContext
		status  int
	}{{"p2", alice, 404}, {"p1", &httpx.RequestContext{Sub: "mallory"}, 404},
		{"p1", &httpx.RequestContext{Sub: "alice", ProjectToken: &httpx.ProjectToken{ProjectID: "p1", Level: "read", ReadRequest: true}}, 403}} {
		if w := x.del(x.h, c.project, building, c.rc); w.Code != c.status {
			t.Fatalf("delete in %s: %d %s, want %d", c.project, w.Code, w.Body, c.status)
		}
	}
	x.wantDel(building, 409, "still being created")
	var in appInstance
	_, err := x.h.appInstances.Get(x.ctx, building.id, &in)
	x.must(err)
	if after := x.app(building); after.Status != before.Status || !after.UpdatedAt.Equal(before.UpdatedAt) || in.Run.JobID != "job" {
		t.Fatalf("a refused delete changed the app: %+v, run %+v", after, in.Run)
	}
	if _, err := x.runner.RunOnce(x.ctx); err != nil {
		t.Fatal(err)
	}

	// The project of the other apps is suspended, and no run has noted this one's server. No meter sample saw any of it.
	first := x.install("first", false)
	// One of its names is in a zone that the portal does not have: that record is the customer's work, and holds nothing back.
	_, err = x.h.DNSNames().Ensure(x.ctx, "p1", "app/"+first.id, []dnsnames.Want{{FQDN: "first.example.org", Type: "A", Values: []string{first.public.IP}},
		{FQDN: "first.example.net", Type: "A", Values: []string{first.public.IP}}})
	x.must(err)
	x.wantCount("names", "dns_name", pgdoc.M{"owner": "app/" + first.id}, 2)
	x.set("project", "p1", pgdoc.M{"status": StatusDisabled})
	x.wantDel(first, 202, "")
	x.gone(first)
	x.set("project", "p1", pgdoc.M{"status": StatusEnabled})
	if !x.zone.has("mail.example.org") {
		t.Fatal("a record of the customer is gone")
	}
	x.wantCount("the customer's own", "cloudResource", pgdoc.M{"externalId": pgdoc.M{"$in": []string{"sg", "net1"}}}, 2)

	// Each write of the delete fails once; the app stays on its page, which has the button, and the next delete ends it.
	x.h.SetAppRuns(true)
	bundle := runManifest(t, "site", true, "web:public")["site"]
	x.must(x.db.WithTx(x.ctx, func(tc context.Context) error { return x.h.appSaveBundle(tc, bundle) }))
	router := chi.NewRouter()
	x.h.Routes(router)
	for _, step := range []struct{ name, table, on, when string }{
		{"run-off", "app_instance", "UPDATE", "true"},
		{"status", "cloudResource", "UPDATE", `NEW.doc->>'type'='APP'`},
		{"name", "dns_name", "DELETE", "true"},
		{"address-row", "cloudResource", "INSERT", `NEW.doc->>'type'='FLOATING_IP'`},
		{"disk", "cloudResourceHistory", "INSERT", `NEW.doc->>'type'='VOLUME'`},
		{"server", "cloudResourceHistory", "INSERT", `NEW.doc->>'type'='SERVER'`},
		{"address", "pvePublicIp", "DELETE", "true"},
		{"address-history", "cloudResourceHistory", "INSERT", `NEW.doc->>'type'='FLOATING_IP'`},
		{"role", "cloudResource", "UPDATE", `NEW.doc->>'type'='APP' AND jsonb_array_length(NEW.doc->'data'->'app'->'roles')=0`},
		{"instance", "app_instance", "DELETE", "true"},
		{"app", "cloudResourceHistory", "INSERT", `NEW.doc->>'type'='APP'`},
	} {
		app := x.install("at-"+step.name, true)
		x.set("app_instance", app.id, pgdoc.M{"bundle": bundle.Digest})
		allow := x.refuse(step.table, step.on, step.when)
		w := x.del(x.h, "p1", app, alice)
		allow()
		if w.Code < 400 {
			t.Fatalf("%s: the delete answered %d although a write failed", step.name, w.Code)
		}
		if strings.Contains(w.Body.String(), "injected") {
			t.Errorf("%s: the answer tells of the database: %s", step.name, w.Body)
		}
		status := x.app(app).Status
		if want := map[bool]string{true: "RUNNING", false: "DELETING"}[step.name == "run-off" || step.name == "status"]; status != want {
			t.Fatalf("%s: the app is %s, want %s", step.name, status, want)
		}
		page := httptest.NewRecorder()
		router.ServeHTTP(page, httptest.NewRequest(http.MethodGet, "/project/p1/apps/"+app.row.ID, nil).WithContext(httpx.WithRC(x.ctx, alice)))
		if page.Code != 200 || !strings.Contains(page.Body.String(), `"status":"`+status+`"`) {
			t.Fatalf("%s: the page of the app: %d %s", step.name, page.Code, page.Body)
		}
		x.wantDel(app, 202, "")
		x.gone(app)
	}
	// Proxmox refuses the destroy, and then the VM is gone without us.
	app := x.install("at-destroy", true)
	x.fake.set(func(f *buildFake) { f.gate = func(r *http.Request) bool { return r.Method != http.MethodDelete } })
	if w := x.del(x.h, "p1", app, alice); w.Code < 400 || x.vm(app.vmid) == nil {
		t.Fatalf("a destroy that was refused: %d", w.Code)
	}
	x.wantCount("after a refused destroy", "pvePublicIp", pgdoc.M{"serverId": app.vmid}, 2)
	x.fake.set(func(f *buildFake) { f.gate = nil; n, _ := strconv.Atoi(app.vmid); delete(f.vms, n) })
	x.wantDel(app, 202, "")
	x.gone(app)

	// The app is gone with the one transaction that archives it: nothing after that may fail the delete and lose its audit event.
	app = x.install("at-second-archive", true)
	_, err = x.db.Pool.Exec(x.ctx, fmt.Sprintf(`CREATE FUNCTION refuse_again() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		IF NOT EXISTS (SELECT FROM "cloudResource" WHERE id='%s') THEN RAISE EXCEPTION 'injected'; END IF; RETURN NULL; END $$;
		CREATE TRIGGER refuse_again BEFORE DELETE ON "cloudResource" FOR EACH STATEMENT EXECUTE FUNCTION refuse_again()`, app.row.ID))
	x.must(err)
	x.wantDel(app, 202, "")
	_, err = x.db.Pool.Exec(x.ctx, `DROP TRIGGER refuse_again ON "cloudResource"`)
	x.must(err)
	x.gone(app)

	// While the DNS does not answer no address goes back, whichever of the two zones it is.
	for name, zone := range map[string]*memZone{"customer": x.zone, "site": x.site} {
		app := x.install("dns-"+name, true)
		zone.down(errZoneDown)
		x.wantDel(app, 409, "DNS record could not be removed yet")
		if a := x.app(app); a.Status != "DELETING" || len(a.Roles) != 1 || !strings.Contains(a.Message, "DNS record") || x.vm(app.vmid) == nil {
			t.Fatalf("with the DNS down: %+v", a)
		}
		x.wantCount("with the DNS down", "pvePublicIp", pgdoc.M{"serverId": app.vmid}, 2)
		zone.down(nil)
		x.wantDel(app, 202, "")
		x.gone(app)
	}
}

// Proxmox gave the number of an app's server to another VM. That VM, its row and its address stay, and the app goes.
func TestAppDeleteLeavesAnotherVMOfItsNumber(t *testing.T) {
	x := newAppDeleteFixture(t)
	for _, project := range []string{"p1", "p2"} {
		app := x.install("taken-"+project, true)
		n, _ := strconv.Atoi(app.vmid)
		x.fake.set(func(f *buildFake) {
			f.vms[n] = &buildFakeVM{name: "other", pool: "pc-" + project, status: "running", uuid: "00000000-0000-4000-a000-000000000001"}
		})
		// The sync has put the new VM in the place of the old one.
		x.must(x.h.cloud.DeleteAndArchive(x.ctx, app.server, time.Now().UTC()))
		disks, err := x.h.cloud.FindByServiceProjectAndType(x.ctx, "svc", "p1", cloud.TypeVolume)
		x.must(err)
		for i := range disks {
			x.must(x.h.cloud.DeleteAndArchive(x.ctx, &disks[i], time.Now().UTC()))
		}
		other, err := x.h.cloud.Insert(x.ctx, &cloud.CloudResource{ProjectID: project, ServiceID: "svc", ExternalID: app.vmid, Type: cloud.TypeServer,
			Data: map[string]any{"server": map[string]any{"name": "other", "status": "ACTIVE"}, "pveUUID": "00000000-0000-4000-a000-000000000001"}})
		x.must(err)
		pn := x.es.PVENetworkConfig().PublicNetworks[0]
		now := time.Now().UTC()
		theirs := PublicIP{ID: "svc/internet/203.0.113.199", ServiceID: "svc", NetworkID: pn.ID, IP: "203.0.113.199", Prefix: 24, ProjectID: project, ServerID: app.vmid, NIC: "net2", CreatedAt: &now}
		_, err = x.db.C("pvePublicIp").InsertOne(x.ctx, theirs)
		x.must(err)

		// No sample saw the app's address, which is billed all the same, and once, also when its row cannot be ended at first.
		allow := x.refuse("cloudResourceHistory", "INSERT", `NEW.doc->>'type'='FLOATING_IP'`)
		if w := x.del(x.h, "p1", app, &httpx.RequestContext{Sub: "alice"}); w.Code < 400 {
			t.Fatalf("the delete answered %d although the address's row stayed", w.Code)
		}
		allow()
		x.wantDel(app, 202, "")
		x.gone(app)
		if vm := x.vm(app.vmid); vm == nil || vm.status != "running" {
			t.Fatalf("the VM of %s that has the number now was touched: %+v", project, vm)
		}
		x.wantCount("the other VM's row", "cloudResource", pgdoc.M{"_id": other.ID}, 1)
		x.wantCount("the other VM's address", "pvePublicIp", pgdoc.M{"_id": theirs.ID}, 1)
		x.wantCount("the app's addresses", "pvePublicIp", pgdoc.M{"serverId": app.vmid}, 1)
		_, err = x.db.C("pvePublicIp").DeleteByID(x.ctx, theirs.ID)
		x.must(err)
		x.must(x.h.cloud.DeleteAndArchive(x.ctx, other, now))
		x.fake.set(func(f *buildFake) { delete(f.vms, n) })
	}

	// An address that was released and given out again under the same number is another allocation.
	app := x.install("again", true)
	a := x.app(app)
	again := app.public.CreatedAt.Add(time.Second)
	x.set("pvePublicIp", app.public.ID, pgdoc.M{"createdAt": again})
	x.must(x.h.publicIPs.ReleaseExact(x.ctx, "p1", app.vmid, a.Roles[0].Addresses))
	x.wantCount("given out again", "pvePublicIp", pgdoc.M{"serverId": app.vmid}, 1)
}

func TestAppDeleteSettlesFailedCreates(t *testing.T) {
	x := newAppDeleteFixture(t)
	const uuid = "00000000-0000-4000-b000-000000000001"
	old := time.Now().Add(-pve.BuildingGrace() - time.Minute).UTC()
	build := func(vmid int, id string, began time.Time) func(*testing.T, *testApp, string) pgdoc.M {
		return func(_ *testing.T, _ *testApp, name string) pgdoc.M {
			return pgdoc.M{"buildName": name, "vmid": vmid, "uuid": id, "uuidBuild": name, "started": began}
		}
	}
	for _, c := range []struct {
		name   string
		fields func(*testing.T, *testApp, string) pgdoc.M // of the build when its job died; nil: refused before the clone
		vm     *buildFakeVM                               // under 700; the name "build" stands for the build name
		first  int                                        // what the first delete answers
		then   func(f *buildFake)                         // what happens before the second
		stays  bool                                       // the VM is not ours
		unread bool                                       // the row does not say what to look for
	}{
		{name: "refused", first: 202},
		{name: "no-answer-new", fields: build(0, "", time.Now().UTC()), first: 409},
		{name: "no-answer-old", fields: build(0, "", old), first: 202},
		{name: "clone-found", fields: build(0, "", time.Now().UTC()), vm: &buildFakeVM{name: "build", uuid: uuid}, first: 202},
		{name: "clone-busy", fields: build(700, "", time.Now().UTC()), vm: &buildFakeVM{name: "build", uuid: uuid, lock: "clone"}, first: 409,
			then: func(f *buildFake) { f.vms[700].lock = "" }},
		{name: "number-free", fields: build(700, uuid, time.Now().UTC()), first: 202},
		{name: "renamed", fields: build(700, uuid, time.Now().UTC()), vm: &buildFakeVM{name: "renamed", uuid: uuid, status: "running"}, first: 202},
		{name: "taken-new", fields: build(700, uuid, time.Now().UTC()), vm: &buildFakeVM{name: "other", uuid: "00000000-0000-4000-b000-000000000002"}, first: 409, stays: true},
		{name: "taken-old", fields: build(700, uuid, old), vm: &buildFakeVM{name: "other", uuid: "00000000-0000-4000-b000-000000000002"}, first: 202, stays: true},
		{name: "replaced-new", fields: build(700, uuid, time.Now().UTC()), vm: &buildFakeVM{name: "build", uuid: "00000000-0000-4000-b000-000000000002"}, first: 409, stays: true},
		{name: "replaced-old", fields: build(700, uuid, old), vm: &buildFakeVM{name: "build", uuid: "00000000-0000-4000-b000-000000000002"}, first: 202, stays: true},
		{name: "older-release", unread: true, fields: func(_ *testing.T, _ *testApp, name string) pgdoc.M {
			return pgdoc.M{"buildName": name, "vmid": 700, "started": old}
		}, vm: &buildFakeVM{name: "older-release", uuid: uuid}, first: 409, stays: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			x.t = t
			app := x.queue(c.name)
			buildName := pve.NewBuildName()
			code := "cleaned_up"
			if c.fields == nil {
				code = "project_refused"
				x.set("project", "p1", pgdoc.M{"status": StatusDisabled})
				_, err := x.runner.RunOnce(x.ctx)
				x.must(err)
				x.set("project", "p1", pgdoc.M{"status": StatusEnabled})
			} else {
				x.set("pveServerBuild", app.server.ExternalID, c.fields(t, app, buildName))
				_, err := x.db.Pool.Exec(x.ctx, `UPDATE durable_job SET state='dead',attempts=max_attempts,last_error='lease_expired',finished_at=clock_timestamp() WHERE id::text=$1`, app.server.Data["jobId"])
				x.must(err)
				did, err := x.runner.CleanupDead(x.ctx)
				x.must(err)
				if !did {
					t.Fatal("the dead create was not ended")
				}
			}
			server, err := x.h.cloud.FindByID(x.ctx, app.server.ID)
			x.must(err)
			_, kept := server.Data["createBuild"]
			if server.Data["createFailure"] != code || (server.Data["createUncertain"] == true) != (c.fields != nil) || kept != (c.fields != nil && !c.unread) {
				t.Fatalf("the failed create left %+v", server.Data)
			}
			if c.vm != nil {
				vm := *c.vm
				vm.pool = "pc-p1"
				if vm.name == "build" {
					vm.name = buildName
				}
				x.fake.set(func(f *buildFake) { f.vms[700] = &vm })
			}
			// The address the build took, by a replica whose clock is ahead, and one of whoever has the number.
			at := time.Now().UTC().Add(10 * time.Second)
			mine := pgdoc.M{"rowId": app.server.ID}
			_, err = x.db.C("pvePublicIp").InsertOne(x.ctx, PublicIP{ID: "svc/vnet1/10.9.0.99", ServiceID: "svc", NetworkID: "vnet1", IP: "10.9.0.99", ProjectID: "p1", ServerID: "700", NIC: "net0", RowID: app.server.ID, CreatedAt: &at})
			x.must(err)
			if c.stays {
				_, err = x.db.C("pvePublicIp").InsertOne(x.ctx, PublicIP{ID: "svc/vnet1/10.9.0.98", ServiceID: "svc", NetworkID: "vnet1", IP: "10.9.0.98", ProjectID: "p1", ServerID: "700", NIC: "net0", CreatedAt: &at})
				x.must(err)
			}

			x.wantDel(app, c.first, "")
			if c.first != 202 {
				if a := x.app(app); a.Status != "DELETING" || len(a.Roles) != 1 {
					t.Fatalf("not settled, and the app is %+v", a)
				}
				x.wantCount("not settled", "cloudResource", pgdoc.M{"_id": app.server.ID}, 1)
				x.wantCount("not settled", "pvePublicIp", mine, 1)
			}
			if c.then != nil {
				x.fake.set(c.then)
				x.wantDel(app, 202, "")
			}
			if (x.vm("700") != nil) != c.stays {
				t.Fatalf("the VM under the number: %+v", x.vm("700"))
			}
			if c.first == 202 || c.then != nil {
				x.gone(app)
				x.wantCount("settled", "pvePublicIp", mine, 0)
			}
			if c.stays {
				x.wantCount("another VM's address", "pvePublicIp", pgdoc.M{"_id": "svc/vnet1/10.9.0.98"}, 1)
			}
			x.fake.set(func(f *buildFake) { delete(f.vms, 700) })
			_, err = x.db.C("pvePublicIp").DeleteMany(x.ctx, pgdoc.M{"serverId": "700"})
			x.must(err)
		})
	}
}

// renamed is an app whose create failed after its VM had got its name, and the rows that the sync then made for that VM.
func (x *appDeleteFixture) renamed(name string) *testApp {
	x.t.Helper()
	app := x.queue(name)
	app.vmid, app.uuid = "700", "00000000-0000-4000-c000-"+app.id
	x.set("pveServerBuild", app.server.ExternalID, pgdoc.M{"buildName": "pc-build-1700000000-0123456789ab", "vmid": 700, "uuid": app.uuid,
		"uuidBuild": "pc-build-1700000000-0123456789ab", "started": time.Now().UTC()})
	_, err := x.db.Pool.Exec(x.ctx, `UPDATE durable_job SET state='dead',attempts=max_attempts,last_error='lease_expired',finished_at=clock_timestamp() WHERE id::text=$1`, app.server.Data["jobId"])
	x.must(err)
	x.fake.set(func(f *buildFake) {
		f.vms[700] = &buildFakeVM{name: name, pool: "pc-p1", status: "running", uuid: app.uuid}
	})
	for _, row := range []*cloud.CloudResource{
		{ExternalID: "700", Type: cloud.TypeServer, Data: map[string]any{"server": map[string]any{"name": name}, "pveUUID": app.uuid}},
		{ExternalID: "local:vm-700-disk-0", Type: cloud.TypeVolume, Data: map[string]any{"volume": map[string]any{"vmid": 700, "pveUUID": app.uuid, "size": 10}}},
	} {
		now := time.Now().UTC()
		row.ProjectID, row.ServiceID, row.CreatedAt = "p1", "svc", &now
		_, err := x.h.cloud.Insert(x.ctx, row)
		x.must(err)
	}
	return app
}

func (x *appDeleteFixture) renamedGone(app *testApp) {
	x.t.Helper()
	x.wantCount(app.name, "cloudResource", pgdoc.M{"_id": app.row.ID}, 0)
	for typ, path := range map[string]string{cloud.TypeServer: "data.pveUUID", cloud.TypeVolume: "data.volume.pveUUID"} {
		x.wantCount(app.name+" "+typ, "cloudResource", pgdoc.M{"type": typ, path: app.uuid}, 0)
		x.wantCount(app.name+" "+typ, "cloudResourceHistory", pgdoc.M{"type": typ, path: app.uuid}, 1)
	}
	if vm := x.vm("700"); vm != nil && vm.uuid == app.uuid {
		x.t.Fatalf("%s: its VM is left", app.name)
	}
}

// The VM of a failed create had its name already and has rows of its own. They go with it, also when the delete stops
// between the VM and the rows, and also when the sync let the row of the create go before the delete came.
func TestAppDeleteSettlesARenamedVM(t *testing.T) {
	x := newAppDeleteFixture(t)
	dead := func() {
		x.t.Helper()
		did, err := x.runner.CleanupDead(x.ctx)
		x.must(err)
		if !did {
			x.t.Fatal("the dead create was not ended")
		}
	}
	for _, typ := range []string{cloud.TypeServer, cloud.TypeVolume} {
		for _, taken := range []bool{false, true} {
			app := x.renamed(fmt.Sprintf("stop-%s-%v", strings.ToLower(typ), taken))
			dead()
			allow := x.refuse("cloudResourceHistory", "INSERT", `NEW.doc->>'type'='`+typ+`'`)
			if w := x.del(x.h, "p1", app, &httpx.RequestContext{Sub: "alice"}); w.Code < 400 {
				t.Fatalf("%s: %d although a row stayed", app.name, w.Code)
			}
			allow()
			if x.vm("700") != nil {
				t.Fatal("the first delete did not reach the rows")
			}
			if taken { // and the number is another VM's by the second delete, which is long after the create
				server, err := x.h.cloud.FindByID(x.ctx, app.server.ID)
				x.must(err)
				server.Data["createBuild"].(map[string]any)["started"] = time.Now().Add(-pve.BuildingGrace() - time.Minute).UTC()
				_, err = x.h.cloud.SetPendingData(x.ctx, server, server.Data, time.Now().UTC())
				x.must(err)
				x.fake.set(func(f *buildFake) {
					f.vms[700] = &buildFakeVM{name: "other", pool: "pc-p2", status: "running", uuid: "00000000-0000-4000-c000-000000000001"}
				})
			}
			x.wantDel(app, 202, "")
			x.renamedGone(app)
			if (x.vm("700") != nil) != taken {
				t.Fatalf("the other VM of the number: %+v", x.vm("700"))
			}
			x.fake.set(func(f *buildFake) { delete(f.vms, 700) })
		}
	}

	letGo := func(app *testApp) {
		x.t.Helper()
		server, err := x.h.cloud.FindByID(x.ctx, app.server.ID)
		x.must(err)
		x.must(x.h.cloud.DeleteAndArchive(x.ctx, server, time.Now().UTC()))
	}
	app := x.renamed("row-gone")
	dead()
	letGo(app)
	x.wantDel(app, 202, "")
	x.renamedGone(app)

	// The row went first, and the create ended after it.
	app = x.renamed("row-gone-first")
	letGo(app)
	x.wantDel(app, 409, "not known yet")
	if x.vm("700") == nil || len(x.app(app).Roles) != 1 {
		t.Fatal("something was settled on no evidence")
	}
	dead()
	x.wantDel(app, 202, "")
	x.renamedGone(app)

	// A create that ends well without its row leaves the same word.
	app = x.queue("made-without-row")
	letGo(app)
	server, err := x.h.cloud.FindArchived(x.ctx, app.server.ID, "p1", "svc", cloud.TypeServer)
	x.must(err)
	b := pveServerBuild{}
	_, err = x.h.serverBuilds.Get(x.ctx, app.server.ExternalID, &b)
	x.must(err)
	b.BuildName, b.VMID, b.UUID, b.UUIDBuild, b.Started = "pc-build-1700000000-0123456789ac", 701, "u", "pc-build-1700000000-0123456789ac", time.Now().UTC()
	job, err := x.jobs.ClaimKinds(x.ctx, time.Minute, []string{durablejobs.ServerCreate})
	x.must(err)
	made := &cloud.CloudResource{ExternalID: "701", ProjectID: "p1", ServiceID: "svc", Type: cloud.TypeServer, Data: map[string]any{"pveUUID": "u"}}
	x.must(x.h.finishServerJob(x.ctx, x.jobs, job, &b, server, made, x.es, &Project{ID: "p1"}))
	server, err = x.h.cloud.FindArchived(x.ctx, app.server.ID, "p1", "svc", cloud.TypeServer)
	x.must(err)
	if left, _ := server.Data["createBuild"].(map[string]any); left["uuid"] != "u" || intAny(left["vmid"]) != 701 {
		t.Fatalf("the archive says %+v", server.Data)
	}
}

// An app whose DNS record stands keeps its addresses when its VM is gone and another app of the project has the number:
// neither that app's delete nor the sweep of addresses without a VM gives them back.
func TestAppDeleteLeavesAnotherAppsAddresses(t *testing.T) {
	for _, noted := range []bool{true, false} {
		x := newAppDeleteFixture(t)
		first := x.install("first", noted)
		x.site.down(errZoneDown)
		x.wantDel(first, 409, "DNS record could not be removed yet")
		x.fake.set(func(f *buildFake) { n, _ := strconv.Atoi(first.vmid); delete(f.vms, n) })
		old, err := x.h.cloud.FindByID(x.ctx, first.server.ID)
		x.must(err)
		gone, err := x.h.cloud.DeleteAndArchiveIfUnchanged(x.ctx, old, time.Now().UTC())
		x.must(err)
		if !gone {
			t.Fatal("the row of the first app's VM was not archived")
		}
		disk, err := x.h.cloud.FindByServiceIDAndExternalID(x.ctx, "svc", "local:vm-"+first.vmid+"-disk-0")
		x.must(err)
		x.must(x.h.cloud.DeleteAndArchive(x.ctx, disk, time.Now().UTC()))
		x.site.down(nil)
		second := x.install("second", noted)
		if second.vmid != first.vmid || second.uuid == first.uuid {
			t.Fatalf("the second app has VM %s, want the number %s", second.vmid, first.vmid)
		}
		x.h.SetReverseDNS(reversedns.New(x.db))
		x.must(x.h.reverseDNS.EnsureTables(x.ctx))
		project, err := x.h.svc.repo.FindByID(x.ctx, "p1")
		x.must(err)
		addresses, err := x.h.publicAddressViews(x.ctx, project)
		x.must(err)
		if len(addresses) != 2 || addresses[0].IP != first.public.IP || addresses[0].Resource.ID != "" ||
			addresses[0].Resource.Name != "" || addresses[1].Resource.ID != second.vmid {
			t.Fatalf("a retained address followed the VM number: %+v", addresses)
		}
		x.wantDel(second, 202, "")
		x.gone(second)

		mine := pgdoc.M{"rowId": first.server.ID}
		x.wantCount("held by the DNS record", "pvePublicIp", mine, 2)
		released, err := x.h.publicIPs.ReleaseIfUnchanged(x.ctx, *first.public, old)
		x.must(err)
		x.must(x.h.publicIPs.ReleaseServer(x.ctx, "svc", first.vmid))
		x.must(x.h.publicIPs.ReleaseNIC(x.ctx, "svc", first.vmid, publicNIC))
		x.wantCount("held by the DNS record", "pvePublicIp", mine, 2)
		if released {
			t.Fatal("the sweep says that it gave the address back")
		}
		x.wantDel(first, 202, "")
		x.gone(first)
		x.wantCount("after the delete", "pvePublicIp", mine, 0)
	}
}

// The delete of an old address waits for the file shares, and a new app gets the number of its VM meanwhile. The old address
// goes back, and the new app keeps its own.
func TestAddressDeleteLeavesTheNextServerOfItsNumber(t *testing.T) {
	x := newAppDeleteFixture(t)
	pn := x.es.PVENetworkConfig().PublicNetworks[0]
	old, err := x.h.publicIPs.Allocate(x.ctx, "svc", "p1", "500", publicNIC, pn)
	x.must(err)
	x.must(x.h.lbAddressRows(x.ctx, x.es, &Project{ID: "p1"}, "500"))
	row, err := x.h.cloud.FindByServiceIDAndExternalID(x.ctx, "svc", FloatingIPRow(*old, "").ExternalID)
	x.must(err)

	var app *testApp
	x.h.publicIPs.guard = func(_ context.Context, _ string, _ []PublicIP, release func() error) error {
		if app == nil {
			app = x.install("next", true)
		}
		return release()
	}
	x.wantDel(&testApp{name: "the old address", row: row}, 202, "")
	if app == nil || app.vmid != "500" {
		t.Fatalf("the new app did not get the number during the delete: %+v", app)
	}
	x.wantCount("the old address", "pvePublicIp", pgdoc.M{"_id": old.ID}, 0)
	x.wantCount("the new app's", "pvePublicIp", pgdoc.M{"rowId": app.server.ID}, 2)
	x.wantDel(app, 202, "")
	x.gone(app)
}

// The VM of an old address is gone, and another server of the project has its number. Whoever the address was for, its delete
// leaves the new server's public NIC and addresses alone. An address that an app holds for its DNS record stays too.
func TestAddressDeleteLeavesTheServerThatHasItsNumber(t *testing.T) {
	x := newAppDeleteFixture(t)
	proj, pn := &Project{ID: "p1"}, x.es.PVENetworkConfig().PublicNetworks[0]
	app := x.install("held", true)
	n, _ := strconv.Atoi(app.vmid)
	row := func(a *PublicIP) *testApp {
		t.Helper()
		x.must(x.h.lbAddressRows(x.ctx, x.es, proj, a.ServerID))
		r, err := x.h.cloud.FindByServiceIDAndExternalID(x.ctx, "svc", FloatingIPRow(*a, "").ExternalID)
		x.must(err)
		if r == nil {
			t.Fatalf("no row for %s", a.IP)
		}
		return &testApp{name: a.IP, row: r}
	}
	held := row(app.public)
	plain, err := x.h.publicIPs.Allocate(allocateFor(x.ctx, "an-earlier-server"), "svc", "p1", app.vmid, publicNIC, pn)
	x.must(err)
	older, err := x.h.publicIPs.Allocate(x.ctx, "svc", "p1", app.vmid, publicNIC, pn) // by a release that did not note the server
	x.must(err)
	x.must(x.h.cloud.DeleteAndArchive(x.ctx, app.server, time.Now().UTC()))
	now := time.Now().UTC()
	next, err := x.h.cloud.Insert(x.ctx, &cloud.CloudResource{ProjectID: "p1", ServiceID: "svc", ExternalID: app.vmid, Type: cloud.TypeServer, CreatedAt: &now,
		Data: map[string]any{"server": map[string]any{"name": "next", "status": "ACTIVE"}, "pveUUID": "00000000-0000-4000-a000-000000000001"}})
	x.must(err)
	theirs, err := x.h.publicIPs.Allocate(allocateFor(x.ctx, next.ID), "svc", "p1", app.vmid, publicNIC, pn)
	x.must(err)
	x.fake.set(func(f *buildFake) {
		f.vms[n] = &buildFakeVM{name: "next", pool: "pc-p1", status: "running", uuid: "00000000-0000-4000-a000-000000000001",
			config: map[string]any{"net1": "virtio=BC:24:11:00:00:02,bridge=internet,firewall=1", "ipconfig1": "ip=" + theirs.IP + "/24"}}
	})
	untouched := func(what string) {
		t.Helper()
		if vm := x.vm(app.vmid); vm == nil || vm.config["net1"] == nil || vm.config["ipconfig1"] != "ip="+theirs.IP+"/24" {
			t.Fatalf("%s: the new server lost its public NIC: %+v", what, vm)
		}
		x.wantCount(what, "pvePublicIp", pgdoc.M{"_id": theirs.ID}, 1)
		x.wantCount(what, "pvePublicIp", pgdoc.M{"rowId": app.server.ID}, 2)
	}
	x.wantDel(held, 409, "belongs to app held")
	untouched("an address of the app")
	for what, old := range map[string]*PublicIP{"an address of an earlier server": plain, "an address of an older release": older} {
		x.wantDel(row(old), 202, "")
		untouched(what)
		x.wantCount(what, "pvePublicIp", pgdoc.M{"_id": old.ID}, 0)
	}
	// Its own address still goes with its NIC.
	x.wantDel(row(theirs), 202, "")
	if vm := x.vm(app.vmid); vm.config["net1"] != nil {
		t.Fatalf("the NIC stayed: %+v", vm)
	}
	x.wantCount("its own", "pvePublicIp", pgdoc.M{"_id": theirs.ID}, 0)
	x.wantCount("its own", "pvePublicIp", pgdoc.M{"rowId": app.server.ID}, 2)
}

// A server of the project was deleted outside the portal and another one got its number. The sync has not been there yet: the
// SERVER row is still the old server's, whose address is deleted now. The new server keeps its public NIC.
func TestAddressDeleteBeforeTheSyncSeesTheNextServer(t *testing.T) {
	for name, config := range map[string]map[string]any{
		"its own address": {"net1": "virtio=BC:24:11:00:00:02,bridge=internet,firewall=1", "ipconfig1": "ip=203.0.113.99/24"},
		"no address":      {"net1": "virtio=BC:24:11:00:00:02,bridge=internet,firewall=1"},
		"another network": {"net1": "virtio=BC:24:11:00:00:02,bridge=vmbr7,firewall=1"},
	} {
		t.Run(name, func(t *testing.T) {
			x := newAppDeleteFixture(t)
			now := time.Now().UTC()
			server, err := x.h.cloud.Insert(x.ctx, &cloud.CloudResource{ProjectID: "p1", ServiceID: "svc", ExternalID: "500", Type: cloud.TypeServer, CreatedAt: &now,
				Data: map[string]any{"server": map[string]any{"name": "old", "status": "ACTIVE"}, "pveUUID": "00000000-0000-4000-a000-000000000001"}})
			x.must(err)
			old, err := x.h.publicIPs.Allocate(allocateFor(x.ctx, server.ID), "svc", "p1", "500", publicNIC, x.es.PVENetworkConfig().PublicNetworks[0])
			x.must(err)
			if name == "another network" {
				config["ipconfig1"] = "ip=" + old.IP + "/24"
			}
			x.must(x.h.lbAddressRows(x.ctx, x.es, &Project{ID: "p1"}, "500"))
			row, err := x.h.cloud.FindByServiceIDAndExternalID(x.ctx, "svc", FloatingIPRow(*old, "").ExternalID)
			x.must(err)
			touched := 0
			x.fake.set(func(f *buildFake) {
				f.vms[500] = &buildFakeVM{name: "next", pool: "pc-p1", status: "running", uuid: "00000000-0000-4000-a000-000000000002", config: config}
				f.gate = func(r *http.Request) bool {
					if r.Method != http.MethodGet && strings.Contains(r.URL.Path, "/qemu/500/") {
						touched++
					}
					return true
				}
			})
			x.wantDel(&testApp{name: "the old address", row: row}, 202, "")
			if vm := x.vm("500"); touched != 0 || vm.config["net1"] == nil {
				t.Fatalf("%d writes on the new server, which has %v", touched, vm.config)
			}
			x.wantCount("the old address", "pvePublicIp", pgdoc.M{"_id": old.ID}, 0)
		})
	}
}

// The number of the server was one of another project's, and an address of that project is still under it. Neither the
// delete of the server's own address nor a detach gives that one back, nor one that the server itself does not have.
func TestPublicNICDetachLeavesOtherAllocations(t *testing.T) {
	for _, action := range []bool{false, true} {
		x := newAppDeleteFixture(t)
		pn := x.es.PVENetworkConfig().PublicNetworks[0]
		now := time.Now().UTC()
		server, err := x.h.cloud.Insert(x.ctx, &cloud.CloudResource{ProjectID: "p1", ServiceID: "svc", ExternalID: "500", Type: cloud.TypeServer, CreatedAt: &now,
			Data: map[string]any{"server": map[string]any{"name": "web", "status": "ACTIVE"}, "pveUUID": "00000000-0000-4000-a000-000000000001"}})
		x.must(err)
		theirs, err := x.h.publicIPs.Allocate(x.ctx, "svc", "p2", "500", publicNIC, pn)
		x.must(err)
		earlier, err := x.h.publicIPs.Allocate(allocateFor(x.ctx, "an-earlier-server"), "svc", "p1", "500", publicNIC, pn)
		x.must(err)
		own, err := x.h.publicIPs.Allocate(allocateFor(x.ctx, server.ID), "svc", "p1", "500", publicNIC, pn)
		x.must(err)
		x.must(x.h.lbAddressRows(x.ctx, x.es, &Project{ID: "p1"}, "500"))
		x.fake.set(func(f *buildFake) {
			f.vms[500] = &buildFakeVM{name: "web", pool: "pc-p1", status: "running", uuid: "00000000-0000-4000-a000-000000000001",
				config: map[string]any{"net1": "virtio=BC:24:11:00:00:02,bridge=internet,firewall=1", "ipconfig1": "ip=" + own.IP + "/24"}}
		})
		if action {
			router := chi.NewRouter()
			x.h.Routes(router)
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/project/p1/cloud/"+server.ID+"/action", strings.NewReader(`{"action":"DETACH_PUBLIC_NETWORK"}`))
			if router.ServeHTTP(w, r.WithContext(httpx.WithRC(x.ctx, &httpx.RequestContext{Sub: "alice"}))); w.Code != 200 {
				t.Fatalf("detach: %d %s", w.Code, w.Body)
			}
		} else {
			row, err := x.h.cloud.FindByServiceIDAndExternalID(x.ctx, "svc", FloatingIPRow(*own, "").ExternalID)
			x.must(err)
			x.wantDel(&testApp{name: "its own address", row: row}, 202, "")
		}
		if vm := x.vm("500"); vm.config["net1"] != nil {
			t.Fatalf("the NIC stayed: %v", vm.config)
		}
		x.wantCount("its own", "pvePublicIp", pgdoc.M{"_id": own.ID}, 0)
		x.wantCount("the other project's", "pvePublicIp", pgdoc.M{"_id": theirs.ID}, 1)
		x.wantCount("an earlier server's", "pvePublicIp", pgdoc.M{"_id": earlier.ID}, 1)
	}
}

// The build of another server takes the number, and an address under it, after the delete of an old address has read what is
// under the number and before it gives anything back.
func TestAddressDeleteLeavesABuildThatComesBetween(t *testing.T) {
	x := newAppDeleteFixture(t)
	old, err := x.h.publicIPs.Allocate(x.ctx, "svc", "p1", "500", publicNIC, x.es.PVENetworkConfig().PublicNetworks[0])
	x.must(err)
	x.must(x.h.lbAddressRows(x.ctx, x.es, &Project{ID: "p1"}, "500"))
	row, err := x.h.cloud.FindByServiceIDAndExternalID(x.ctx, "svc", FloatingIPRow(*old, "").ExternalID)
	x.must(err)
	var once sync.Once
	var built error
	x.fake.set(func(f *buildFake) {
		f.gate = func(r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, "/cluster/resources") { // the look for the VM, between the two
				once.Do(func() {
					now := time.Now().UTC()
					_, built = x.db.C("pvePublicIp").InsertOne(x.ctx, PublicIP{ID: "svc/vnet1/10.9.0.99", ServiceID: "svc", NetworkID: "vnet1", IP: "10.9.0.99",
						ProjectID: "p1", ServerID: "500", NIC: privateNIC, RowID: "next", CreatedAt: &now})
				})
			}
			return true
		}
	})
	x.wantDel(&testApp{name: "the old address", row: row}, 202, "")
	x.must(built)
	x.wantCount("the old address", "pvePublicIp", pgdoc.M{"_id": old.ID}, 0)
	x.wantCount("the new build's", "pvePublicIp", pgdoc.M{"rowId": "next"}, 1)
}

// The next run of a create removes its own clone. Another VM that has the clone's name and number stays.
func TestServerCreateJobLeavesAReplacementOfItsClone(t *testing.T) {
	x := newAppDeleteFixture(t)
	app := x.queue("again")
	buildName := pve.NewBuildName()
	x.set("pveServerBuild", app.server.ExternalID, pgdoc.M{"buildName": buildName, "vmid": 700, "uuid": "00000000-0000-4000-d000-000000000001",
		"uuidBuild": buildName, "started": time.Now().UTC()})
	x.fake.set(func(f *buildFake) {
		f.vms[700] = &buildFakeVM{name: buildName, pool: "pc-p1", status: "running", uuid: "00000000-0000-4000-d000-000000000002"}
	})
	_, err := x.runner.RunOnce(x.ctx)
	x.must(err)
	if vm := x.vm("700"); vm == nil || vm.status != "running" {
		t.Fatalf("the other VM was touched: %+v", vm)
	}
	server, err := x.h.cloud.FindByID(x.ctx, app.server.ID)
	x.must(err)
	if server == nil || server.PendingCreate() || server.ExternalID == "700" {
		t.Fatalf("the create did not go on with a clone of its own: %+v", server)
	}
}

// No run has noted the addresses yet. They are known by the row that they were made for, whoever has the number and
// whatever the clock of the replica said that made them.
func TestAppDeleteFindsAddressesNobodyNoted(t *testing.T) {
	x := newAppDeleteFixture(t)
	for _, c := range []struct{ name, project string }{{"clock", ""}, {"same-project", "p1"}, {"other-project", "p2"}} {
		app := x.install("unnoted-"+c.name, false)
		ahead := time.Now().UTC().Add(10 * time.Second)
		_, err := x.db.C("pvePublicIp").SetFields(x.ctx, pgdoc.M{"rowId": app.server.ID, "nic": privateNIC}, pgdoc.M{"createdAt": ahead}, nil)
		x.must(err)
		n, _ := strconv.Atoi(app.vmid)
		if c.project != "" {
			x.fake.set(func(f *buildFake) {
				f.vms[n] = &buildFakeVM{name: "other", pool: "pc-" + c.project, status: "running", uuid: "00000000-0000-4000-a000-000000000001"}
			})
		}
		x.wantDel(app, 202, "")
		x.gone(app)
		x.wantCount(app.name, "pvePublicIp", pgdoc.M{"rowId": app.server.ID}, 0)
		if c.project != "" && x.vm(app.vmid) == nil {
			t.Fatal("the other VM is gone")
		}
		x.fake.set(func(f *buildFake) { delete(f.vms, n) })
	}
}

// A delete and a step of a run on two replicas, in both orders.
func TestAppDeleteAgainstARun(t *testing.T) {
	x := newAppDeleteFixture(t)

	// The step came first: the delete waits for it and works with what it noted.
	app := x.install("step-first", false)
	_, release, ok, err := x.h2.appLock(x.ctx, app.id, 0)
	x.must(err)
	if !ok {
		t.Fatal("no lock")
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- x.del(x.h, "p1", app, &httpx.RequestContext{Sub: "alice"}) }()
	select {
	case w := <-done:
		t.Fatalf("the delete did not wait for the step: %d %s", w.Code, w.Body)
	case <-time.After(1500 * time.Millisecond):
	}
	a := x.app(app)
	a.Roles[0].ServerID, a.Roles[0].UUID = app.vmid, app.uuid
	x.must(x.h2.appSave(x.ctx, app.row, a))
	release()
	if w := <-done; w.Code != 202 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	x.gone(app)

	// The delete came first: a run cannot have the app, and none is queued for it any more.
	app = x.install("delete-first", true)
	stop, destroying := make(chan struct{}), make(chan struct{})
	var once sync.Once
	x.fake.set(func(f *buildFake) {
		f.gate = func(r *http.Request) bool {
			if r.Method == http.MethodDelete {
				once.Do(func() { close(destroying) })
				<-stop
			}
			return true
		}
	})
	go func() { done <- x.del(x.h, "p1", app, &httpx.RequestContext{Sub: "alice"}) }()
	<-destroying
	if _, _, ok, err := x.h2.appLock(x.ctx, app.id, 0); ok || err != nil {
		t.Fatalf("a run took the app while it is being deleted: %v %v", ok, err)
	}
	var in appInstance
	_, err = x.h2.appInstances.Get(x.ctx, app.id, &in)
	x.must(err)
	if a := x.app(app); a.Status != "DELETING" || in.Run.JobID != "" || x.h2.appQueueRun(x.ctx, app.row, a, &in, "repair") == nil {
		t.Fatalf("a run may still go on: %s, run %+v", a.Status, in.Run)
	}
	close(stop)
	if w := <-done; w.Code != 202 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	x.gone(app)
}

func TestProjectDeletionTakesItsApps(t *testing.T) {
	x := newAppDeleteFixture(t)
	status := func() string {
		x.t.Helper()
		p, err := x.h.svc.GetProjectByID(x.ctx, "p1")
		x.must(err)
		return p.Status
	}
	pool := func() {
		members := []any{}
		for id := range x.fake.pool("pc-p1") {
			members = append(members, map[string]any{"type": "qemu", "vmid": id, "node": "pve1"})
		}
		x.fake.set(func(f *buildFake) {
			f.reads["/api2/json/pools/pc-p1"] = map[string]any{"poolid": "pc-p1", "members": members}
		})
	}
	start := func(name string) *testApp {
		x.t.Helper()
		x.set("project", "p1", pgdoc.M{"status": StatusEnabled})
		app := x.install(name, true)
		x.set("project", "p1", pgdoc.M{"status": StatusDeleteInProgress})
		pool()
		return app
	}
	left := func(app *testApp) {
		x.t.Helper()
		if s := status(); s != StatusDeleteInProgress {
			x.t.Fatalf("%s: the project is %s while something is left", app.name, s)
		}
		x.wantCount(app.name, "app_instance", pgdoc.M{"_id": app.id}, 1)
	}
	ended := func(app *testApp) {
		x.t.Helper()
		pool()
		if err := x.h.TeardownProject(x.ctx, "p1"); err != nil || status() != StatusDeleted {
			x.t.Fatalf("%s: %v, the project is %s", app.name, err, status())
		}
		x.wantCount(app.name, "app_instance", pgdoc.M{}, 0)
		x.wantCount(app.name, "cloudResource", pgdoc.M{"projectId": "p1"}, 0)
		x.wantCount(app.name, "pvePublicIp", pgdoc.M{"projectId": "p1"}, 0)
		if x.vm(app.vmid) != nil || x.site.has(app.name+".cloud.example") {
			x.t.Fatalf("%s: its VM or its name is left", app.name)
		}
	}

	ended(start("rest"))

	// A step is at work: the deletion waits, and then the run is off.
	app := start("run")
	_, release, _, err := x.h2.appLock(x.ctx, app.id, 0)
	x.must(err)
	timer := time.AfterFunc(2*time.Second, release)
	defer timer.Stop()
	began := time.Now()
	x.must(x.h.settleApps(x.ctx, "p1"))
	if a := x.app(app); time.Since(began) < time.Second || a.Status != "DELETING" {
		t.Fatalf("after %s the app is %s", time.Since(began), a.Status)
	}
	ended(app)

	// The name of this cloud cannot be taken out in the first pass: nothing of the provider goes.
	app = start("dns")
	x.site.down(errZoneDown)
	if err := x.h.TeardownProject(x.ctx, "p1"); err == nil || !strings.Contains(err.Error(), "apps") {
		t.Fatalf("with the DNS down: %v", err)
	}
	left(app)
	x.wantCount("with the DNS down", "pvePublicIp", pgdoc.M{"serverId": app.vmid}, 2)
	if x.vm(app.vmid) == nil {
		t.Fatal("the VM is gone while a name points at it")
	}
	x.site.down(nil)
	ended(app)

	// The database does not take the instances away.
	app = start("instances")
	allow := x.refuse("app_instance", "DELETE", "true")
	if err := x.h.TeardownProject(x.ctx, "p1"); err == nil || !strings.Contains(err.Error(), "apps") {
		t.Fatalf("with instances that stay: %v", err)
	}
	allow()
	left(app)
	ended(app)

	// Nor does a hook lose the instances that still name its records.
	app = start("records")
	broken, calls := true, 0
	x.h.appHooks["mail"] = appHook{Forget: func(_ context.Context, projectID, appID string) error {
		if calls++; projectID != "p1" || appID != "" {
			t.Errorf("forget %q of %q", appID, projectID)
		}
		if broken {
			return errors.New("database")
		}
		return nil
	}}
	if err := x.h.TeardownProject(x.ctx, "p1"); err == nil || !strings.Contains(err.Error(), "apps") || calls != 1 {
		t.Fatalf("with records that stay: %v, %d calls", err, calls)
	}
	left(app)
	broken = false
	ended(app)
	if calls != 2 {
		t.Fatalf("%d calls", calls)
	}
	delete(x.h.appHooks, "mail")

	// A failed create left a VM that is not in the project's pool, and the sync never gave it a row: it may use the address.
	x.set("project", "p1", pgdoc.M{"status": StatusEnabled})
	app = x.renamed("moved")
	_, err = x.db.C("cloudResource").DeleteMany(x.ctx, pgdoc.M{"$or": []pgdoc.M{{"data.pveUUID": app.uuid}, {"data.volume.pveUUID": app.uuid}}})
	x.must(err)
	did, err := x.runner.CleanupDead(x.ctx)
	x.must(err)
	if !did {
		t.Fatal("the dead create was not ended")
	}
	_, err = x.h.publicIPs.Allocate(allocateFor(x.ctx, app.server.ID), "svc", "p1", "700", publicNIC, x.es.PVENetworkConfig().PublicNetworks[0])
	x.must(err)
	x.fake.set(func(f *buildFake) { f.vms[700].pool = "elsewhere" })
	x.wantDel(app, 409, "")
	x.set("project", "p1", pgdoc.M{"status": StatusDeleteInProgress})
	for range 2 { // the first pass archives the row of the create
		pool()
		if err := x.h.TeardownProject(x.ctx, "p1"); err == nil {
			t.Fatal("the project's deletion ended beside a VM that is not known to be gone")
		}
		left(app)
		x.wantCount("beside the VM", "pvePublicIp", pgdoc.M{"rowId": app.server.ID}, 1)
		if vm := x.vm("700"); vm == nil || vm.status != "running" {
			t.Fatalf("the VM outside the pool was touched: %+v", vm)
		}
	}
	x.fake.set(func(f *buildFake) { delete(f.vms, 700) })
	ended(app)

	// A token that the customer withdrew does not hold the project for ever: the same pass gives its zone up, and the names with it.
	app = start("token")
	zone, err := x.h.cloud.Insert(x.ctx, &cloud.CloudResource{ProjectID: "p1", ServiceID: "dns", ExternalID: "z1", Type: cloud.TypeDNSZone,
		Data: map[string]any{"zone": map[string]any{"backend": hostedBackend, "zoneId": "z1", "credentialId": "withdrawn", "name": "example.org."}}})
	x.must(err)
	x.connection = zone.ID
	x.zone.down(dnsnames.ErrToken)
	ended(app)
}

// A suspension pauses the servers of an app only after the step that may be starting one.
func TestWaitForApps(t *testing.T) {
	x := newAppDeleteFixture(t)
	p := &Project{ID: "p1"}
	x.must((&Handler{}).WaitForApps(x.ctx, p)) // a process without the tables
	app := x.queue("busy")
	x.must(x.h.WaitForApps(x.ctx, p))
	_, release, _, err := x.h2.appLock(x.ctx, app.id, 0)
	x.must(err)
	var at time.Time
	timer := time.AfterFunc(1500*time.Millisecond, func() { at = time.Now(); release() })
	defer timer.Stop()
	x.must(x.h.WaitForApps(x.ctx, p))
	if at.IsZero() || time.Now().Before(at) {
		t.Fatal("it did not wait for the step at work")
	}
	ctx, cancel := context.WithTimeout(x.ctx, time.Second)
	defer cancel()
	_, release, _, err = x.h2.appLock(x.ctx, app.id, 0)
	x.must(err)
	defer release()
	if err := x.h.WaitForApps(ctx, p); err == nil {
		t.Fatal("a step that does not end is not told")
	}
	x.must(x.h.WaitForApps(x.ctx, &Project{ID: "p2"}))
}
