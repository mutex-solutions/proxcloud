package metal

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/ironic"
)

// Each checkpoint is atomic as in the store; the two checkpoints around
// AssignedNode are not. Model the IP release only on committed retirement.
type driftJournal struct {
	mu sync.Mutex
	deliveryJournal
	addressHeld bool
}

func (j *driftJournal) deliveryCheckpoint(ctx context.Context, id string, e DeliveryEvidence, actor, outcome string) (Receipt, bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	r, applied, err := j.deliveryJournal.deliveryCheckpoint(ctx, id, e, actor, outcome)
	if applied && r.State == Retired {
		j.addressHeld = false
	}
	return r, applied, err
}

type interruptedObservation struct {
	started, resume chan struct{}
	node            ironic.Node
	owner           string
}

func (f *interruptedObservation) AssignedNode(ctx context.Context, _ string) (ironic.Node, string, error) {
	close(f.started)
	select {
	case <-f.resume:
		return f.node, f.owner, nil
	case <-ctx.Done():
		return ironic.Node{}, "", ctx.Err()
	}
}

func driftCommand(rev int64) DeliveryRequest {
	in := deliveryCommand(RequestReturn, rev)
	in.Step = ReportDrift
	in.EvidenceRef = fmt.Sprintf("drift-%d", rev)
	return in
}

func TestDeliveryDriftRaces(t *testing.T) {
	for i := 0; i < 100; i++ {
		j := &driftJournal{deliveryJournal: deliveryJournal{phase: AwaitingBoot, state: HandoverVerified, rev: 4, receipts: map[int64]Receipt{}}, addressHeld: true}
		f := &interruptedObservation{started: make(chan struct{}), resume: make(chan struct{}), node: ironic.Node{UUID: testIronicRequest.NodeUUID, Name: "metal-m", Provision: "active", Power: "power on"}, owner: DeliveryInstance("lease", 8)}
		step := ConfirmDelivery
		wantHeld := DeliveryHeld
		if i%2 != 0 {
			j.phase, j.state = Isolated, Returning
			step = RetireDelivery
			wantHeld = ReturnHeld
			f.node.Provision, f.node.Power, f.owner = "manageable", "power off", ""
		}
		c := DeliveryController{j, "site", f}
		in := deliveryCommand(step, j.rev)
		report := driftCommand(j.rev)
		done := make(chan error, 1)
		go func() { _, _, err := c.Advance(t.Context(), "lease", in, "op"); done <- err }()
		<-f.started // the observed generation was valid before the remote read
		// Both orders are intentional: do not rely on scheduler luck. Simulate
		// a lost acknowledgement for half of the reports that win the race.
		if i%4 < 2 {
			j.afterSave = i%8 < 2
			r, _, err := c.Advance(t.Context(), "lease", report, "op")
			close(f.resume)
			stale := <-done
			if !errors.Is(stale, ErrConflict) || j.phase != wantHeld || j.state != Quarantined || !j.addressHeld || j.rev != 5 || len(j.receipts) != 1 {
				t.Fatalf("%d: stale %s changed a hold: %+v, %v", i, step, j, stale)
			}
			if !errors.Is(err, interrupted) && (err != nil || r.Delivery.Outcome != "operator_reported_drift") {
				t.Fatal(i, r, err)
			}
			// Same command after restart: original receipt, no second read or release.
			restarted := DeliveryController{j, "site", nil}
			r, created, err := restarted.Advance(t.Context(), "lease", report, "op")
			if err != nil || created || r.Revision != 5 || r.State != Quarantined || r.Delivery.Phase != wantHeld {
				t.Fatal(i, r, created, err)
			}
			// A fresh revision alone cannot resurrect the old isolation or boot proof.
			if _, _, err := restarted.Advance(t.Context(), "lease", deliveryCommand(step, 5), "op"); !errors.Is(err, ErrConflict) || !j.addressHeld {
				t.Fatal(i, "stale phase accepted", err)
			}
		} else {
			close(f.resume)
			if err := <-done; err != nil {
				t.Fatal(i, err)
			}
			if _, _, err := c.Advance(t.Context(), "lease", report, "op"); !errors.Is(err, ErrConflict) || j.rev != 5 {
				t.Fatal(i, "late report overwrote decision", err)
			}
			_, _, err := c.Advance(t.Context(), "lease", driftCommand(5), "op")
			if step == RetireDelivery {
				if !errors.Is(err, ErrConflict) || j.state != Retired || j.addressHeld {
					t.Fatal(i, "reopened retirement", err)
				}
			} else if err != nil || j.state != Quarantined || !j.addressHeld {
				t.Fatal(i, "could not freeze delivered lease", err)
			}
		}
	}
}

func TestDeliveryDriftRequiresManagedAssignment(t *testing.T) {
	for _, tc := range []struct {
		phase DeliveryPhase
		state State
		want  DeliveryPhase
	}{
		{"", HandoverVerified, ""}, {DeliveryRetired, Retired, ""}, {Delivered, Reserved, ""}, {AwaitingBoot, HandoverVerified, DeliveryHeld}, {Delivered, HandoverVerified, DeliveryHeld}, {DeliveryHeld, Quarantined, DeliveryHeld}, {ReturnHeld, Returning, ReturnHeld}, {Isolated, Quarantined, ReturnHeld},
	} {
		next, err := nextDelivery(tc.phase, tc.state, ReportDrift)
		if next != tc.want || (err == nil) != (tc.want != "") {
			t.Fatal(tc, next, err)
		}
	}
	in := driftCommand(4)
	in.Proof = deliveryCommand(PrepareHandoff, 4).Proof
	if err := in.validate("lease", "op"); !errors.Is(err, ErrInvalid) {
		t.Fatal("drift accepted delivery proof")
	}
	in.Proof = nil
	in.EvidenceRef = ""
	if err := in.validate("lease", "op"); !errors.Is(err, ErrInvalid) {
		t.Fatal("drift accepted without incident reference")
	}
}
