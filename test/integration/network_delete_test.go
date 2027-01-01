//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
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

// ruledSite is an sdnSite that keeps the cluster firewall's rules and the NIC of one VM of project p1.
type ruledSite struct {
	sdnSite
	rules  []map[string]any
	bridge string // of VM 100; "" = there is no VM
}

func (s *ruledSite) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api2/json")
	write := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	vm := map[string]any{"id": "qemu/100", "type": "qemu", "vmid": 100, "node": "pve1", "pool": "pc-p1", "name": "web", "status": "running"}
	pos, isRule := strings.CutPrefix(path, "/cluster/firewall/rules")
	switch {
	case isRule && r.Method == http.MethodGet:
		for i := range s.rules {
			s.rules[i]["pos"] = i
		}
		write(s.rules)
	case isRule && r.Method == http.MethodPost:
		_ = r.ParseForm()
		rule := map[string]any{"enable": 1}
		for _, k := range []string{"type", "action", "source", "dest", "comment", "proto", "dport"} {
			if v := r.PostForm.Get(k); v != "" {
				rule[k] = v
			}
		}
		s.rules = append([]map[string]any{rule}, s.rules...)
		write(nil)
	case isRule && r.Method == http.MethodDelete:
		i, _ := strconv.Atoi(strings.TrimPrefix(pos, "/"))
		s.rules = slices.Delete(s.rules, i, i+1)
		write(nil)
	case s.bridge != "" && path == "/cluster/resources":
		write([]any{vm})
	case s.bridge != "" && path == "/pools/pc-p1":
		write(map[string]any{"poolid": "pc-p1", "members": []any{vm}})
	case s.bridge != "" && path == "/nodes/pve1/qemu/100/config":
		write(map[string]any{"name": "web", "net0": "virtio=BC:24:11:00:00:01,bridge=" + s.bridge})
	default:
		s.sdnSite.ServeHTTP(w, r)
	}
}

// accepts answers whether a rule lets the subnet through.
func (s *ruledSite) accepts(cidr string) bool {
	return slices.ContainsFunc(s.rules, func(r map[string]any) bool {
		source, _ := r["source"].(string)
		return r["action"] == "ACCEPT" && strings.Contains(source, cidr)
	})
}

// The subnet of a deleted network goes to the next project that asks. Before that nothing of the old project may be left on
// it: no server, no cluster, no export of a share and no ACCEPT between it and the project's other networks.
func TestNetworkDeleteEndsWhatUsesIt(t *testing.T) {
	const a, b = "10.100.0.0/24", "10.100.1.0/24"
	ctx, db := context.Background(), freshPG(t)
	site := &ruledSite{rules: []map[string]any{}, sdnSite: sdnSite{vnets: []map[string]any{{"vnet": "v1", "zone": "pcm0", "alias": "st:p1:web"}, {"vnet": "v2", "zone": "pcm0", "alias": "st:p1:db"}},
		subnets: map[string][]map[string]any{
			"v1": {{"subnet": "pcm0-10.100.0.0-24", "cidr": a, "gateway": "10.100.0.1"}},
			"v2": {{"subnet": "pcm0-10.100.1.0-24", "cidr": b, "gateway": "10.100.1.1"}}}}}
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
	ids := map[string]string{}
	for vnet, cidr := range map[string]string{"v1": a, "v2": b} {
		gateway := strings.Replace(cidr, ".0/24", ".1", 1)
		row, err := rows.Insert(ctx, &cloud.CloudResource{ServiceID: "pve", ProjectID: "p1", Region: "r1", Type: cloud.TypeNetwork, ExternalID: vnet,
			Data: pve.NetworkData(vnet, vnet, "pcm0", map[string]any{"cidr": cidr, "gateway": gateway, "subnets": []any{cidr},
				"subnetDetails": []any{map[string]any{"cidr": cidr, "gateway": gateway}}})})
		if err != nil {
			t.Fatal(err)
		}
		ids[vnet] = row.ID
	}
	if err := ps.ReconcileIsolation(ctx, "p1", "10.100.0.0/16", nil, nil); err != nil {
		t.Fatal(err)
	}
	if !site.accepts(a) || !site.accepts(b) {
		t.Fatalf("no rules to begin with: %v", site.rules)
	}
	remove := func(vnet string) (int, string) {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/project/p1/cloud/"+ids[vnet], nil).WithContext(httpx.WithRC(ctx, &httpx.RequestContext{Sub: sub})))
		return w.Code, w.Body.String()
	}
	refused := func(why, text string) {
		t.Helper()
		code, body := remove("v2")
		if code != http.StatusConflict || !strings.Contains(body, text) || len(site.taken()) != 0 {
			t.Errorf("%s: %d %s", why, code, body)
		}
		if row, err := rows.FindByID(ctx, ids["v2"]); err != nil || row == nil || !slices.Equal(pve.NetworkCIDRs(row), []string{b}) || !slices.Contains(nas.current(), b) {
			t.Errorf("%s: row %+v %v, exports %v", why, row, err, nas.current())
		}
	}

	site.bridge = "v2"
	refused("a server on it", "in use by a server")
	site.bridge = ""
	mustInsert(t, db, "cloudResource", pgdoc.M{"_id": "k8s", "type": cloud.TypeKubernetesCluster, "projectId": "p1", "serviceId": "kamaji", "externalId": "c1",
		"clusterLifecycle": pgdoc.M{"computeId": "pve", "bridge": "v2"}})
	refused("a cluster on it", "held by a registered Kubernetes cluster")
	if _, err := db.C("cloudResource").DeleteByID(ctx, "k8s"); err != nil {
		t.Fatal(err)
	}

	var exported []string // when Proxmox is told to let the subnet go
	site.set(func() {
		site.onWrite = func(w string) {
			if strings.HasPrefix(w, "DELETE /vnets/v2") && exported == nil {
				exported = append([]string{}, nas.current()...)
			}
		}
	})
	if code, body := remove("v2"); code >= 300 {
		t.Fatalf("delete: %d %s", code, body)
	}
	if exported == nil || slices.Contains(exported, b) || slices.Contains(nas.current(), b) || !slices.Contains(nas.current(), a) {
		t.Errorf("exports %v when the subnet went, %v after it", exported, nas.current())
	}
	if site.accepts(b) || !site.accepts(a) {
		t.Errorf("rules after the delete: %v", site.rules)
	}
}
