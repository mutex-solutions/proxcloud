package metal_test

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// A hold that became a binding cannot be cancelled, keeps every change of the cluster and the isolation of the machine
// away until it is released, and lets through the one writer that names it.
func TestWorkerBindingStates(t *testing.T) {
	ctx, db, s, l, in, c, hold := plannedWorker(t)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	conflict := workerConflict
	change := func() error { return s.GuardWorkerRelease(ctx, "k8s", "p", "c", "app") }
	writer := func(request string) error { return s.GuardWorkerBinding(ctx, "k8s", "p", "c", "app", request) }
	chart := func() error { return s.GuardWorkerChartUpgrade(ctx, "k8s", "p", "c", "app") }
	pause := func(uid string) error { return s.GuardWorkerPause(ctx, "k8s", "p", "c", uid) }
	if !conflict(change()) || !conflict(writer("w")) || chart() != nil || pause("app") != nil {
		t.Fatal("planning hold:", change(), writer("w"), chart(), pause("app"))
	}
	if _, err := s.BoundWorker(ctx, "k8s", "c"); !errors.Is(err, metal.ErrNotFound) {
		t.Fatal("a planning hold is a binding", err)
	}

	endpoint := netip.MustParseAddr("192.0.2.5")
	if _, err := s.BeginWorkerBinding(ctx, hold, c, 4, endpoint, "operator"); err == nil {
		t.Fatal("bound with the revision of before the hold")
	}
	other := c
	other.Binding.IP = "10.1.2.10"
	if _, err := s.BeginWorkerBinding(ctx, hold, other, 5, endpoint, "operator"); !conflict(err) {
		t.Fatal("bound another address", err)
	}
	if _, err := s.BeginWorkerBinding(ctx, hold, c, 5, endpoint, "operator"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BeginWorkerBinding(ctx, hold, c, 6, endpoint, "operator"); err != nil {
		t.Fatal("a repeated bind", err)
	}
	if _, err := s.BeginWorkerBinding(ctx, hold, c, 6, netip.MustParseAddr("192.0.2.6"), "operator"); !conflict(err) {
		t.Fatal("moved to another API address", err)
	}
	if now, err := s.Lease(ctx, l.ID); err != nil || now.Revision != 6 {
		t.Fatal("the binding is one revision:", now.Revision, err)
	}
	bound, err := s.BoundWorker(ctx, "k8s", "c")
	if err != nil || bound.State != metal.WorkerJoining || bound.NodeName != metal.WorkerNodeName(l.ID) || !strings.HasPrefix(bound.NodeName, "metal-") || bound.Endpoint != "192.0.2.5" || bound.ProjectID != "p" {
		t.Fatalf("%+v %v", bound, err)
	}
	cancel := metal.CancelWorkerIntent{WorkerIntentRequest: in, NeverJoinedRef: "OPS-3", NoAccessRef: "OPS-4"}
	for _, state := range []metal.WorkerState{metal.WorkerJoining, metal.WorkerActive, metal.WorkerLeaving} {
		exec(`UPDATE metal_worker_intents SET state=$1`, state)
		if !conflict(change()) || !conflict(chart()) || !conflict(writer("other")) || (writer("w") == nil) != (state == metal.WorkerJoining) {
			t.Fatal(state, change(), chart(), writer("other"), writer("w"))
		}
		if pause("app") != nil || !conflict(pause("other")) || !conflict(pause("")) {
			t.Fatal(state, "pause of the autoscaler:", pause("app"), pause("other"), pause(""))
		}
		if _, _, err := s.CancelWorkerIntent(ctx, l.ID, cancel, "operator"); !conflict(err) {
			t.Fatal(state, "cancelled", err)
		}
		if got, err := s.BoundWorkerForLease(ctx, l.ID); err != nil || got.State != state {
			t.Fatal(state, got.State, err)
		}
	}
	exec(`UPDATE metal_worker_intents SET state='released'`)
	if change() != nil || !conflict(writer("w")) {
		t.Fatal("released:", change(), writer("w"))
	}
	if _, err := s.BoundWorkerForLease(ctx, l.ID); !errors.Is(err, metal.ErrNotFound) {
		t.Fatal(err)
	}
	// The lease and the cluster are free for the next hold.
	in.Revision, in.RequestID = 6, "w2"
	recordWorker(t, ctx, s, l, in, c)
}

func workerConflict(err error) bool {
	var he *httpx.HTTPError
	return errors.Is(err, metal.ErrConflict) || errors.As(err, &he) && he.Status == http.StatusConflict
}

// plannedWorker is a delivered lease at revision 5 with a planning hold "w" for the cluster k8s/c.
func plannedWorker(t *testing.T) (context.Context, *pgdoc.DB, *metal.Store, metal.Lease, metal.WorkerIntentRequest, metal.WorkerCandidate, metal.WorkerIntent) {
	t.Helper()
	ctx, db, s, _, _ := metalFixture(t)
	metalProject(t, ctx, db, "p")
	m := metalEnroll(t, ctx, s, 1)
	l, _, err := s.Reserve(ctx, metal.Reservation{ProjectID: "p", MachineID: m.ID, RequestID: "req", ApprovalRef: "ok"}, "operator")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.BindNetwork(ctx, l.ID, metal.NetworkRequest{ProjectID: "p", Generation: l.Generation, Revision: l.Revision, ServiceID: "pve", VNet: "v1", CIDR: "10.1.2.0/24", IP: "10.1.2.9"}, "10.1.2.1", "operator", func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE metal_leases SET assignment_state='offline_handover_verified',revision=4 WHERE id=$1`, l.ID)
	exec(`INSERT INTO metal_deliveries VALUES ($1,'site','node',$2,'delivered')`, l.ID, metal.DeliveryInstance(l.ID, l.Generation))
	exec(`INSERT INTO metal_gpu_inventories(machine_id,card_count,evidence_ref,receipt) VALUES ($1,0,'none','{"data":{"cards":[]}}')`, m.ID)

	in := metal.WorkerIntentRequest{WorkerCheck: metal.WorkerCheck{ProjectID: "p", ClusterRowID: "row", Generation: l.Generation, Revision: 4}, ApplicationUID: "app", RequestID: "w"}
	c, err := s.WorkerCandidate(ctx, l.ID, "site", in.WorkerCheck)
	if err != nil {
		t.Fatal(err)
	}
	return ctx, db, s, l, in, c, recordWorker(t, ctx, s, l, in, c)
}

func recordWorker(t *testing.T, ctx context.Context, s *metal.Store, l metal.Lease, in metal.WorkerIntentRequest, c metal.WorkerCandidate) metal.WorkerIntent {
	t.Helper()
	hold, created, err := s.RecordWorkerIntent(ctx, l.ID, in, c, metal.WorkerReport{LeaseID: l.ID, Generation: l.Generation, Revision: in.Revision, ClusterRowID: "row", ApplicationUID: "app", VMWorkersAtMaximum: 14}, "k8s", "c", "operator", func(context.Context) error { return nil })
	if err != nil || !created || hold.State != metal.WorkerPlanned {
		t.Fatalf("%+v %t %v", hold, created, err)
	}
	return hold
}
