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
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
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
	if waitForDrain(t.Context(), wrong, time.Millisecond, read) {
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
