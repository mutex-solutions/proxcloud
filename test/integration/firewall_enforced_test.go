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
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/syncjob"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// fwSite is a Proxmox site as far as the firewall state check reads it: the datacenter switch, two nodes and their
// firewall kind, and a cluster rule list that holds one rule the product did not write, naming a set that is gone (as
// a site's cluster.fw may: Proxmox skips such a rule and goes on). Every other read answers an empty list; a write
// fails the test.
type fwSite struct {
	t          *testing.T
	mu         sync.Mutex
	datacenter int            // enable of /cluster/firewall/options
	nftables   map[string]int // per node
	unreadable bool           // the options answer 500
	writes     []string
}

func (f *fwSite) set(change func(*fwSite)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f)
}

func (f *fwSite) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/api2/json")
	write := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	if r.Method != http.MethodGet {
		f.writes = append(f.writes, r.Method+" "+path)
		f.t.Errorf("the check wrote to Proxmox: %s %s", r.Method, path)
		write(nil)
		return
	}
	node, isNodeOptions := strings.CutPrefix(path, "/nodes/")
	node, isNodeOptions = strings.CutSuffix(node, "/firewall/options")
	switch {
	case (path == "/cluster/firewall/options" || isNodeOptions) && f.unreadable:
		w.WriteHeader(http.StatusInternalServerError)
	case path == "/cluster/firewall/options":
		write(map[string]any{"enable": f.datacenter, "policy_in": "DROP"})
	case isNodeOptions:
		write(map[string]any{"nftables": f.nftables[node]})
	case path == "/nodes":
		write([]any{map[string]any{"node": "n1", "status": "online"}, map[string]any{"node": "n2", "status": "online"}})
	case path == "/cluster/firewall/rules":
		write([]any{map[string]any{"pos": 0, "type": "in", "action": "ACCEPT", "source": "+dc/gone", "enable": 1, "comment": "an operator's own rule"}})
	default:
		write([]any{})
	}
}

// Rule A9 of v0.14.0, the site part: a site whose firewall is not enforcing is loud. Over real PostgreSQL and a fake
// Proxmox, pass by pass of the services sync:
//
//   - the datacenter switch off, or a node on the legacy firewall, sets config.firewallEnforced {ok false, reason, at},
//     writes ONE audit row and ONE alert line per change (not per pass), and the tenant's service answer carries the
//     flag without the reason;
//   - a site that cannot be asked keeps its last state;
//   - the next good pass brings the state back to ok, with one audit row;
//   - a rule of somebody else that names a missing set never turns the state red;
//   - the check writes nothing to Proxmox.
func TestSyncReportsASiteWhoseFirewallIsNotEnforcing(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	site := &fwSite{t: t, datacenter: 1, nftables: map[string]int{"n1": 1, "n2": 1}}
	srv := httptest.NewServer(site)
	t.Cleanup(srv.Close)

	const sub = "owner-sub"
	for coll, doc := range map[string]pgdoc.M{
		"users":                {"sub": sub, "email": "o@example.org"},
		"organization":         {"_id": "o1", "name": "o", "billingProfileId": "bp1"},
		"organization_members": {"organizationId": "o1", "sub": sub, "roles": []string{"OWNER"}},
		"externalService": {"_id": "pve", "name": "site one", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
			"config": pgdoc.M{"provider": "proxmox", "apiUrl": srv.URL, "region": "r1", "poolPrefix": "pc-", "regions": pgdoc.M{"r1": pgdoc.M{}}}},
		// Not ENABLED: this test is the provider's pass, which runs whatever projects the provider has.
		"project": {"_id": "p1", "name": "p", "status": "DISABLED", "organizationId": "o1",
			"memberships": []pgdoc.M{{"sub": sub, "role": project.RoleOwner}},
			"services":    []any{pgdoc.M{"serviceId": "pve", "provider": "proxmox", "region": "r1", "pool": "pc-p1"}}},
	} {
		mustInsert(t, db, coll, doc)
	}
	ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "portal@pve!sync", Secret: "key"}, "pve", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	pveFor := func(*externalservice.ExternalService) (*pve.Service, error) { return ps, nil }
	esSvc := externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("k"))
	auditSvc := audit.NewService(audit.NewRepo(db), slog.Default())
	var logged bytes.Buffer // the job logs from the pass itself, which this test runs in its own goroutine
	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	job := syncjob.New(project.NewRepo(db), esSvc, cloud.NewRepo(db), slog.New(slog.NewTextHandler(&logged, nil))).
		WithProxmoxFactory(pveFor).WithAudit(auditSvc).WithNow(func() time.Time { return now })

	// The tenant's console: GET /project/{id}/service.
	orgRepo, billingRepo, users := org.NewRepo(db), billing.NewRepo(db), user.NewRepo(db)
	h := project.NewHandler(project.NewService(project.NewRepo(db), orgRepo, billingRepo, users, nil), project.NewPolicy(org.NewPolicy(orgRepo)),
		org.NewService(orgRepo, billingRepo, nil), users, auditSvc, billingRepo, cloud.NewRepo(db), esSvc, nil, nil, "r1")
	router := chi.NewRouter()
	h.Routes(router)
	tenantSees := func() (flag map[string]any, body string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/project/p1/service", nil)
		req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: sub}))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		var out struct {
			Data []map[string]any `json:"data"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &out) != nil || len(out.Data) != 1 {
			t.Fatalf("GET /project/p1/service: %d %s", w.Code, w.Body.String())
		}
		flag, _ = out.Data[0]["firewallEnforced"].(map[string]any)
		return flag, w.Body.String()
	}
	stored := func() (externalservice.PVEFirewallEnforced, bool) {
		t.Helper()
		es, err := esSvc.Get(ctx, "pve")
		if err != nil {
			t.Fatal(err)
		}
		return es.PVEFirewallEnforced()
	}
	// The audit rows are written in the background: wait for the wanted count, then give a row too many time to land.
	rows := func(action string, want int) []audit.AuditEvent {
		t.Helper()
		f := audit.Filter{ResourceType: "EXTERNAL_SERVICE", ResourceID: "pve", Action: action, Operator: true}
		deadline := time.Now().Add(10 * time.Second)
		for {
			if n, err := auditSvc.Count(ctx, f); err != nil {
				t.Fatal(err)
			} else if int(n) >= want || time.Now().After(deadline) {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		time.Sleep(300 * time.Millisecond)
		evs, err := auditSvc.QueryAll(ctx, f, 100)
		if err != nil {
			t.Fatal(err)
		}
		if len(evs) != want {
			t.Fatalf("%d audit rows %s, want %d: %+v", len(evs), action, want, evs)
		}
		return evs
	}
	alerts := func() int { return strings.Count(logged.String(), "alert=pve_firewall_not_enforced") }
	pass := func(change func(*fwSite)) {
		t.Helper()
		if change != nil {
			site.set(change)
		}
		now = now.Add(15 * time.Minute)
		if _, err := job.Run(ctx); err != nil {
			t.Fatal(err)
		}
	}

	if flag, _ := tenantSees(); flag != nil {
		t.Fatalf("before any sync the service carries %v", flag)
	}

	// 1. An enforcing site, with a foreign rule that names a missing set in its cluster rules: green and silent.
	pass(nil)
	if st, known := stored(); !known || !st.OK || st.Reason != "" || !st.At.Equal(now) {
		t.Fatalf("pass 1: stored %+v (known %v)", st, known)
	}
	if flag, _ := tenantSees(); flag == nil || flag["ok"] != true {
		t.Fatalf("pass 1: the tenant sees %v", flag)
	}
	if rows("FIREWALL_NOT_ENFORCED", 0); alerts() != 0 {
		t.Fatalf("pass 1: an enforcing site alerted:\n%s", logged.String())
	}

	// 2. The datacenter switch goes off.
	pass(func(f *fwSite) { f.datacenter = 0 })
	st, _ := stored()
	if st.OK || !strings.Contains(st.Reason, "datacenter firewall is switched off") || !st.At.Equal(now) {
		t.Fatalf("pass 2: stored %+v", st)
	}
	flag, body := tenantSees()
	if flag == nil || flag["ok"] != false || strings.Contains(body, "reason") || strings.Contains(body, "switched off") {
		t.Fatalf("pass 2: the tenant sees %v in %s", flag, body)
	}
	evs := rows("FIREWALL_NOT_ENFORCED", 1)
	if evs[0].Outcome != audit.OutcomeFailure || evs[0].ErrorMessage != st.Reason || evs[0].ResourceDisplayName != "site one" {
		t.Fatalf("pass 2: audit row %+v", evs[0])
	}
	if alerts() != 1 || !strings.Contains(logged.String(), "level=ERROR") {
		t.Fatalf("pass 2: %d alert lines:\n%s", alerts(), logged.String())
	}

	// 3. Still off: the time moves, nothing is said twice.
	offAt := now
	pass(nil)
	if st, _ := stored(); st.OK || !st.At.After(offAt) {
		t.Fatalf("pass 3: stored %+v", st)
	}
	if rows("FIREWALL_NOT_ENFORCED", 1); alerts() != 1 {
		t.Fatalf("pass 3: %d alert lines, want still 1", alerts())
	}

	// 4. The site cannot be asked: the last state stays, time included.
	before, _ := stored()
	pass(func(f *fwSite) { f.unreadable = true })
	if st, known := stored(); !known || st != before {
		t.Fatalf("pass 4: an unreadable site changed the state from %+v to %+v", before, st)
	}
	if flag, _ := tenantSees(); flag == nil || flag["ok"] != false {
		t.Fatalf("pass 4: the tenant sees %v", flag)
	}
	rows("FIREWALL_NOT_ENFORCED", 1)

	// 5. The switch is back on, and a node runs the legacy firewall: another reason, so another row.
	pass(func(f *fwSite) { f.unreadable, f.datacenter, f.nftables["n2"] = false, 1, 0 })
	if st, _ = stored(); st.OK || !strings.Contains(st.Reason, "node n2 ") || strings.Contains(st.Reason, "datacenter") {
		t.Fatalf("pass 5: stored %+v", st)
	}
	if rows("FIREWALL_NOT_ENFORCED", 2); alerts() != 2 {
		t.Fatalf("pass 5: %d alert lines, want 2", alerts())
	}
	rows("FIREWALL_ENFORCED", 0)

	// 6. The next good pass: ok again, said once. The foreign rule is still there.
	pass(func(f *fwSite) { f.nftables["n2"] = 1 })
	if st, _ = stored(); !st.OK || st.Reason != "" || !st.At.Equal(now) {
		t.Fatalf("pass 6: stored %+v", st)
	}
	if flag, _ := tenantSees(); flag == nil || flag["ok"] != true {
		t.Fatalf("pass 6: the tenant sees %v", flag)
	}
	if evs := rows("FIREWALL_ENFORCED", 1); evs[0].Outcome != audit.OutcomeSuccess {
		t.Fatalf("pass 6: audit row %+v", evs[0])
	}

	// 7. Green and silent again.
	pass(nil)
	rows("FIREWALL_ENFORCED", 1)
	if rows("FIREWALL_NOT_ENFORCED", 2); alerts() != 2 {
		t.Fatalf("pass 7: %d alert lines, want 2", alerts())
	}
	if len(site.writes) != 0 {
		t.Fatalf("the check wrote to Proxmox: %v", site.writes)
	}
}
