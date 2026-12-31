//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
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

// A removal that stops after its change was staged, as when its lock is lost: whoever applies next frees the range, so
// the old project's exports must not get it back from the row, however often they are refreshed. A refused removal
// leaves the row whole.
func TestStagedRemovalStaysOffTheExports(t *testing.T) {
	const a, b = "10.100.0.0/24", "10.100.1.0/24"
	ctx := context.Background()
	db := freshPG(t)
	site := &sdnSite{vnets: []map[string]any{{"vnet": "v1", "zone": "pcm0", "alias": "st:p1:web"}}, subnets: map[string][]map[string]any{
		"v1": {{"subnet": "pcm0-10.100.0.0-24", "cidr": a, "gateway": "10.100.0.1"}, {"subnet": "pcm0-10.100.1.0-24", "cidr": b, "gateway": "10.100.1.1"}}}}
	srv := httptest.NewServer(site)
	t.Cleanup(srv.Close)
	nas := &exportNAS{networks: []string{a, b}}
	const sub = "owner-sub"
	mustInsert(t, db, "users", pgdoc.M{"sub": sub, "email": "o@example.org"})
	mustInsert(t, db, "organization", pgdoc.M{"_id": "o1", "name": "o", "billingProfileId": "bp1"})
	mustInsert(t, db, "organization_members", pgdoc.M{"organizationId": "o1", "sub": sub, "roles": []string{"OWNER"}})
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "pve", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "proxmox", "apiUrl": srv.URL, "region": "r1", "poolPrefix": "pc-", "regions": pgdoc.M{"r1": pgdoc.M{}},
			"network": pgdoc.M{"cidrPool": "10.100.0.0/16", "defaultZone": "pcm0", "zones": pgdoc.M{"pcm0": pgdoc.M{"kind": "simple", "dhcp": false}}}}})
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "nas", "type": externalservice.TypeCloud,
		"config": pgdoc.M{"provider": "truenas", "apiUrl": nas.serve(t, "p1"), "username": "u", "insecureTls": true, "parentDataset": "tank/shares"},
		"secret": pgdoc.M{"apiKey": "k"}})
	mustInsert(t, db, "project", pgdoc.M{"_id": "p1", "name": "p1", "status": "ENABLED", "organizationId": "o1",
		"memberships": []pgdoc.M{{"sub": sub, "role": project.RoleOwner}},
		"services":    []any{pgdoc.M{"serviceId": "pve", "provider": "proxmox", "region": "r1", "pool": "pc-p1"}, pgdoc.M{"serviceId": "nas"}}})
	ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "portal@pve!t", Secret: "key"}, "pve", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	orgRepo, billingRepo, users, rows := org.NewRepo(db), billing.NewRepo(db), user.NewRepo(db), cloud.NewRepo(db)
	h := project.NewHandler(project.NewService(project.NewRepo(db), orgRepo, billingRepo, users, nil), project.NewPolicy(org.NewPolicy(orgRepo)),
		org.NewService(orgRepo, billingRepo, nil), users, audit.NewService(audit.NewRepo(db), slog.Default()), billingRepo, rows,
		externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("k")), nil, nil, "r1")
	h.SetProxmox(func(*externalservice.ExternalService) (*pve.Service, error) { return ps, nil })
	h.SetSDNLock(lock.New(db))
	h.SetPublicIPs(project.NewPublicIPRepo(db))
	router := chi.NewRouter()
	h.Routes(router)
	row, err := rows.Insert(ctx, &cloud.CloudResource{ServiceID: "pve", ProjectID: "p1", Region: "r1", Type: cloud.TypeNetwork, ExternalID: "v1",
		Data: pve.NetworkData("v1", "web", "pcm0", map[string]any{"cidr": a, "gateway": "10.100.0.1", "subnets": []any{a, b},
			"subnetDetails": []any{map[string]any{"cidr": a, "gateway": "10.100.0.1"}, map[string]any{"cidr": b, "gateway": "10.100.1.1"}}})})
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path string, body any) int {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(method, "/project/p1/cloud/"+row.ID+path, bytes.NewReader(raw))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req.WithContext(httpx.WithRC(ctx, &httpx.RequestContext{Sub: sub})))
		return w.Code
	}
	remove := func(cidr string) int {
		return call(http.MethodPost, "/action", map[string]any{"action": "REMOVE_SUBNET", "data": map[string]any{"cidr": cidr}})
	}
	check := func(when string, cidrs, exports []string) {
		t.Helper()
		for range 2 {
			if err := h.ReconcileShareAccess(ctx, "p1"); err != nil {
				t.Fatal(err)
			}
		}
		got, err := rows.FindByID(ctx, row.ID)
		if err != nil || got == nil || !slices.Equal(pve.NetworkCIDRs(got), cidrs) || !slices.Equal(nas.current(), exports) {
			t.Fatalf("%s: row %+v (%v), exports %v; want %v and %v", when, got, err, nas.current(), cidrs, exports)
		}
	}

	site.set(func() { site.task = "reload failed" }) // staged, and nothing after it
	if code := remove(b); code < 500 || len(site.subnets["v1"]) != 1 {
		t.Fatalf("remove: %d, subnets %v", code, site.subnets)
	}
	check("a staged subnet removal", []string{a}, []string{a})
	if code := remove(a); code != http.StatusConflict {
		t.Fatalf("remove the last subnet: %d", code)
	}
	check("a refused removal", []string{a}, []string{a})
	if code := call(http.MethodDelete, "", nil); code < 500 || len(site.vnets) != 0 {
		t.Fatalf("delete: %d, vnets %v", code, site.vnets)
	}
	check("a staged network delete", nil, []string{"127.0.0.1/32"})
}
