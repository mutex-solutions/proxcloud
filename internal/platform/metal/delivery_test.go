package metal

import (
	"context"
	"errors"
	"fmt"
	"github.com/mutex-solutions/proxcloud/internal/cloud/ironic"
	"testing"
)

type deliveryJournal struct {
	phase                 DeliveryPhase
	state                 State
	rev                   int64
	receipts              map[int64]Receipt
	beforeSave, afterSave bool
}

var interrupted = errors.New("interrupted")

func (j *deliveryJournal) deliveryCheckpoint(_ context.Context, _ string, e DeliveryEvidence, _ string, outcome string) (Receipt, bool, error) {
	if e.Revision < j.rev {
		r := j.receipts[e.Revision+1]
		if !sameDelivery(r, e) {
			return Receipt{}, false, ErrConflict
		}
		return r, false, nil
	}
	if e.Revision != j.rev {
		return Receipt{}, false, ErrConflict
	}
	next, err := nextDelivery(j.phase, j.state, e.Step)
	if err != nil {
		return Receipt{}, false, err
	}
	if outcome == "" {
		return Receipt{}, false, nil
	}
	if j.beforeSave {
		j.beforeSave = false
		return Receipt{}, false, interrupted
	}
	j.phase, j.state = deliveryResult(j.phase, next, j.state, e.Step, outcome)
	j.rev++
	e.Phase, e.Outcome = j.phase, outcome
	r := Receipt{Revision: j.rev, State: j.state, Action: "delivery_step", EvidenceRef: e.EvidenceRef, Delivery: &e}
	j.receipts[j.rev] = r
	if j.afterSave {
		j.afterSave = false
		return Receipt{}, false, interrupted
	}
	return r, true, nil
}

type assignedFake struct {
	n     ironic.Node
	owner string
	err   error
	calls int
	hook  func()
}

func (f *assignedFake) AssignedNode(context.Context, string) (ironic.Node, string, error) {
	f.calls++
	if f.hook != nil {
		f.hook()
	}
	return f.n, f.owner, f.err
}

func deliveryCommand(step DeliveryStep, rev int64) DeliveryRequest {
	i := testIronicRequest
	i.Revision = rev
	i.EvidenceRef = fmt.Sprintf("op-%d", rev)
	p := &DeliveryProof{Identity: Identity{Site: "site", Serial: "machine", SystemID: "system", DiskSerials: []string{"one", "two"}, DataMAC: "02:00:00:00:00:05", Switch: "sw", SwitchPort: "pt", WireVLAN: 8, ProxmoxNode: "node"}, PowerOffRef: "independent-off", IsolationRef: "old-path-gone", WirePolicyRef: "checked-wire"}
	switch step {
	case RequestReturn:
		p = nil
	case ConfirmDelivery:
		p.PowerOffRef, p.IsolationRef = "", ""
		p.BootAccessRef = "boot-and-access"
		p.IP = "10.1.0.2"
		p.Gateway = "10.1.0.1"
	case RetireDelivery:
		p.BaselineRef = "hardware-baseline"
		p.SanitizationRefs = map[string]string{"one": "whole-one", "two": "whole-two"}
	}
	return DeliveryRequest{IronicRequest: i, Step: step, Proof: p}
}

func TestDeliveryInterruptedLifecycle(t *testing.T) {
	ctx := context.Background()
	j := &deliveryJournal{state: HandoverVerified, rev: 3, receipts: map[int64]Receipt{}}
	f := &assignedFake{n: ironic.Node{UUID: testIronicRequest.NodeUUID, Name: "metal-m", Provision: "active", Power: "power off"}, owner: DeliveryInstance("lease", 8)}
	for _, step := range []DeliveryStep{PrepareHandoff, ConfirmDelivery, RequestReturn, ConfirmIsolation, RetireDelivery} {
		t.Run(string(step), func(t *testing.T) {
			switch step {
			case ConfirmDelivery:
				f.n.Power = "power on"
			case ConfirmIsolation:
				f.n.Power = "power off"
			case RetireDelivery:
				f.n.Provision = "manageable"
				f.owner = ""
			}
			in := deliveryCommand(step, j.rev)
			prior := j.rev
			calls := f.calls
			// Restart both before commit and after a successful commit whose reply
			// was lost. Only the journal and external node record survive restart.
			run := func() (Receipt, bool, error) {
				c := DeliveryController{j, "site", f}
				return c.Advance(ctx, "lease", in, "operator")
			}
			j.beforeSave = true
			if _, _, err := run(); !errors.Is(err, interrupted) || j.rev != prior {
				t.Fatalf("precommit %v, rev %d", err, j.rev)
			}
			j.afterSave = true
			if _, _, err := run(); !errors.Is(err, interrupted) || j.rev != prior+1 {
				t.Fatal("lost response")
			}
			reads := f.calls
			r, created, err := run()
			if err != nil || created || r.Revision != prior+1 || reads != f.calls {
				t.Fatalf("replayed read: %v %v %+v", err, created, r)
			}
			if step == RequestReturn && f.calls != calls {
				t.Fatal("engine required for return")
			}
			if step != RetireDelivery && j.state == Retired {
				t.Fatal("early retirement")
			}
		})
	}
	if j.phase != DeliveryRetired || j.state != Retired || len(j.receipts) != 5 {
		t.Fatal(j.phase, j.state, len(j.receipts))
	}
}

func TestDeliveryFailsClosed(t *testing.T) {
	in := deliveryCommand(ConfirmIsolation, 3)
	e := DeliveryEvidence{DeliveryRequest: in, InstanceUUID: DeliveryInstance("lease", 8), Site: "site"}
	base := ironic.Node{UUID: in.NodeUUID, Name: "metal-m", Power: "power off", Provision: "active"}
	if deliveryObservation(e, base, e.InstanceUUID, nil) != "verified" {
		t.Fatal("control")
	}
	for _, tc := range []struct {
		name   string
		change func(*ironic.Node)
		owner  string
		err    error
	}{{"foreign assignment", func(*ironic.Node) {}, DeliveryInstance("lease", 7), nil}, {"foreign node", func(n *ironic.Node) { n.UUID = "other" }, e.InstanceUUID, nil}, {"wrong machine", func(n *ironic.Node) { n.Name = "metal-other" }, e.InstanceUUID, nil}, {"power", func(n *ironic.Node) { n.Power = "power on" }, e.InstanceUUID, nil}, {"failed deployment", func(n *ironic.Node) { n.Provision = "deploy failed" }, e.InstanceUUID, nil}, {"pending", func(n *ironic.Node) { n.Pending = true }, e.InstanceUUID, nil}, {"maintenance", func(n *ironic.Node) { n.Maintenance = true }, e.InstanceUUID, nil}, {"unavailable", func(*ironic.Node) {}, e.InstanceUUID, ironic.ErrRead}} {
		n := base
		tc.change(&n)
		out := deliveryObservation(e, n, tc.owner, tc.err)
		ph, state := deliveryResult(ReturnHeld, Isolated, Returning, ConfirmIsolation, out)
		if ph != ReturnHeld || state != Quarantined {
			t.Fatal(tc.name, ph, state)
		}
	}
	for _, change := range []func(*DeliveryRequest){func(r *DeliveryRequest) { delete(r.Proof.SanitizationRefs, "two") }, func(r *DeliveryRequest) { r.Proof.SanitizationRefs["extra"] = "ref" }, func(r *DeliveryRequest) { r.Proof.BaselineRef = "" }, func(r *DeliveryRequest) { r.Proof.PowerOffRef = "" }, func(r *DeliveryRequest) { r.Proof.IsolationRef = "" }, func(r *DeliveryRequest) { r.Proof.WirePolicyRef = "" }} {
		r := deliveryCommand(RetireDelivery, 9)
		change(&r)
		if err := r.validate("lease", "op"); err == nil {
			t.Fatal("retirement without full proof")
		}
	}
	if _, err := nextDelivery(ReturnHeld, Returning, RetireDelivery); err == nil {
		t.Fatal("skipped isolation")
	}
	if _, err := nextDelivery(DeliveryRetired, Retired, PrepareHandoff); err == nil {
		t.Fatal("reuse")
	}
	r := Receipt{Action: ReconcileIronic, Ironic: &IronicEvidence{IronicRequest: in.IronicRequest, Site: "site", Outcome: "engine_record_only"}}
	if !managedNode(r, e) {
		t.Fatal("missing managed mapping")
	}
	r.Ironic.NodeUUID = "other"
	if managedNode(r, e) {
		t.Fatal("caller selected unmanaged target")
	}
}

func TestDeliveryConcurrentReturnWins(t *testing.T) {
	j := &deliveryJournal{phase: AwaitingBoot, state: HandoverVerified, rev: 4, receipts: map[int64]Receipt{}}
	f := &assignedFake{n: ironic.Node{UUID: testIronicRequest.NodeUUID, Name: "metal-m", Power: "power on", Provision: "active"}, owner: DeliveryInstance("lease", 8)}
	c := DeliveryController{j, "site", f}
	ctx := context.Background()
	f.hook = func() {
		if _, _, err := c.Advance(ctx, "lease", deliveryCommand(RequestReturn, 4), "operator"); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := c.Advance(ctx, "lease", deliveryCommand(ConfirmDelivery, 4), "operator"); !errors.Is(err, ErrConflict) || j.phase != ReturnHeld || len(j.receipts) != 1 {
		t.Fatal("stale delivery overwrote return", err, j.phase)
	}
}
