//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/providers"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/syncjob"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// networkRig is a portal with one Proxmox (sdnSite) and one project, p1.
type networkRig struct {
	db     *pgdoc.DB
	site   *sdnSite
	h      *project.Handler
	rows   *cloud.Repo
	ps     *pve.Service
	router chi.Router
	job    *syncjob.Job
}

func newNetworkRig(t *testing.T) *networkRig {
	t.Helper()
	db := freshPG(t)
	site := &sdnSite{subnets: map[string][]map[string]any{}}
	srv := httptest.NewServer(site)
	t.Cleanup(srv.Close)
	const sub = "owner-sub"
	mustInsert(t, db, "users", pgdoc.M{"sub": sub, "email": "o@example.org"})
	mustInsert(t, db, "organization", pgdoc.M{"_id": "o1", "name": "o", "billingProfileId": "bp1"})
	mustInsert(t, db, "organization_members", pgdoc.M{"organizationId": "o1", "sub": sub, "roles": []string{"OWNER"}})
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "pve", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "proxmox", "apiUrl": srv.URL, "region": "r1", "poolPrefix": "pc-", "regions": pgdoc.M{"r1": pgdoc.M{}},
			"network": pgdoc.M{"cidrPool": "10.100.0.0/16", "defaultZone": "pcm0", "zones": pgdoc.M{"pcm0": pgdoc.M{"kind": "simple", "dhcp": false}}}}})
	mustInsert(t, db, "project", pgdoc.M{"_id": "p1", "name": "p1", "status": "ENABLED", "organizationId": "o1",
		"memberships": []pgdoc.M{{"sub": sub, "role": project.RoleOwner}},
		"services":    []any{pgdoc.M{"serviceId": "pve", "provider": "proxmox", "region": "r1", "pool": "pc-p1"}}})
	ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "portal@pve!t", Secret: "key"}, "pve", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	orgRepo, billingRepo, users, rows := org.NewRepo(db), billing.NewRepo(db), user.NewRepo(db), cloud.NewRepo(db)
	esSvc := externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("k"))
	pveFor := func(*externalservice.ExternalService) (*pve.Service, error) { return ps, nil }
	h := project.NewHandler(project.NewService(project.NewRepo(db), orgRepo, billingRepo, users, nil), project.NewPolicy(org.NewPolicy(orgRepo)),
		org.NewService(orgRepo, billingRepo, nil), users, audit.NewService(audit.NewRepo(db), slog.Default()), billingRepo, rows, esSvc, nil, nil, "r1")
	h.SetProxmox(pveFor)
	h.SetSDNLock(lock.New(db))
	h.SetPublicIPs(project.NewPublicIPRepo(db))
	router := chi.NewRouter()
	h.Routes(router)
	job := syncjob.New(project.NewRepo(db), esSvc, rows, nil).WithProxmoxFactory(pveFor).WithSDNLock(lock.New(db))
	return &networkRig{db: db, site: site, h: h, rows: rows, ps: ps, router: router, job: job}
}

func (n *networkRig) call(ctx context.Context, method, path string, body any) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(method, "/project/p1/cloud"+path, bytes.NewReader(raw))
	w := httptest.NewRecorder()
	n.router.ServeHTTP(w, req.WithContext(httpx.WithRC(ctx, &httpx.RequestContext{Sub: "owner-sub"})))
	return w
}

func TestNetworkKeyAfterVLANExhaustion(t *testing.T) {
	ctx := t.Context()
	rig := newNetworkRig(t)
	rig.h.SetIdempotency(rig.db.C("cloudIdempotency"), "a-fixture-key")
	if _, err := rig.db.C("externalService").SetByID(ctx, "pve", pgdoc.M{"config.network.defaultZone": "lan",
		"config.network.zones.lan": pgdoc.M{"kind": "vlan", "bridge": "vmbr0", "vlanMin": 140, "vlanMax": 140}}, nil); err != nil {
		t.Fatal(err)
	}
	create := func(key string, want int) string {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/project/p1/cloud", strings.NewReader(`{"type":"NETWORK","serviceId":"pve","data":{"name":"`+key+`"}}`))
		r.Header.Set(project.IdempotencyKeyHeader, key)
		w := httptest.NewRecorder()
		rig.router.ServeHTTP(w, r.WithContext(httpx.WithRC(ctx, &httpx.RequestContext{Sub: "owner-sub"})))
		if w.Code != want {
			t.Fatalf("%s: %d %s", key, w.Code, w.Body)
		}
		return w.Body.String()
	}
	create("key-first", 200)
	rows, err := rig.rows.FindByServiceProjectAndType(ctx, "pve", "p1", cloud.TypeNetwork)
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	rig.site.taken()
	if body := create("key-next", 409); !strings.Contains(body, "No free VLAN is left for a new network. Ask your operator") || len(rig.site.taken()) != 0 {
		t.Fatal(body)
	}
	if w := rig.call(ctx, http.MethodDelete, "/"+rows[0].ID, nil); w.Code >= 300 {
		t.Fatal(w.Code, w.Body)
	}
	create("key-next", 200)
}

// A network keeps the name its customer typed, whatever Proxmox keeps of an alias, and stays the project's. One that lost
// its marker before gets it back from the sync, or from the teardown of its project, and nothing else gets one.
func TestNetworkNamesInEveryLanguage(t *testing.T) {
	ctx := context.Background()
	rig := newNetworkRig(t)
	db, site, h, rows, ps, job := rig.db, rig.site, rig.h, rig.rows, rig.ps, rig.job
	call := func(method, path string, body any) (int, string) {
		w := rig.call(ctx, method, path, body)
		return w.Code, w.Body.String()
	}
	create := func(name string) (int, string) {
		return call(http.MethodPost, "", map[string]any{"type": "NETWORK", "serviceId": "pve", "data": map[string]any{"name": name}})
	}
	network := func(name string) *cloud.CloudResource {
		t.Helper()
		if code, body := create(name); code != http.StatusOK {
			t.Fatalf("create %q: %d %s", name, code, body)
		}
		all, err := rows.FindByServiceProjectAndType(ctx, "pve", "p1", cloud.TypeNetwork)
		if err != nil {
			t.Fatal(err)
		}
		for i := range all {
			if all[i].Data["networkName"] == name {
				return &all[i]
			}
		}
		t.Fatalf("no row named %q", name)
		return nil
	}
	addSubnet := func(id string) (int, string) {
		return call(http.MethodPost, "/"+id+"/action", map[string]any{"action": "ADD_SUBNET", "data": map[string]any{}})
	}

	for _, name := range []string{"web", "mạng nội bộ", "R&D", "bob's"} {
		row := network(name)
		listed, err := ps.NetworkSyncProvider("r1", "p1").List(ctx)
		if err != nil || len(listed) != 1 || listed[0].Data["networkName"] != name {
			t.Fatalf("%q: the sync lists %+v %v", name, listed, err)
		}
		if code, body := addSubnet(row.ID); code != http.StatusOK {
			t.Fatalf("%q: add a subnet: %d %s", name, code, body)
		}
		if code, body := call(http.MethodDelete, "/"+row.ID, nil); code >= 300 || len(site.vnets) != 0 {
			t.Fatalf("%q: delete: %d %s, left %v", name, code, body, site.vnets)
		}
	}
	for _, name := range []string{strings.Repeat("ạ", 90), "a\nb"} {
		if code, _ := create(name); code != http.StatusBadRequest || len(site.vnets) != 0 {
			t.Fatalf("%q: %d", name, code)
		}
	}

	// A subnet whose rules Proxmox refuses does not stay behind for the next apply.
	row := network("mạng")
	site.set(func() { site.noRules = true })
	if code, _ := addSubnet(row.ID); code < 500 || len(site.subnets[row.ExternalID]) != 1 {
		t.Fatalf("a refused rule: %d, subnets %v", code, site.subnets)
	}
	site.set(func() { site.noRules = false })

	// The state up to now: the marker is gone, beside a vnet without a marker that is nobody's.
	lose := func() {
		site.set(func() {
			site.vnets = []map[string]any{{"vnet": row.ExternalID, "zone": "pcm0"}, {"vnet": "vhand", "zone": "pcm0"}}
		})
	}
	lose()
	if code, _ := addSubnet(row.ID); code < 500 {
		t.Fatalf("a network without a marker took a subnet: %d", code)
	}
	if err := job.SyncOne(ctx, "p1", ""); err != nil {
		t.Fatal(err)
	}
	if site.vnets[0]["alias"] != pve.VnetAlias("p1", "mạng") || site.vnets[0]["aliasStaged"] != nil || site.vnets[1]["alias"] != nil {
		t.Fatalf("after the sync: %v", site.vnets)
	}
	if code, body := addSubnet(row.ID); code != http.StatusOK {
		t.Fatalf("after the sync: %d %s", code, body)
	}

	lose()
	if _, err := db.C("project").SetByID(ctx, "p1", pgdoc.M{"status": project.StatusDeleteInProgress}, nil); err != nil {
		t.Fatal(err)
	}
	if err := h.TeardownProject(ctx, "p1"); err != nil || len(site.vnets) != 1 || site.vnets[0]["vnet"] != "vhand" {
		t.Fatalf("teardown: %v, left %v", err, site.vnets)
	}
}

// seenNetworks is the sync of networks without its check of the token's rights, which this Proxmox does not answer.
type seenNetworks struct{ *pve.NetworkSyncProvider }

func (seenNetworks) VerifyInventory(context.Context, []cloud.CloudResource, []cloud.CloudResource) error {
	return nil
}

// A name from before names had a limit does not fit the alias. The repair writes the owner with the start of the name, and
// the row keeps the whole one.
func TestLongNetworkNameSurvivesTheRepair(t *testing.T) {
	ctx := context.Background()
	rig := newNetworkRig(t)
	if w := rig.call(ctx, http.MethodPost, "", map[string]any{"type": "NETWORK", "serviceId": "pve", "data": map[string]any{"name": "web"}}); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body)
	}
	read := func() cloud.CloudResource {
		t.Helper()
		all, err := rig.rows.FindByServiceProjectAndType(ctx, "pve", "p1", cloud.TypeNetwork)
		if err != nil || len(all) != 1 {
			t.Fatal(all, err)
		}
		return all[0]
	}
	row, long := read(), strings.Repeat("ạ", 90)+" 1"
	if _, err := rig.db.C("cloudResource").SetByID(ctx, row.ID, pgdoc.M{"data.networkName": long, "data.network.name": long}, nil); err != nil {
		t.Fatal(err)
	}
	rig.site.set(func() { rig.site.vnets = []map[string]any{{"vnet": row.ExternalID, "zone": "pcm0"}} })
	for range 2 {
		if err := rig.job.SyncOne(ctx, "p1", ""); err != nil { // the repair
			t.Fatal(err)
		}
		if _, err := providers.Reconcile(ctx, seenNetworks{rig.ps.NetworkSyncProvider("r1", "p1")}, rig.rows, "pve", time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		got := read()
		if name := got.Data["network"].(map[string]any)["name"]; name != long || got.Data["networkName"] != long {
			t.Fatalf("after the sync the network is called %q and %q", name, got.Data["networkName"])
		}
		if rig.site.vnets[0]["alias"] != pve.VnetAlias("p1", long) {
			t.Fatalf("the owner was not written back: %v", rig.site.vnets)
		}
	}
}
