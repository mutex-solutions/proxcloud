//go:build integration

package project

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// newAppAddressFixture is a site whose app has two public roles and whose public network has the addresses in pool.
func newAppAddressFixture(t *testing.T, pool string) *appRunFixture {
	x := newAppRunFixture(t, false, runManifest(t, "pair", true, "mailbox:public", "gateway:public"))
	x.pool(pool)
	x.must(x.h.publicIPs.col.Ensure(x.ctx))
	x.set("project", "p2", pgdoc.M{"memberships": []Membership{{Sub: "alice", Role: RoleOwner}}})
	_, err := x.h.cloud.Insert(x.ctx, &cloud.CloudResource{ProjectID: "p2", ServiceID: "svc", ExternalID: "net2", Type: cloud.TypeNetwork, Data: map[string]any{"network": pgdoc.M{"vnet": "net2"}}})
	x.must(err)
	x.fake.set(func(f *buildFake) {
		f.reads["/api2/json/cluster/sdn/vnets"] = []pve.SDNVnet{{Vnet: "net1", Zone: "zone"}, {Vnet: "net2", Zone: "zone"}}
		f.reads["/api2/json/cluster/sdn/vnets/net2/subnets"] = []pve.SDNSubnet{{CIDR: "198.51.101.0/24", Gateway: "198.51.101.1"}}
		f.reads["/api2/json/cluster/firewall/groups"] = []pve.FirewallGroup{{Group: "default", Comment: pve.OwnershipAlias("p1", "default")}, {Group: "default2", Comment: pve.OwnershipAlias("p2", "default")}}
		f.reads["/api2/json/cluster/firewall/groups/default2"] = []pgdoc.M{{"type": "in", "action": "ACCEPT"}}
	})
	return x
}

func (x *appRunFixture) pool(addresses string) {
	x.t.Helper()
	x.set("externalService", "svc", pgdoc.M{"config.network": pgdoc.M{"publicNetworks": []pgdoc.M{{"id": "internet", "cidr": "203.0.113.0/24",
		"gateway": "203.0.113.1", "ranges": []string{addresses}}}}})
	var err error
	x.es, err = x.h.esSvc.Get(x.ctx, "svc")
	x.must(err)
}

// take gives a server of project one address of the pool.
func (x *appRunFixture) take(ctx context.Context, project, server string) {
	x.t.Helper()
	_, err := x.h.publicIPs.Allocate(ctx, "svc", project, server, publicNIC, x.es.PVENetworkConfig().PublicNetworks[0])
	x.must(err)
}

// ask is the create of project, whatever its answer.
func (x *appRunFixture) ask(project string) *httptest.ResponseRecorder {
	return x.askAt(project, "cloud")
}

func (x *appRunFixture) askAt(project, path string) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(pgdoc.M{"type": "APP", "serviceId": "svc", "data": pgdoc.M{"app": x.appName, "version": "1.0.0", "name": "My Mail", "networkId": "net" + project[1:],
		"publicNetworkId": "internet", "values": runSiteValues}})
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/project/"+project+"/"+path, strings.NewReader(string(raw)))
	x.router.ServeHTTP(w, r.WithContext(httpx.WithRC(x.ctx, &httpx.RequestContext{Sub: "alice"})))
	return w
}

// held are the public allocations of project.
func (x *appDeleteFixture) held(project string) []PublicIP {
	x.t.Helper()
	held, err := x.h.publicIPs.PublicForProject(x.ctx, "svc", project)
	x.must(err)
	if len(held) == 0 {
		x.t.Fatal("no public address is held")
	}
	return held
}

// same fails unless each address of before is the allocation it was, and the project has no other one.
func (x *appDeleteFixture) same(before []PublicIP) {
	x.t.Helper()
	x.wantCount("the addresses of the create", "pvePublicIp", pgdoc.M{"nic": publicNIC, "projectId": before[0].ProjectID}, len(before))
	for _, a := range before {
		x.wantCount("the address "+a.IP, "pvePublicIp", pgdoc.M{"_id": a.ID, "createdAt": a.CreatedAt.Format(time.RFC3339Nano), "beforeRow": true}, 1)
	}
}

// nothing fails if a refused create left anything. others is the number of public addresses that are not the app's.
func (x *appRunFixture) nothing(others int) {
	x.t.Helper()
	x.wantCount("no row", "cloudResource", pgdoc.M{"type": pgdoc.M{"$ne": cloud.TypeNetwork}}, 0)
	x.wantCount("no address", "pvePublicIp", nil, others)
	for _, table := range []string{"app_instance", "app_bundle", "pveServerBuild", "pveQuotaReservation"} {
		x.wantCount("nothing", table, nil, 0)
	}
	var n int
	x.must(x.db.Pool.QueryRow(x.ctx, `SELECT count(*) FROM durable_job`).Scan(&n))
	if n != 0 {
		x.t.Fatalf("%d jobs are left", n)
	}
}

func TestAppCreateTakesAllAddressesOrNone(t *testing.T) {
	for name, c := range map[string]struct {
		pool  string
		quota int
		race  func(*appRunFixture) // between the check and the transaction
		says  []string
		other int
	}{
		"one address left":             {pool: "203.0.113.10-203.0.113.10", says: []string{"internet", "needed: 2, missing: 1"}},
		"another project takes one":    {pool: "203.0.113.10-203.0.113.11", race: func(x *appRunFixture) { x.take(x.ctx, "p2", "900") }, says: []string{"internet", "missing: 1"}, other: 1},
		"the last quota goes meantime": {pool: "203.0.113.10-203.0.113.20", quota: 2, race: func(x *appRunFixture) { x.take(x.ctx, "p1", "900") }, says: []string{"internet", "1 in use, 2 requested, limit 2", "missing: 1"}, other: 1},
		"the default quota shrinks": {pool: "203.0.113.10-203.0.113.20", race: func(x *appRunFixture) {
			x.set("externalService", "svc", pgdoc.M{"config.provisioning": pgdoc.M{"quota": pgdoc.M{"floatingIps": 1}}})
		}, says: []string{"internet", "0 in use, 2 requested, limit 1", "missing: 1"}},
		"the gateway is removed": {pool: "203.0.113.1-203.0.113.10", race: func(x *appRunFixture) {
			x.set("externalService", "svc", pgdoc.M{"config.network": pgdoc.M{"publicNetworks": []pgdoc.M{{"id": "internet", "cidr": "203.0.113.0/24",
				"ranges": []string{"203.0.113.1-203.0.113.10"}}}}})
		}, says: []string{"public network is no longer available"}},
	} {
		t.Run(name, func(t *testing.T) {
			x := newAppAddressFixture(t, c.pool)
			x.set("project", "p1", pgdoc.M{"quota": pgdoc.M{}}) // the provider's default applies
			x.set("externalService", "svc", pgdoc.M{"config.provisioning": pgdoc.M{"quota": pgdoc.M{"floatingIps": 2}}})
			if c.quota > 0 {
				x.set("project", "p1", pgdoc.M{"quota.floatingIps": c.quota})
			}
			if c.race != nil {
				x.h.publicIPs.shown = func(context.Context, string, string) ([]pve.GuestAddress, error) {
					x.h.publicIPs.shown = nil
					c.race(x)
					return nil, nil
				}
			}
			w := x.ask("p1")
			if w.Code != http.StatusConflict || strings.Contains(w.Body.String(), "p2") {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
			for _, want := range c.says {
				if !strings.Contains(w.Body.String(), want) {
					t.Errorf("%s does not say %q", w.Body, want)
				}
			}
			x.nothing(c.other)
		})
	}

	t.Run("quota for one", func(t *testing.T) { // the check reports it as a problem
		x := newAppAddressFixture(t, "203.0.113.10-203.0.113.20")
		x.set("project", "p1", pgdoc.M{"quota.floatingIps": 1})
		const says = "Public network internet: Quota exceeded for floatingIps: 0 in use, 2 requested, limit 1 (missing: 1)"
		if w := x.askAt("p1", "apps/check"); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"problems":[{"field":"roles","message":"`+says+`"}]`) {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		if w := x.ask("p1"); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), says) {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		x.nothing(0)
	})
}

// An address is given back and taken again within a second. Until the bill row of its last holder is archived, that row has
// the id of the new one, and the create must not go on without a bill row of its own.
func TestAppCreateNeedsItsOwnBillRow(t *testing.T) {
	for _, last := range []string{"p1", "p2"} {
		t.Run(last, func(t *testing.T) {
			x := newAppAddressFixture(t, "203.0.113.10-203.0.113.11")
			start := time.Now().UTC().Truncate(time.Second)
			for i := range 60 { // whichever second the create falls into
				at := start.Add(time.Duration(i) * time.Second)
				row := FloatingIPRow(PublicIP{ServiceID: "svc", NetworkID: "internet", IP: "203.0.113.11", ProjectID: last, ServerID: "900", NIC: publicNIC, CreatedAt: &at}, "")
				_, err := x.h.cloud.Insert(x.ctx, &row)
				x.must(err)
			}
			if w := x.ask("p1"); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "Try again") || strings.Contains(w.Body.String(), "p2") {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
			x.wantCount("the other rows stay", "cloudResource", pgdoc.M{"type": cloud.TypeFloatingIP, "projectId": last}, 60)
			x.exec(`DELETE FROM "cloudResource" WHERE doc->>'type'='FLOATING_IP'`)
			x.nothing(0)
			if w := x.ask("p1"); w.Code != http.StatusAccepted {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
			x.wantCount("a bill row for each address", "cloudResource", pgdoc.M{"type": cloud.TypeFloatingIP, "projectId": "p1"}, 2)
		})
	}
}

// Somebody writes the next address while the create is in its transaction: the create goes on with the one after it.
func TestAppCreateGoesOnAfterACollision(t *testing.T) {
	x := newAppAddressFixture(t, "203.0.113.10-203.0.113.12")
	answer := make(chan *httptest.ResponseRecorder, 1)
	x.must(x.db.WithTx(x.ctx, func(tc context.Context) error {
		now := time.Now().UTC()
		if _, err := x.h.publicIPs.col.InsertOne(tc, PublicIP{ID: "svc/internet/203.0.113.10", ServiceID: "svc", NetworkID: "internet", IP: "203.0.113.10",
			ProjectID: "p2", ServerID: "900", NIC: publicNIC, CreatedAt: &now}); err != nil {
			return err
		}
		go func() { answer <- x.ask("p1") }()
		for range 400 {
			var waits bool
			if err := x.db.Pool.QueryRow(x.ctx, `SELECT EXISTS(SELECT FROM pg_stat_activity WHERE wait_event_type='Lock' AND query LIKE 'INSERT INTO "pvePublicIp"%')`).Scan(&waits); err != nil {
				return err
			}
			if waits {
				return nil
			}
			select {
			case w := <-answer:
				t.Fatalf("the create did not meet the other allocation: %d %s", w.Code, w.Body)
			case <-time.After(25 * time.Millisecond):
			}
		}
		t.Fatal("the create never came to the address")
		return nil
	}))
	if w := <-answer; w.Code != http.StatusAccepted {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	held := x.held("p1")
	if len(held) != 2 || held[0].IP == held[1].IP || held[0].IP == "203.0.113.10" || held[1].IP == "203.0.113.10" {
		t.Fatalf("the app got %+v", held)
	}
}

func TestAppCreatesShareThePool(t *testing.T) {
	x := newAppAddressFixture(t, "203.0.113.10-203.0.113.17")
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		made int
	)
	for i := range 20 {
		wg.Go(func() {
			w := x.ask([]string{"p1", "p2"}[i%2])
			mu.Lock()
			defer mu.Unlock()
			if w.Code == http.StatusAccepted {
				made++
			} else if w.Code != http.StatusConflict {
				t.Errorf("%d %s", w.Code, w.Body)
			}
		})
	}
	wg.Wait()
	if made != 4 {
		t.Fatalf("%d apps over 8 addresses", made)
	}
	x.wantCount("apps", "cloudResource", pgdoc.M{"type": cloud.TypeApp}, made)
	x.wantCount("servers", "cloudResource", pgdoc.M{"type": cloud.TypeServer}, 2*made)
	x.wantCount("billed addresses", "cloudResource", pgdoc.M{"type": cloud.TypeFloatingIP}, 2*made)
	x.wantCount("addresses", "pvePublicIp", pgdoc.M{"nic": publicNIC}, 2*made)
	seen := map[string]bool{}
	for _, p := range []string{"p1", "p2"} {
		rows, err := x.h.cloud.FindByServiceProjectAndType(x.ctx, "svc", p, cloud.TypeApp)
		x.must(err)
		for i := range rows {
			a, err := appOfRow(&rows[i])
			x.must(err)
			for _, role := range a.Roles {
				if len(role.Addresses) != 1 || seen[role.Addresses[0].ID] {
					t.Errorf("role %s of %s has %+v", role.Name, a.ID, role.Addresses)
					continue
				}
				seen[role.Addresses[0].ID] = true
				x.wantCount("its owner", "pvePublicIp", pgdoc.M{"_id": role.Addresses[0].ID, "projectId": p, "serverId": appAddressOwner(a.ID, role.Name)}, 1)
			}
		}
	}
}

// The addresses of the create are those of the servers, also when the process stops after each checkpoint.
func TestAppRunKeepsTheAddressesOfItsCreate(t *testing.T) {
	for name, crash := range map[string]bool{"straight": false, "dies after each checkpoint": true} {
		t.Run(name, func(t *testing.T) {
			x := newAppAddressFixture(t, "203.0.113.10-203.0.113.11")
			x.crashEachState = crash
			app := x.order(runSiteValues, false)
			held := x.held("p1")
			quota, err := x.h.pveNetworkQuota(x.ctx, "p1", "svc", nil, []cloud.CloudResource{*app.row})
			x.must(err)
			if len(held) != 2 || len(quota.Addresses) != 2 || quota.Addresses[0].Kind != "app" || quota.Addresses[0].Name != "My Site" || quota.Addresses[0].ResourceID != app.row.ID {
				t.Fatalf("held %+v, the quota shows %+v", held, quota.Addresses)
			}
			x.wantCount("billed from the create on", "cloudResource", pgdoc.M{"type": cloud.TypeFloatingIP}, 2)
			x.until(app, "phase address", false, func(a *appRow) bool {
				for _, role := range a.Roles {
					if role.PublicIP != "" {
						t.Fatalf("role %s shows its address in phase %s", role.Name, a.Step)
					}
				}
				return a.Step == "address"
			})
			for _, a := range held {
				x.wantCount("owner until phase address", "pvePublicIp", pgdoc.M{"_id": a.ID, "serverId": a.ServerID}, 1)
			}

			// The attach fails after the claim. The next claim of the job finds the number as the owner.
			x.px.mu.Lock()
			x.px.fail = func(r *http.Request) bool {
				return r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/config") && r.PostForm.Get("net1") != ""
			}
			x.px.mu.Unlock()
			for range 2 {
				x.step(app)
			}
			first := x.app(app).Roles[0]
			x.wantCount("claimed", "pvePublicIp", pgdoc.M{"_id": first.Addresses[0].ID, "serverId": first.ServerID, "rowId": first.ServerRowID}, 1)
			if first.PublicIP != "" {
				t.Fatal("the address shows before it is on the server")
			}
			x.px.mu.Lock()
			x.px.fail = nil
			x.px.mu.Unlock()

			a := x.running(app)
			x.installed(app, a)
			x.same(held)
			for _, role := range a.Roles {
				if role.Addresses[0].ID != "svc/internet/"+role.PublicIP || len(role.Addresses) != 2 {
					t.Errorf("role %s has %s and on record %+v", role.Name, role.PublicIP, role.Addresses)
				}
			}
		})
	}
}

// An address on record that is not the role's any more ends the run. It is no reason to take another one.
func TestAppRunTakesNoOtherAddress(t *testing.T) {
	x := newAppAddressFixture(t, "203.0.113.10-203.0.113.20")
	app := x.order(runSiteValues, false)
	x.phase(app, "address")
	id := x.app(app).Roles[0].Addresses[0].ID
	x.set("pvePublicIp", id, pgdoc.M{"createdAt": time.Now().UTC()})
	if a := x.failed(app); a.Message != appOperatorSays || a.Roles[0].PublicIP != "" {
		t.Fatalf("%q, address %q", a.Message, a.Roles[0].PublicIP)
	}
	x.wantCount("no other address", "pvePublicIp", pgdoc.M{"nic": publicNIC}, 2)
}

// An app from before its create took the addresses gets one from its attach.
func TestAppRunAddressOfAnOlderApp(t *testing.T) {
	x := newAppRunFixture(t, false, runManifest(t, "site", true, "web:public"))
	app := x.order(runSiteValues, false)
	a := x.app(app)
	a.Roles[0].Addresses = nil
	x.must(x.h.appSave(x.ctx, app.row, a))
	x.exec(`DELETE FROM "pvePublicIp"`)
	x.exec(`DELETE FROM "cloudResource" WHERE doc->>'type'='FLOATING_IP'`)
	a = x.running(app)
	x.installed(app, a)
	x.wantCount("taken by the attach", "pvePublicIp", pgdoc.M{"nic": publicNIC, "rowId": a.Roles[0].ServerRowID, "beforeRow": nil}, 1)
}

func TestAppDeleteGivesBackTheAddressesOfItsCreate(t *testing.T) {
	for name, before := range map[string]func(*appRunFixture, *testApp){
		"its servers failed": func(x *appRunFixture, app *testApp) {
			x.fake.set(func(f *buildFake) { f.lose = func(int) string { return "clone failed: no space" } })
			x.failed(app)
			for range 4 {
				x.build()
			}
		},
		"its servers are built": func(x *appRunFixture, app *testApp) {
			for range 4 {
				x.build()
			}
		},
		"one address is claimed": func(x *appRunFixture, app *testApp) {
			x.phase(app, "address")
			a := x.app(app)
			x.must(x.h.appClaimAddress(x.ctx, x.es, a, a.Roles[0].Name))
		},
		"installed": func(x *appRunFixture, app *testApp) { x.running(app) },
	} {
		t.Run(name, func(t *testing.T) {
			x := newAppAddressFixture(t, "203.0.113.10-203.0.113.11")
			app := x.order(runSiteValues, false)
			held := x.held("p1")
			before(x, app)
			x.same(held)
			x.wantDel(app, http.StatusAccepted, "")
			x.wantCount("no address", "pvePublicIp", nil, 0)
			x.wantCount("no row", "cloudResource", pgdoc.M{"type": pgdoc.M{"$ne": cloud.TypeNetwork}}, 0)
			for _, a := range held {
				x.wantCount("one line on the bill for "+a.IP, "cloudResourceHistory", pgdoc.M{"type": cloud.TypeFloatingIP, "externalId": FloatingIPRow(a, "").ExternalID}, 1)
			}
			x.wantCount("and no other", "cloudResourceHistory", pgdoc.M{"type": cloud.TypeFloatingIP}, 2)
		})
	}
}
