package project

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/lbgw"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

func drainState(t *testing.T) *lbgw.State {
	t.Helper()
	s := lbgw.Service{UID: "web", Ports: []lbgw.Port{{Port: 80, NodePort: 30080}, {Port: 53, NodePort: 30053, Protocol: "UDP"}}}
	st := &lbgw.State{ID: "c", Nodes: []string{"192.0.2.10", "192.0.2.11"}, Services: []lbgw.Service{s}}
	nodes := []lbgw.Node{{Name: "old", Address: st.Nodes[0], Drain: &lbgw.DrainHint{Ready: true, Cordoned: true}}, {Name: "new", Address: st.Nodes[1], Drain: &lbgw.DrainHint{Ready: true}}}
	workers := map[string]kamaji.WorkerDrain{"old": {Machine: "old", UID: "u", Infrastructure: "infra", ProviderID: "proxmox://worker", Address: st.Nodes[0]}}
	lbDrainWorkers(st, nodes, map[string]bool{"old": true, "new": false})
	lbDrainTargets(st, "p", nodes, workers)
	if len(st.DrainTargets) != 1 {
		t.Fatal("no eligible drain")
	}
	lbDrainEpoch(st, nil)
	return st
}

func TestLBDrainWaitBothAppliances(t *testing.T) {
	st := drainState(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	h, f, es, lb := lbApplyFixture(t)
	lb.Cluster = &lbCluster{ID: st.ID, applying: st}
	for _, vm := range []string{"301", "302"} {
		f.set(vm, func(g *lbGuest) {
			fresh(g)
			g.role = "BACKUP"
			if vm == "302" {
				g.role = "MASTER"
				g.holds = true
			}
		})
	}
	apply := func(nodes []string) {
		t.Helper()
		lb.LBSpec = lbClusterServiceSpec(pve.LBSpec{}, st.Services[0], lb.VIPs[0], nodes)
		if err := h.lbApplyPair(t.Context(), es, &Project{ID: "p1"}, &cloud.CloudResource{}, lb); err != nil {
			t.Fatal(err)
		}
	}
	apply(st.Nodes)
	oldHA, oldLVS := f.guests["301"].loaded, f.guests["302"].ipvs()
	id := st.DrainTargets[0].DrainIdentity
	read := func(context.Context) (*lbgw.State, *loadBalancer) { return st, lb }
	if waitForDrain(ctx, id, time.Millisecond, read) {
		t.Fatal("pair still has the worker")
	}
	f.set("302", func(g *lbGuest) { g.upgrading = true })
	apply(st.DrainMembers["web"])
	if lb.Cluster.DrainAck != "" {
		t.Fatal("holder did not take the change")
	}
	f.set("302", func(g *lbGuest) { g.upgrading = false })
	apply(st.DrainMembers["web"])
	if lb.Cluster.DrainAck == "" {
		t.Fatalf("missing acknowledgment: %s %q %+v", lb.Status, lb.StatusMessage, lb.Appliances)
	}
	// A keepalived update that waits for the address to move says nothing of the workers: both are out of the worker.
	if box := f.guests["302"].box; box != nil {
		box.Write("/run/keepalived.pid", "42\n")
		box.Write("/proc/42/maps", "0000 r-xp 0000 00:00 42 /usr/sbin/keepalived (deleted)\n")
		apply(st.DrainMembers["web"])
		if lb.Cluster.DrainAck == "" || !strings.Contains(lb.StatusMessage, "pending on VM 302, which holds the address") {
			t.Fatalf("an update on the holder withheld the acknowledgment: %q", lb.StatusMessage)
		}
		box.Remove("/proc/42/maps")
	}
	// A file rename can precede the reload. Same binds and current file
	// hashes must not confirm the old worker out of either running service.
	for _, proto := range []string{"HAProxy", "IPVS"} {
		if proto == "HAProxy" {
			f.set("301", func(g *lbGuest) { g.runtimeHA = oldHA })
		} else {
			f.set("302", func(g *lbGuest) { g.runtimeLVS = oldLVS })
		}
		apply(st.DrainMembers["web"])
		if lb.Cluster.DrainAck != "" || !lb.Cluster.DrainReadAt.IsZero() {
			t.Errorf("confirmed while %s still has the departing worker", proto)
		}
		f.set("301", func(g *lbGuest) { g.runtimeHA = "" })
		f.set("302", func(g *lbGuest) { g.runtimeLVS = "" })
		apply(st.DrainMembers["web"])
		if lb.Cluster.DrainAck == "" {
			t.Fatalf("missing confirmation after %s caught up", proto)
		}
	}
	for _, g := range f.guests {
		if strings.Contains(g.loaded, st.Nodes[0]) || !strings.Contains(g.loaded, st.Nodes[1]) || strings.Contains(g.disk[lbGuestLVSFiles[0]], st.Nodes[0]) || !strings.Contains(g.disk[lbGuestLVSFiles[0]], st.Nodes[1]) {
			t.Fatal("worker still in TCP/UDP or the staying worker was lost")
		}
	}
	ack := lb.Cluster.DrainAck
	legacy, _ := json.Marshal([]any{lbStateDigest(st), lb.AppliedHash, lb.Appliances, lb.Cluster.DrainReadAt})
	if lbHash(string(legacy)) == ack {
		t.Fatal("a file-only receipt can still confirm runtime membership")
	}
	if !lbDrainPools(lb, st, st.Nodes[0]) {
		t.Fatal("expected both rendered pools")
	}
	good := lb.Pools
	lb.Pools = lb.Pools[:1]
	if lbDrainPools(lb, st, st.Nodes[0]) {
		t.Fatal("missing UDP pool counted as a removal")
	}
	lb.Pools = good
	lb.Cluster.DrainAck = ""
	count := 0
	if !waitForDrain(ctx, id, time.Millisecond, func(ctx context.Context) (*lbgw.State, *loadBalancer) {
		count++
		if count == 2 {
			lb.Cluster.DrainAck = ack
		}
		return read(ctx)
	}) || count != 2 {
		t.Fatalf("did not wait for both: %d", count)
	}
	// The DELETE came before the PUT that names the worker: nothing yet, then
	// the declaration, then both appliances.
	early := *st
	early.DrainTargets, early.DrainMembers, early.DrainEpoch = nil, nil, ""
	count = 0
	if !waitForDrain(ctx, id, time.Millisecond, func(ctx context.Context) (*lbgw.State, *loadBalancer) {
		count++
		lb.Cluster.DrainAck = ""
		if count == 1 {
			return &early, lb
		}
		if count == 3 {
			lb.Cluster.DrainAck = ack
		}
		return read(ctx)
	}) || count != 3 {
		t.Fatalf("did not wait for the declaration and then both appliances: %d", count)
	}
	for _, mutate := range []func(*lbAppliance){func(a *lbAppliance) { a.LVSHash = "stale" }, func(a *lbAppliance) { a.HAProxyHash = "stale" }, func(a *lbAppliance) { a.ServerID = "301" }, func(a *lbAppliance) { a.Reason = "held" }} {
		before := lb.Appliances[1]
		mutate(&lb.Appliances[1])
		if lbDrainReceipt(lb, st) != "" {
			t.Fatal("stale appliance accepted")
		}
		lb.Appliances[1] = before
	}
	row := &cloud.CloudResource{}
	if err := setLBRow(row, lb); err != nil {
		t.Fatal(err)
	}
	saved, err := lbOfRow(row)
	if err != nil || saved.Cluster.DrainAck != ack || lbDrainReceipt(saved, st) != ack {
		t.Fatalf("receipt lost in row: %v", err)
	}
	// A controller heartbeat says nothing about the age of either appliance's
	// readback. A changed timestamp must also invalidate the original receipt.
	last := *st
	lbDrainEpoch(st, &last)
	for _, ts := range []time.Time{{}, time.Now().Add(-drainFresh - time.Second), time.Now().Add(time.Minute)} {
		saved.Cluster.DrainReadAt = ts
		if lbDrainReceipt(saved, st) != "" {
			t.Fatal("invalid pair time accepted after a fresh heartbeat")
		}
	}
	saved.Cluster.DrainReadAt = lb.Cluster.DrainReadAt.Add(-time.Second)
	if lbDrainReceipt(saved, st) == ack {
		t.Fatal("receipt did not bind the original pair read time")
	}
	wrong := id
	wrong.MachineUID = "other"
	short, stop := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer stop()
	if waitForDrain(short, wrong, time.Millisecond, read) {
		t.Fatal("wrong machine accepted")
	}
	st.Services = append(st.Services, lbgw.Service{UID: "local", ExternalTrafficPolicy: "Local"})
	if waitForDrain(t.Context(), id, time.Millisecond, read) {
		t.Fatal("no staying local endpoint")
	}
}

func TestLBDrainDeadlineAndWithdrawal(t *testing.T) {
	st := drainState(t)
	id := st.DrainTargets[0].DrainIdentity
	lb := &loadBalancer{HA: true, Cluster: &lbCluster{ID: st.ID}, Appliances: []lbAppliance{{ServerID: "a"}, {ServerID: "b"}}}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if waitForDrain(ctx, id, time.Millisecond, func(context.Context) (*lbgw.State, *loadBalancer) { return st, lb }) || ctx.Err() == nil {
		t.Fatal("must time out unconfirmed")
	}
	last := *st
	lbDrainEpoch(st, &last)
	if st.DrainEpoch != last.DrainEpoch {
		t.Fatal("identical heartbeat changed identity")
	}
	reads := 0
	if waitForDrain(t.Context(), id, time.Millisecond, func(context.Context) (*lbgw.State, *loadBalancer) {
		reads++
		if reads == 2 {
			st.DrainMembers = nil
		}
		return st, lb
	}) || reads != 2 {
		t.Fatal("did not stop on withdrawal")
	}
	next := drainState(t)
	lbDrainEpoch(next, st)
	if next.DrainEpoch == last.DrainEpoch {
		t.Fatal("old receipt reusable after withdrawal")
	}
	reads = 0
	interrupted, stop := context.WithCancel(t.Context())
	defer stop()
	if waitForDrain(interrupted, id, time.Millisecond, func(context.Context) (*lbgw.State, *loadBalancer) {
		reads++
		stop()
		return next, lb
	}) || reads != 1 {
		t.Fatal("interrupted admission retried or confirmed")
	}
}

func TestLBDrainWaitsForLateDeclaration(t *testing.T) {
	declared := drainState(t)
	id := declared.DrainTargets[0].DrainIdentity
	early := func() *lbgw.State {
		st := *declared
		st.DrainTargets, st.DrainMembers, st.DrainEpoch = nil, nil, ""
		return &st
	}
	pair := func() *loadBalancer {
		return &loadBalancer{HA: true, Status: lbStatusActive, Cluster: &lbCluster{ID: declared.ID}, Appliances: []lbAppliance{{ServerID: "a"}, {ServerID: "b"}}}
	}
	for _, tc := range []struct {
		name   string
		change func(*lbgw.State, *loadBalancer)
	}{
		{"no pair", func(_ *lbgw.State, lb *loadBalancer) { lb.HA = false }},
		{"one appliance", func(_ *lbgw.State, lb *loadBalancer) { lb.Appliances = lb.Appliances[:1] }},
		{"not in service", func(_ *lbgw.State, lb *loadBalancer) { lb.Status = lbStatusBuild }},
		{"no Service", func(st *lbgw.State, _ *loadBalancer) { st.Services = nil }},
		{"last worker", func(st *lbgw.State, _ *loadBalancer) { st.Nodes = st.Nodes[:1] }},
		{"no Service on two workers", func(st *lbgw.State, _ *loadBalancer) {
			svc, only := st.Services[0], []string{st.Nodes[0]}
			svc.Nodes = &only
			st.Services = []lbgw.Service{svc}
		}},
		{"silent controller", func(st *lbgw.State, _ *loadBalancer) {
			old := time.Now().Add(-drainFresh - time.Second)
			st.UpdatedAt = &old
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, lb, reads := early(), pair(), 0
			tc.change(st, lb)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if waitForDrain(ctx, id, time.Millisecond, func(context.Context) (*lbgw.State, *loadBalancer) { reads++; return st, lb }) || reads != 1 {
				t.Fatalf("waited with nothing to wait for: %d reads", reads)
			}
		})
	}
	// Declared late, then taken back: over at once, although the pair is there.
	reads := 0
	if waitForDrain(t.Context(), id, time.Millisecond, func(context.Context) (*lbgw.State, *loadBalancer) {
		reads++
		if reads == 2 {
			return declared, pair()
		}
		return early(), pair()
	}) || reads != 3 {
		t.Fatalf("did not stop when the late declaration was withdrawn: %d reads", reads)
	}
	// One worker is the only one of a Service, but another can still be named: it keeps looking.
	mixed := early()
	both, only := mixed.Services[0], mixed.Services[0]
	nodes, last := []string{"192.0.2.10", "192.0.2.11"}, []string{"192.0.2.11"}
	both.Nodes, only.UID, only.Nodes = &nodes, "only", &last
	mixed.Services = []lbgw.Service{both, only}
	// Never declared, or a receipt that this decision did not earn: only the deadline ends it, unconfirmed.
	for _, st := range []*lbgw.State{early(), mixed, declared} {
		lb := pair()
		lb.Cluster.DrainAck = "stale"
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		if waitForDrain(ctx, id, time.Millisecond, func(context.Context) (*lbgw.State, *loadBalancer) { return st, lb }) || ctx.Err() == nil {
			t.Error("must time out unconfirmed")
		}
		cancel()
	}
}

func TestLBDrainTargetsSkipUnrelatedAndLast(t *testing.T) {
	for _, tc := range []string{"cordon only", "address mismatch", "no cordon", "not selected", "last worker", "last local endpoint", "other deletion"} {
		t.Run(tc, func(t *testing.T) {
			st := drainState(t)
			st.DrainTargets = nil
			st.DrainMembers = nil
			w := kamaji.WorkerDrain{Address: st.Nodes[0]}
			nodes := []lbgw.Node{{Name: "old", Address: st.Nodes[0], Drain: &lbgw.DrainHint{Cordoned: true}}, {Name: "new", Address: st.Nodes[1], Drain: &lbgw.DrainHint{Ready: true}}}
			deleting := map[string]bool{"old": true, "new": false}
			switch tc {
			case "cordon only":
				deleting["old"] = false
			case "address mismatch":
				w.Address = st.Nodes[1]
			case "no cordon":
				nodes[0].Drain.Cordoned = false
			case "not selected":
				st.Services[0].Nodes = &[]string{st.Nodes[1]}
			case "last worker":
				nodes[1].Drain.Ready = false
			case "last local endpoint":
				st.Services[0].ExternalTrafficPolicy = "Local"
			case "other deletion":
				deleting["new"] = true
			}
			lbDrainWorkers(st, nodes, deleting)
			lbDrainTargets(st, "p", nodes, map[string]kamaji.WorkerDrain{"old": w})
			if len(st.DrainTargets) != 0 {
				t.Fatalf("would wait for %s", tc)
			}
		})
	}
}
