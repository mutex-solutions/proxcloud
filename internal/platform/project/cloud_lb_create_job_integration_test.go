//go:build integration

package project

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func tenantLBRunner(t *testing.T, s *lbBuildSite) *ServerJobRunner {
	t.Helper()
	ctx := t.Context()
	jobs := durablejobs.New(s.db)
	if err := jobs.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.h.SetServerJobs(ctx, jobs, s.db); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.C("project").SetByID(ctx, "p1", pgdoc.M{"services": []any{pgdoc.M{"serviceId": "svc", "provider": "proxmox"}}}, nil); err != nil {
		t.Fatal(err)
	}
	return &ServerJobRunner{Handler: s.h, Jobs: jobs, Lease: time.Minute, Log: slog.Default()}
}

func tenantLBRequest(t *testing.T, s *lbBuildSite, ha bool) *httptest.ResponseRecorder {
	t.Helper()
	es, proj := s.site()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/", nil).WithContext(t.Context())
	s.h.pveCreateLoadBalancer(w, r, &user.User{Sub: "u1"}, proj, es, map[string]any{
		"name": "web", "flavorId": "lb-small", "networkId": "net-1", "publicNetworkId": "vmbr1", "ha": ha,
	})
	return w
}

func tenantLBAccepted(t *testing.T, s *lbBuildSite, ha bool) (*cloud.CloudResource, *loadBalancer) {
	t.Helper()
	w := tenantLBRequest(t, s, ha)
	var answer httpx.Response[cloud.CloudResource]
	if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil || w.Code != http.StatusAccepted || answer.Data == nil {
		t.Fatalf("create: %d %s (%v)", w.Code, w.Body, err)
	}
	lb, err := lbOfRow(answer.Data)
	if err != nil || lb.CreateJob == "" {
		t.Fatalf("accepted load balancer: %+v (%v)", lb, err)
	}
	return answer.Data, lb
}

func TestTenantLBCreateResumes(t *testing.T) {
	for _, tc := range []struct {
		step             string
		ha               bool
		before, finished int
		clones           int
	}{
		{"before clone", false, 0, 0, 1},
		{"after single public hold", false, 1, 0, 2},
		{"after single VMID reuse", false, 1, 0, 2},
		{"after VIP hold", true, 0, 0, 2},
		{"after first attachment", true, 1, 1, 2},
		{"after second boot", true, 2, 1, 2},
	} {
		t.Run(tc.step, func(t *testing.T) {
			ctx := t.Context()
			s := newLBBuildSite(t, 2, "net-1")
			if _, err := s.db.C("flavor").SetByID(ctx, "lb-small", pgdoc.M{"networkMbps": 100}, nil); err != nil {
				t.Fatal(err)
			}
			s.ps.NetworkSpeeds = NetworkSpeeds(s.db, s.h.pveFlavors, "svc")
			s.h.SetIdempotency(s.db.C("cloudCreateKey"), "test")
			worker := tenantLBRunner(t, s)
			jobs := worker.Jobs
			es, proj := s.site()
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/", nil)
			if _, err := s.h.idempotency.InsertOne(ctx, idempotencyDoc{ID: "key", ProjectID: proj.ID, AttemptID: "attempt", State: idempotencyStateRunning}); err != nil {
				t.Fatal(err)
			}
			req = req.WithContext(context.WithValue(req.Context(), createAttemptKey{}, &createAttempt{keyID: "key", attemptID: "attempt"}))
			data := map[string]any{"name": "web", "flavorId": "lb-small", "networkId": "net-1", "publicNetworkId": "vmbr1"}
			if !tc.ha { // also exercise the default paired mode, without sending ha: true
				data["ha"] = false
			}
			s.h.pveCreateLoadBalancer(w, req, &user.User{Sub: "u1", FirstName: "Ada"}, proj, es, data)
			var answer httpx.Response[cloud.CloudResource]
			if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil || w.Code != http.StatusAccepted || answer.Data == nil {
				t.Fatalf("create: %d %s (%v)", w.Code, w.Body, err)
			}
			row := answer.Data
			lb, err := lbOfRow(row)
			if err != nil || lb.Status != lbStatusBuild || lb.CreateJob == "" || lb.HA != tc.ha || len(s.f.built()) != 0 {
				t.Fatalf("accepted before build: %+v (%v)", lb, err)
			}
			var receipt idempotencyDoc
			if ok, err := s.h.idempotency.Get(ctx, "key", &receipt); err != nil || !ok || receipt.ResourceID != row.ID || receipt.JobID != lb.CreateJob || receipt.State != idempotencyStateDone {
				t.Fatalf("receipt not bound at acceptance: %+v (%v)", receipt, err)
			}
			j, err := jobs.ClaimKinds(ctx, time.Minute, []string{durablejobs.LoadBalancerCreate})
			if err != nil || j == nil || j.ID != lb.CreateJob {
				t.Fatalf("claim: %+v (%v)", j, err)
			}
			first, lost, done := durablejobs.LeaseContext(ctx)
			defer done()
			undo := func() {}
			cloneRequests := 0
			switch tc.step {
			case "after VIP hold":
				undo = s.onWrite("UPDATE", "cloudResource", `NEW.doc->'data'->'loadbalancer' ? 'vips'`, `RAISE EXCEPTION 'interrupted before VIP was saved'`)
			case "after second boot":
				undo = s.onInsert("cloudResource", `NEW.doc->>'type' = 'SERVER' AND NEW.doc->>'externalId' = '302'`, `RAISE EXCEPTION 'interrupted before second was attached'`)
			default:
				s.f.before = func(req *http.Request) bool {
					path := req.URL.Path
					if strings.HasSuffix(path, "/9000/clone") {
						cloneRequests++
						if tc.step == "before clone" || tc.step == "after first attachment" && cloneRequests == 2 {
							lost()
							return false
						}
					}
					if (tc.step == "after single public hold" || tc.step == "after single VMID reuse") && strings.HasSuffix(path, "/301/config") && req.Method != http.MethodGet {
						lost()
						return false
					}
					return true
				}
			}
			_ = s.h.runLBCreate(first, jobs, j)
			undo()
			// The abandoned acquisition receives no further calls from fake PVE.
			// Use a fresh worker context and make the previous lease/retry due.
			if _, err := s.db.Pool.Exec(ctx, `UPDATE durable_job SET next_at=clock_timestamp(), lease_until=CASE WHEN lease_until IS NULL THEN NULL ELSE clock_timestamp() END WHERE id=$1`, j.ID); err != nil {
				t.Fatal(err)
			}
			saved, err := s.h.cloud.FindByID(ctx, row.ID)
			if err != nil || saved == nil {
				t.Fatalf("find accepted row: %v", err)
			}
			partial, err := lbOfRow(saved)
			if err != nil || partial.CreateJob != j.ID || len(partial.Appliances) != tc.finished || len(s.f.built()) != tc.before {
				t.Fatalf("bad interruption: lb=%+v, VMs=%+v, err=%v", partial, s.f.built(), err)
			}
			owner := "301"
			if tc.ha {
				owner = LBAddressOwner(lb.ID)
			}
			ips, err := s.h.publicIPs.PublicForProject(ctx, es.ID, proj.ID)
			if err != nil || tc.step != "before clone" && (len(ips) != 1 || ips[0].ServerID != owner) {
				t.Fatalf("addresses at interruption: %+v (%v)", ips, err)
			}
			// All gated operations above only fire for that first acquisition.
			s.f.vm.Lock()
			s.f.before = nil
			s.f.vm.Unlock()
			var foreign *PublicIP
			foreignCfg := map[string]string{"name": "other-tenant-vm", "tags": "proxcloud", "smbios1": "uuid=11111111-1111-4111-8111-000000000999"}
			if tc.step == "after single VMID reuse" {
				s.f.vm.Lock()
				s.f.vms["301"] = &lbBuiltVM{node: "n1", pool: "pc-other", cfg: maps.Clone(foreignCfg)}
				s.f.vm.Unlock()
				foreign, err = s.h.publicIPs.Allocate(ctx, es.ID, "other", "301", publicNIC, *pveAllowedPublicNetwork(es, proj, "vmbr1"))
				if err != nil {
					t.Fatal(err)
				}
			}
			if did, err := worker.RunOnce(ctx); err != nil || !did {
				t.Fatalf("takeover: did=%v, err=%v", did, err)
			}
			terminal, err := jobs.Get(ctx, j.ID)
			if err != nil || terminal.State != "succeeded" {
				t.Fatalf("job did not finish: %+v (%v)", terminal, err)
			}
			saved, err = s.h.cloud.FindByID(ctx, row.ID)
			if err != nil || saved == nil {
				t.Fatalf("find completed row: %v", err)
			}
			result, err := lbOfRow(saved)
			want := 1
			if tc.ha {
				want = 2
			}
			vms := s.f.built()
			if foreign != nil {
				vm := vms["301"]
				held, err := s.h.publicIPs.ForServer(ctx, es.ID, "301")
				if err != nil || len(held) != 1 || !lbHoldsIP(held, foreign) || vm.pool != "pc-other" || !maps.Equal(vm.cfg, foreignCfg) {
					t.Fatalf("reused VMID or its new allocation changed: VM=%+v held=%+v (%v)", vm, held, err)
				}
				delete(vms, "301")
			}
			if err != nil || result.CreateJob != "" || result.PublicIP == "" || len(vms) != want || s.f.clones != tc.clones || s.reservations() != 0 {
				t.Fatalf("completed lb=%+v, VMs=%+v, clones=%d, err=%v", result, vms, s.f.clones, err)
			}
			for id, vm := range vms {
				for _, key := range []string{"net0", "net1"} {
					if !strings.Contains(vm.cfg[key], ",rate=11.920929") {
						t.Errorf("appliance %s %s: %s", id, key, vm.cfg[key])
					}
				}
				held, err := s.h.publicIPs.ForServer(ctx, es.ID, id)
				want := 2
				if tc.ha {
					want = 1 // only net0 is tied to a VM of a pair
				}
				if err != nil || len(held) != want {
					t.Fatalf("appliance address allocations: %+v (%v)", held, err)
				}
				if !result.owns(id) || vm.pool != s.ps.PoolFor(proj.ID) || pve.LBOfTags(vm.cfg["tags"]) != lb.ID {
					t.Fatalf("appliance not owned by accepted pair: %s %+v", id, vm)
				}
				if tc.ha && vm.node != vms[result.ServerID].node {
					t.Fatalf("simple-zone appliance is on a different node: %s %+v", id, vm)
				}
			}
			finalIPs, err := s.h.publicIPs.PublicForProject(ctx, es.ID, proj.ID)
			if err != nil || len(finalIPs) != 1 || finalIPs[0].IP != result.PublicIP || (tc.ha && (!lbHoldsIP(finalIPs, &ips[0]) || len(result.VIPs) != 1)) {
				t.Fatalf("public allocation after takeover: %+v (%v)", finalIPs, err)
			}
			if ok, err := s.h.idempotency.Get(ctx, "key", &receipt); err != nil || !ok || receipt.ResourceID != row.ID || receipt.State != idempotencyStateDone {
				t.Fatalf("receipt lost on takeover: %+v (%v)", receipt, err)
			}
			if did, err := worker.RunOnce(ctx); err != nil || did {
				t.Fatalf("completed job was reclaimed: did=%v err=%v", did, err)
			}
			var events []audit.AuditEvent
			if err := s.db.C("auditEvent").Find(ctx, pgdoc.M{"action": "CLOUD_RESOURCE_CREATE", "resourceId": row.ExternalID}, &events); err != nil || len(events) != 1 || events[0].Outcome != audit.OutcomeSuccess || (events[0].Actor == nil || events[0].Actor.ID != "u1") {
				t.Fatalf("create audit: %+v (%v)", events, err)
			}
		})
	}
}

func TestTenantLBCreateDeadCleanup(t *testing.T) {
	for _, tc := range []struct {
		name, vmid string
		ha         bool
		held       int
	}{
		{"single", "301", false, 2},
		{"pair second slot", "302", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s := newLBBuildSite(t, 2, "net-1")
			worker := tenantLBRunner(t, s)
			row, lb := tenantLBAccepted(t, s, tc.ha)
			es, proj := s.site()
			s.f.before = func(req *http.Request) bool {
				return !strings.HasSuffix(req.URL.Path, "/"+tc.vmid+"/resize")
			}
			if _, err := s.db.Pool.Exec(ctx, `UPDATE durable_job SET attempts=max_attempts-1 WHERE id=$1`, lb.CreateJob); err != nil {
				t.Fatal(err)
			}
			if did, err := worker.RunOnce(ctx); err != nil || !did {
				t.Fatalf("run final build: did=%v (%v)", did, err)
			}
			held, err := s.h.publicIPs.ForServer(ctx, es.ID, tc.vmid)
			if err != nil || len(held) != tc.held || s.reservations() != 1 {
				t.Fatalf("failed attempt did not hold its allocations: %+v (%v)", held, err)
			}
			if did, err := worker.CleanupDead(ctx); err != nil || !did {
				t.Fatalf("cleanup: did=%v (%v)", did, err)
			}
			held, err = s.h.publicIPs.ForServer(ctx, es.ID, tc.vmid)
			if err != nil || len(held) != 0 || s.reservations() != 0 {
				t.Fatalf("cleanup leaked allocations or reservation: %+v (%v)", held, err)
			}
			saved, err := s.h.cloud.FindByID(ctx, row.ID)
			if err != nil || saved == nil {
				t.Fatalf("find failed load balancer: %v", err)
			}
			failed, err := lbOfRow(saved)
			if err != nil || failed.CreateJob != "" || failed.Status != lbStatusError {
				t.Fatalf("failed load balancer: %+v (%v)", failed, err)
			}
			if err := s.h.pveDeleteLoadBalancer(ctx, es, proj, saved); err != nil {
				t.Fatalf("delete failed load balancer: %v", err)
			}
			held, err = s.h.publicIPs.ForProject(ctx, es.ID, proj.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, ip := range held {
				if ip.ServerID != kamajiReservation("c1") {
					t.Errorf("leftover allocation after delete: %+v", ip)
				}
			}
		})
	}
}

// The node goes down during the clone: its VM stays locked and in no pool, and its number is all the attempt has of it.
// The create goes on under another number, or ends once its tries are over, and the balancer can be deleted.
func TestTenantLBCreateEndsACloneThatWasCutOff(t *testing.T) {
	for _, dead := range []bool{false, true} {
		t.Run(fmt.Sprintf("tries over %v", dead), func(t *testing.T) {
			ctx := t.Context()
			s := newLBBuildSite(t, 2, "net-1")
			worker := tenantLBRunner(t, s)
			row, lb := tenantLBAccepted(t, s, true)
			es, proj := s.site()
			var cut atomic.Bool
			s.f.before = func(req *http.Request) bool {
				if !strings.HasSuffix(req.URL.Path, "/9000/clone") || cut.Swap(true) {
					return true
				}
				s.f.vm.Lock()
				defer s.f.vm.Unlock()
				s.f.hidden = req.PostForm.Get("newid")
				s.f.vms[s.f.hidden] = &lbBuiltVM{node: "n1", sets: map[string][]string{}, cfg: map[string]string{"name": req.PostForm.Get("name"), "lock": "clone"}}
				return false
			}
			if dead {
				if _, err := s.db.Pool.Exec(ctx, `UPDATE durable_job SET attempts=max_attempts-1 WHERE id=$1`, lb.CreateJob); err != nil {
					t.Fatal(err)
				}
			}
			if did, err := worker.RunOnce(ctx); err != nil || !did || !cut.Load() {
				t.Fatalf("the run that is cut off: did=%v (%v)", did, err)
			}
			if dead {
				if did, err := worker.CleanupDead(ctx); err != nil || !did {
					t.Fatalf("cleanup: did=%v (%v)", did, err)
				}
			} else {
				if _, err := s.db.Pool.Exec(ctx, `UPDATE durable_job SET next_at=clock_timestamp() WHERE id=$1`, lb.CreateJob); err != nil {
					t.Fatal(err)
				}
				if did, err := worker.RunOnce(ctx); err != nil || !did {
					t.Fatalf("the next run: did=%v (%v)", did, err)
				}
			}
			saved, err := s.h.cloud.FindByID(ctx, row.ID)
			if err != nil || saved == nil {
				t.Fatalf("find the load balancer: %v", err)
			}
			got, err := lbOfRow(saved)
			if err != nil || got.CreateJob != "" || (got.Status == lbStatusError) != dead || (len(got.Appliances) == 2) == dead || s.reservations() != 0 {
				t.Fatalf("after the cut: %+v, %d reservations (%v)", got, s.reservations(), err)
			}
			if !dead {
				return
			}
			if err := s.h.pveDeleteLoadBalancer(ctx, es, proj, saved); err != nil {
				t.Fatalf("delete: %v", err)
			}
			if held, err := s.h.publicIPs.ForServer(ctx, es.ID, LBAddressOwner(lb.ID)); err != nil || len(held) != 0 {
				t.Fatalf("the address after the delete: %+v (%v)", held, err)
			}
		})
	}
}

// The node goes down with the clone request and stays down: nothing reads its tasks, and the VM is hidden. The create goes on
// on the other node. With its tries over it ends, and the balancer can be deleted while the node is still down.
func TestTenantLBCreateLeavesAHostThatIsDown(t *testing.T) {
	for _, over := range []bool{false, true} {
		t.Run(fmt.Sprintf("tries over %v", over), func(t *testing.T) {
			ctx := t.Context()
			s := newLBBuildSite(t, 2, "net-1")
			worker := tenantLBRunner(t, s)
			if !over { // the template has a copy on each node
				s.f.copies = true
				if _, err := s.db.C("externalService").SetByID(ctx, "svc", pgdoc.M{"config.templates": pgdoc.M{}}, nil); err != nil {
					t.Fatal(err)
				}
			}
			row, lb := tenantLBAccepted(t, s, true)
			es, proj := s.site()
			s.f.before = func(req *http.Request) bool {
				s.f.vm.Lock()
				defer s.f.vm.Unlock()
				if p := strings.Split(req.URL.Path, "/"); s.f.dead == "" && p[len(p)-1] == "clone" {
					s.f.dead, s.f.hidden = p[len(p)-4], req.PostForm.Get("newid")
					s.f.vms[s.f.hidden] = &lbBuiltVM{node: s.f.dead, sets: map[string][]string{}, cfg: map[string]string{"name": req.PostForm.Get("name"), "lock": "clone"}}
				}
				return true
			}
			if over {
				if _, err := s.db.Pool.Exec(ctx, `UPDATE durable_job SET attempts=max_attempts-1 WHERE id=$1`, lb.CreateJob); err != nil {
					t.Fatal(err)
				}
			}
			if did, err := worker.RunOnce(ctx); err != nil || !did || s.f.dead == "" {
				t.Fatalf("the run whose node goes down: did=%v (%v)", did, err)
			}
			if over {
				if did, err := worker.CleanupDead(ctx); err != nil || !did {
					t.Fatalf("cleanup: did=%v (%v)", did, err)
				}
			} else {
				if _, err := s.db.Pool.Exec(ctx, `UPDATE durable_job SET next_at=clock_timestamp() WHERE id=$1`, lb.CreateJob); err != nil {
					t.Fatal(err)
				}
				if did, err := worker.RunOnce(ctx); err != nil || !did {
					t.Fatalf("the next run: did=%v (%v)", did, err)
				}
			}
			saved, err := s.h.cloud.FindByID(ctx, row.ID)
			if err != nil || saved == nil {
				t.Fatalf("find the load balancer: %v", err)
			}
			got, err := lbOfRow(saved)
			if err != nil || got.CreateJob != "" || (got.Status == lbStatusError) != over || (len(got.Appliances) == 2) == over || s.reservations() != 0 {
				t.Fatalf("with the node down: %+v, %d reservations (%v)", got, s.reservations(), err)
			}
			for _, a := range got.Appliances {
				if a.Node == s.f.dead {
					t.Errorf("appliance %s is on the node that is down", a.ServerID)
				}
			}
			if !over {
				return
			}
			if err := s.h.pveDeleteLoadBalancer(ctx, es, proj, saved); err != nil {
				t.Fatalf("delete: %v", err)
			}
			if held, err := s.h.publicIPs.ForServer(ctx, es.ID, LBAddressOwner(lb.ID)); err != nil || len(held) != 0 {
				t.Fatalf("the address after the delete: %+v (%v)", held, err)
			}
		})
	}
}

func TestTenantLBCreateQuotaRefusal(t *testing.T) {
	ctx := t.Context()
	s := newLBBuildSite(t, 1, "net-1")
	worker := tenantLBRunner(t, s)
	if _, err := s.h.cloud.Insert(ctx, &cloud.CloudResource{ExternalID: "201", ProjectID: "p1", ServiceID: "svc", Type: cloud.TypeServer}); err != nil {
		t.Fatal(err)
	}
	w := tenantLBRequest(t, s, false)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "Quota exceeded for servers: 1 in use, 1 requested, limit 1") {
		t.Fatalf("quota refusal: %d %s", w.Code, w.Body)
	}
	if did, err := worker.RunOnce(ctx); err != nil || did {
		t.Fatalf("refused create queued a job: did=%v (%v)", did, err)
	}
}

func TestTenantLBCreatePermanentRefusal(t *testing.T) {
	ctx := t.Context()
	s := newLBBuildSite(t, 2, "net-1")
	worker := tenantLBRunner(t, s)
	row, lb := tenantLBAccepted(t, s, true)
	if _, err := s.db.C("externalService").SetByID(ctx, "svc", pgdoc.M{"config.lbImage": "missing-image"}, nil); err != nil {
		t.Fatal(err)
	}
	if did, err := worker.RunOnce(ctx); err != nil || !did {
		t.Fatalf("worker refusal: did=%v (%v)", did, err)
	}
	job, err := worker.Jobs.Get(ctx, lb.CreateJob)
	if err != nil || job.State != "dead" || job.Attempts != 1 {
		t.Fatalf("permanent refusal was retried or not settled: %+v (%v)", job, err)
	}
	es, proj := s.site()
	if _, err := s.h.pveLBApply(ctx, es, proj, row.ExternalID); err != nil {
		t.Fatal(err)
	}
	saved, err := s.h.cloud.FindByID(ctx, row.ID)
	if err != nil || saved == nil {
		t.Fatalf("find refused load balancer: %v", err)
	}
	failed, err := lbOfRow(saved)
	if err != nil || failed.CreateJob != "" || failed.Status != lbStatusError || !strings.Contains(failed.StatusMessage, "only your operator can add it") || strings.Contains(failed.StatusMessage, "missing-image") {
		t.Fatalf("tenant refusal: %+v (%v)", failed, err)
	}
}
