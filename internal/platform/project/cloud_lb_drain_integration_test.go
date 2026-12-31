//go:build integration

package project

import (
	"context"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/lbgw"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// Admission asks before the controller's drain PUT: from the stored rows, it takes the declaration that lands
// meanwhile and then the pair's acknowledgment, within the caller's deadline.
func TestLBDrainWaitTakesALateDeclaration(t *testing.T) {
	ctx := t.Context()
	pgc, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("lb"), tcpostgres.WithUsername("u"), tcpostgres.WithPassword("p"), tcpostgres.BasicWaitStrategies())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(pgc) })
	dsn, _ := pgc.ConnectionString(ctx, "sslmode=disable")
	db, err := pgdoc.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close(context.Background()) })

	declared := drainState(t)
	id := declared.DrainTargets[0].DrainIdentity
	h, f, es, lb := lbApplyFixture(t)
	h.lbGW, h.cloud = lbgw.NewStore(db), cloud.NewRepo(db)
	ext := lbClusterExternalID(declared.ID)
	lb.NetworkRef = "net-1"
	for _, vm := range []string{"301", "302"} {
		f.set(vm, func(g *lbGuest) {
			fresh(g)
			g.role, g.holds = "BACKUP", vm == "302"
			if g.holds {
				g.role = "MASTER"
			}
		})
	}
	// The row as it is stored: under the cluster's own id, which the fixture's VMs do not have.
	stored := func() *cloud.CloudResource {
		t.Helper()
		c := *lb
		c.ID = ext[len("lb-"):]
		row := &cloud.CloudResource{ExternalID: ext, ServiceID: "svc", ProjectID: "p", Type: cloud.TypeLoadBalancer}
		if err := setLBRow(row, &c); err != nil {
			t.Fatal(err)
		}
		return row
	}
	apply := func(st *lbgw.State, nodes []string) {
		t.Helper()
		lb.Cluster = &lbCluster{ID: st.ID, applying: st} // each pass reads the row anew
		lb.LBSpec = lbClusterServiceSpec(pve.LBSpec{}, st.Services[0], lb.VIPs[0], nodes)
		if err := h.lbApplyPair(ctx, es, &Project{ID: "p1"}, &cloud.CloudResource{}, lb); err != nil {
			t.Fatal(err)
		}
	}
	early := *declared
	early.DrainTargets, early.DrainMembers, early.DrainEpoch = nil, nil, ""
	apply(&early, early.Nodes)
	if _, err := h.cloud.Insert(ctx, stored()); err != nil {
		t.Fatal(err)
	}
	if err := h.lbGW.PutState(ctx, &early); err != nil {
		t.Fatal(err)
	}
	cred := &lbgw.Credential{ID: declared.ID, ProjectID: "p", ComputeServiceID: "svc", NetworkID: "net-1"}
	wait := func(d time.Duration) chan bool {
		done := make(chan bool, 1)
		go func() {
			ctx, cancel := context.WithTimeout(ctx, d)
			defer cancel()
			done <- h.LBDrainWait(ctx, cred, id)
		}()
		return done
	}
	if <-wait(700 * time.Millisecond) {
		t.Fatal("confirmed a drain that nobody declared")
	}
	done := wait(20 * time.Second)
	select {
	case ok := <-done:
		t.Fatalf("answered %v before the first drain report", ok)
	case <-time.After(700 * time.Millisecond):
	}
	if err := h.lbGW.PutState(ctx, declared); err != nil {
		t.Fatal(err)
	}
	select {
	case ok := <-done:
		t.Fatalf("answered %v before the appliances did", ok)
	case <-time.After(700 * time.Millisecond):
	}
	apply(declared, declared.DrainMembers["web"])
	if lb.Cluster.DrainAck == "" {
		t.Fatalf("no acknowledgment of the pair: %s %q %+v", lb.Status, lb.StatusMessage, lb.Appliances)
	}
	row, err := h.cloud.FindByServiceIDAndExternalID(ctx, "svc", ext)
	if err != nil || row == nil {
		t.Fatalf("row: %v", err)
	}
	row.Data = stored().Data
	if _, err := h.cloud.Update(ctx, row); err != nil {
		t.Fatal(err)
	}
	if !<-done {
		t.Fatal("not confirmed after the late declaration and both appliances")
	}
}
