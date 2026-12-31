package metal

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestWorkerIntentClusterGuard(t *testing.T) {
	for _, tt := range []struct{ project, uid string }{{"p", "uid"}, {"p", "other"}, {"other", "uid"}, {"p", ""}} {
		err := workerClusterGuard("p", "uid", tt.project, tt.uid, nil)
		var he *httpx.HTTPError
		if !errors.As(err, &he) || he.Status != 409 {
			t.Errorf("held %+v: %v", tt, err)
		}
	}
	if err := workerClusterGuard("", "", "p", "", pgx.ErrNoRows); err != nil {
		t.Fatal(err)
	}
	err := errors.New("ledger offline")
	if got := workerClusterGuard("", "", "p", "", err); got != err {
		t.Fatal(got)
	}
}

func TestWorkerIntentCancelExactGeneration(t *testing.T) {
	r := WorkerIntentRequest{WorkerCheck: WorkerCheck{ProjectID: "p", ClusterRowID: "row", Generation: 3, Revision: 4}, ApplicationUID: "app1", RequestID: "intent1"}
	l := Lease{Mode: Dedicated, ID: "l", Reservation: Reservation{ProjectID: "p", MachineID: "m"}, Generation: 3, Revision: 5, State: HandoverVerified}
	h := WorkerIntent{WorkerIntentRequest: r, MachineID: "m", LeaseID: "l"}
	in := CancelWorkerIntent{WorkerIntentRequest: r, NeverJoinedRef: "independent-1", NoAccessRef: "independent-2"}
	if err := checkWorkerCancellation(l, h, in, false); err != nil {
		t.Fatal(err)
	}
	for _, alter := range []func(*Lease, *WorkerIntent, *CancelWorkerIntent){func(l *Lease, _ *WorkerIntent, _ *CancelWorkerIntent) { l.Revision++ }, func(l *Lease, _ *WorkerIntent, _ *CancelWorkerIntent) { l.State = Returning }, func(l *Lease, _ *WorkerIntent, _ *CancelWorkerIntent) { l.Generation++ }, func(_ *Lease, h *WorkerIntent, _ *CancelWorkerIntent) { h.MachineID = "other" }, func(_ *Lease, _ *WorkerIntent, i *CancelWorkerIntent) { i.RequestID = "later" }, func(_ *Lease, _ *WorkerIntent, i *CancelWorkerIntent) { i.ApplicationUID = "new-app" }, func(_ *Lease, _ *WorkerIntent, i *CancelWorkerIntent) { i.ClusterRowID = "reused" }} {
		l, h, i := l, h, in
		alter(&l, &h, &i)
		if err := checkWorkerCancellation(l, h, i, false); !errors.Is(err, ErrConflict) {
			t.Fatal("stale cancel passed")
		}
	}
	// An authorized return came after the hold and must not keep it for ever.
	back := l
	back.Revision, back.State = 7, Returning
	if err := checkWorkerCancellation(back, h, in, true); err != nil {
		t.Fatal("cancellation after the authorized return", err)
	}
	if err := checkWorkerCancellation(back, h, in, false); !errors.Is(err, ErrConflict) {
		t.Fatal("cancellation without a return", err)
	}
	h.Cancellation = &WorkerCancellation{CancelWorkerIntent: in}
	l.Revision++
	if err := checkWorkerCancellation(l, h, in, false); err != nil {
		t.Fatal("exact replay", err)
	}
	in.NoAccessRef = "different"
	if err := checkWorkerCancellation(l, h, in, false); !errors.Is(err, ErrConflict) {
		t.Fatal("changed retry", err)
	}
}
