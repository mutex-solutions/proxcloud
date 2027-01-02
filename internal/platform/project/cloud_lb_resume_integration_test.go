//go:build integration

package project

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
)

// fastRetries makes the platform's own retries follow each other at once.
func fastRetries(t *testing.T) {
	every, tries := lbRetryEvery, lbRetryTries
	lbRetryEvery, lbRetryTries = 100*time.Millisecond, 100
	t.Cleanup(func() { lbRetryEvery, lbRetryTries = every, tries })
}

// replica is another process of the portal on the same database and Proxmox: it has nothing of s.h's memory.
func (s *lbBuildSite) replica() *Handler {
	return &Handler{svc: s.h.svc, cloud: s.h.cloud, esSvc: s.h.esSvc, sdnLock: lock.New(s.db), publicIPs: s.h.publicIPs, pveFlavors: s.h.pveFlavors, lbGW: s.h.lbGW,
		pveFor: func(*externalservice.ExternalService) (*pve.Service, error) { return s.ps, nil }}
}

// runningLB is a tenant's balancer that the create job has built and whose guests answer, with the portal that built it gone.
func runningLB(t *testing.T, s *lbBuildSite, ha bool) {
	t.Helper()
	s.f.booting = true
	worker := tenantLBRunner(t, s)
	tenantLBAccepted(t, s, ha)
	if did, err := worker.RunOnce(t.Context()); err != nil || !did {
		t.Fatalf("the create: %v, %v", did, err)
	}
	s.boom.Store(true) // every loop that the create left in the old process ends at its next step
	for id := range s.f.built() {
		s.f.set(id, func(g *lbGuest) { g.agentDown = false })
	}
}

func lbInOrder(lb *loadBalancer) bool {
	return lb.Status == lbStatusActive && lb.Converged && lb.UnsettledSince == "" && lb.Replacing == ""
}

// The portal ends between the create job of a balancer and its first configuration. Another process brings it to ACTIVE,
// without a services sync. It does the same with a change that was stored and not pushed, and with a replace that was cut off.
func TestLBGoesOnInAnotherProcess(t *testing.T) {
	for name, ha := range map[string]bool{"one VM": false, "a pair": true} {
		t.Run(name, func(t *testing.T) {
			fastRetries(t)
			ctx := t.Context()
			s := newLBBuildSite(t, 2, "net-1")
			runningLB(t, s, ha)
			time.Sleep(time.Second)
			if lb, err := lbOfRow(s.personRow()); err != nil || lb.Status != lbStatusBuild || lb.UnsettledSince == "" {
				t.Fatalf("after the stop: %+v, %v", lb, err)
			}
			s.replica().ResumeLoadBalancers(ctx)
			s.personLBUntil("after the create", nil, lbInOrder)

			es, proj := s.site()
			h := s.replica()
			before := lbOfRowMust(t, s).AppliedHash
			if err := h.pveLBUpdateConfig(ctx, es, proj, s.personRow(), map[string]any{
				"listeners": []any{map[string]any{"protocol": "http", "port": 80, "pool": "web"}},
				"pools":     []any{map[string]any{"name": "web", "protocol": "http"}}}); err != nil {
				t.Fatal(err)
			}
			h = s.replica()
			h.ResumeLoadBalancers(ctx)
			s.personLBUntil("after the change", nil, func(lb *loadBalancer) bool { return lbInOrder(lb) && lb.AppliedHash != before })
			if !ha {
				return
			}

			work, built, ok, err := h.lbBuildLock(ctx, s.personRow().ExternalID)
			if err != nil || !ok {
				t.Fatal(ok, err)
			}
			if _, err := h.lbEdit(work, es, s.personRow().ExternalID, func(lb *loadBalancer) { lb.Replacing = time.Now().UTC().Format(time.RFC3339) }); err != nil {
				t.Fatal(err)
			}
			h.ResumeLoadBalancers(ctx) // the replace is at work
			time.Sleep(time.Second)
			if lb := lbOfRowMust(t, s); lb.Replacing == "" || lb.Converged {
				t.Fatalf("a replace at work was disturbed: %+v", lb)
			}
			built()
			h.ResumeLoadBalancers(ctx)
			if lb := s.personLBUntil("after the replace", nil, lbInOrder); lb.ReplaceFault == "" {
				t.Fatalf("the cut off replace is not on the row: %+v", lb)
			}
		})
	}
}

// A change of sourceRanges alone leaves HAProxy's configuration as it is: only the firewall has to take it. It stays owed while
// the guest agent gives no answer and while Proxmox fails, and arrives after that, without a services sync.
func TestLBGoesOnWithAFirewallChange(t *testing.T) {
	for name, ha := range map[string]bool{"one VM": false, "a pair": true} {
		t.Run(name, func(t *testing.T) {
			fastRetries(t)
			ctx := t.Context()
			s := newLBBuildSite(t, 2, "net-1")
			runningLB(t, s, ha)
			es, proj := s.site()
			store := func(listener map[string]any) {
				t.Helper()
				if err := s.replica().pveLBUpdateConfig(ctx, es, proj, s.personRow(), map[string]any{
					"listeners": []any{listener}, "pools": []any{map[string]any{"name": "web", "protocol": "http"}}}); err != nil {
					t.Fatal(err)
				}
			}
			store(map[string]any{"protocol": "http", "port": 80, "pool": "web"})
			s.replica().ResumeLoadBalancers(ctx)
			before := s.personLBUntil("the first configuration", nil, lbInOrder)
			fault := func(agentDown bool, refuse string) {
				for id := range s.f.built() {
					s.f.set(id, func(g *lbGuest) { g.agentDown = agentDown })
				}
				s.f.mu.Lock()
				s.f.pairWire.refuse = refuse
				s.f.mu.Unlock()
			}
			owed := func(when string) {
				t.Helper()
				time.Sleep(time.Second) // some tries
				if lb := lbOfRowMust(t, s); lb.UnsettledSince == "" || lb.Converged {
					t.Fatalf("%s the change is off the note: %s, converged %v", when, lb.Status, lb.Converged)
				}
			}
			fault(true, "")
			store(map[string]any{"protocol": "http", "port": 80, "pool": "web", "sourceRanges": []any{"198.51.100.0/24"}})
			s.replica().ResumeLoadBalancers(ctx)
			owed("with a silent agent")
			fault(true, "GET firewall/rules") // the two overlap: a try between them would rightly deliver the change
			owed("with both")
			fault(false, "GET firewall/rules")
			owed("with a firewall that Proxmox does not read")
			fault(false, "")
			lb := s.personLBUntil("after the change", nil, lbInOrder)
			if lb.AppliedHash != before.AppliedHash {
				t.Error("the change was one of HAProxy's configuration too")
			}
			s.f.mu.Lock()
			defer s.f.mu.Unlock()
			for id := range s.f.guests {
				if !slices.ContainsFunc(s.f.rules[id], func(r pve.FirewallRule) bool { return r.Source == "198.51.100.0/24" }) {
					t.Errorf("VM %s has no rule for the sources: %+v", id, s.f.rules[id])
				}
			}
		})
	}
}

func lbOfRowMust(t *testing.T, s *lbBuildSite) *loadBalancer {
	t.Helper()
	lb, err := lbOfRow(s.personRow())
	if err != nil {
		t.Fatal(err)
	}
	return lb
}

// Two replicas find the same balancer. One works on it while the other waits, and then finds nothing left to do: one look at
// the VMs and one push in all.
func TestLBGoesOnInOneReplicaAtATime(t *testing.T) {
	fastRetries(t)
	ctx := t.Context()
	s := newLBBuildSite(t, 2, "net-1")
	runningLB(t, s, false)
	s.replica().ResumeLoadBalancers(ctx)
	s.personLBUntil("after the create", nil, lbInOrder)
	es, proj := s.site()
	if err := s.replica().pveLBUpdateConfig(ctx, es, proj, s.personRow(), map[string]any{
		"listeners": []any{map[string]any{"protocol": "http", "port": 80, "pool": "web"}},
		"pools":     []any{map[string]any{"name": "web", "protocol": "http"}}}); err != nil {
		t.Fatal(err)
	}
	s.f.mu.Lock()
	pushed := len(s.f.files)
	s.f.mu.Unlock()
	var looks atomic.Int32
	gate := make(chan struct{})
	s.f.vm.Lock()
	s.f.before = func(r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/cluster/resources") && r.Form.Get("type") == "vm" { // the first thing an apply reads
			looks.Add(1)
			<-gate
		}
		return true
	}
	s.f.vm.Unlock()
	a, b := s.replica(), s.replica()
	a.ResumeLoadBalancers(ctx)
	b.ResumeLoadBalancers(ctx)
	time.Sleep(time.Second) // both have tried by now
	if n := looks.Load(); n != 1 {
		t.Errorf("%d replicas at work at the same time", n)
	}
	close(gate)
	s.personLBUntil("after the change", nil, lbInOrder)
	idle := func(h *Handler) bool { _, runs := h.lbRetries.Load(s.personRow().ExternalID); return !runs }
	for end := time.Now().Add(20 * time.Second); !idle(a) || !idle(b); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("a replica still tries a balancer that is in order")
		}
	}
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	if n := len(s.f.files) - pushed; n != 1 || looks.Load() != 1 {
		t.Errorf("%d pushes and %d looks, want one of each", n, looks.Load())
	}
}

// What cannot be settled is tried once by a process, not for ever, and a new change is tried again. A suspended project's
// balancer waits for the resume.
func TestLBGoesOnOnceForEachPieceOfWork(t *testing.T) {
	ctx := t.Context()
	s := newLBBuildSite(t, 2, "net-1")
	es, _ := s.site()
	runningLB(t, s, false)
	h := s.replica()
	ext := s.personRow().ExternalID
	edit := func(f func(*loadBalancer)) {
		t.Helper()
		if _, err := h.lbEdit(ctx, es, ext, f); err != nil {
			t.Fatal(err)
		}
	}
	edit(func(lb *loadBalancer) { lb.Status = lbStatusDown })
	began := func() bool {
		h.ResumeLoadBalancers(ctx)
		_, runs := h.lbRetries.LoadAndDelete(ext) // the loop ends at its first turn
		return runs
	}
	s.setProject(t, StatusDisabled)
	if began() {
		t.Error("the balancer of a suspended project was tried")
	}
	s.setProject(t, StatusEnabled)
	if !began() {
		t.Error("the work was not begun")
	}
	if began() {
		t.Error("the same work was begun again")
	}
	edit(func(*loadBalancer) {})
	if !began() {
		t.Error("new work was not begun")
	}
}

func (s *lbBuildSite) setProject(t *testing.T, status string) {
	t.Helper()
	if _, err := s.db.C("project").SetByID(context.Background(), "p1", pgdoc.M{"status": status}, nil); err != nil {
		t.Fatal(err)
	}
}

// The process that kept the time of a worker's early removal is gone, and the cluster's controller is silent.
func TestLBDrainEndsInAnotherProcess(t *testing.T) {
	ctx := t.Context()
	s := newLBBuildSite(t, 2, "net-1")
	s.put("u1")
	members := func(lb *loadBalancer) int {
		if lb == nil || lb.Status != lbStatusActive || len(lb.Pools) == 0 {
			return 0
		}
		return len(lb.Pools[0].Members)
	}
	wait := func(what string, want int) {
		t.Helper()
		for end := time.Now().Add(60 * time.Second); members(s.row()) != want; time.Sleep(100 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s: %+v", what, s.row())
			}
		}
	}
	wait("both workers", 2)
	st, err := s.h.lbGW.State(ctx, "c1")
	if err != nil {
		t.Fatal(err)
	}
	st.DrainMembers = map[string][]string{"u1": {s.nodes[0].Address}}
	if err := s.h.lbGW.PutState(ctx, st); err != nil {
		t.Fatal(err)
	}
	s.h.lbClusterConverge(ctx, "c1", false)
	wait("one worker drains", 1)
	s.boom.Store(true)
	h := s.replica()
	h.ResumeLoadBalancers(ctx)
	time.Sleep(500 * time.Millisecond)
	if n := members(s.row()); n != 1 {
		t.Fatalf("the removal ended before its time: %d members", n)
	}
	if ok, err := s.db.C("lbGatewayState").SetByID(ctx, "c1", pgdoc.M{"updatedAt": time.Now().Add(-2 * lbDrainTTL).UTC()}, nil); err != nil || !ok {
		t.Fatal(ok, err)
	}
	h.ResumeLoadBalancers(ctx)
	wait("the removal ran out", 2)
	if _, release, ok, err := h.sdnLock.HoldWork(ctx, "lbc-c1", lbcLease, lbLockWait); err != nil || !ok { // the pass is at its end
		t.Fatal(ok, err)
	} else {
		release()
	}
}
