package metal

import (
	"context"
	"errors"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/ironic"
)

var testIronicRequest = IronicRequest{ProjectID: "p", MachineID: "m", Generation: 8, Revision: 3, NodeUUID: "00000000-0000-4000-8000-000000000001", EvidenceRef: "case3"}

func TestIronicDispositionNeverAuthorizesAction(t *testing.T) {
	i := testIronicRequest
	for _, tc := range []struct {
		label  string
		change func(*ironic.Node)
		err    error
		want   string
	}{
		{"match", func(*ironic.Node) {}, nil, "engine_record_only"},
		{"transport", func(*ironic.Node) {}, errors.New("private upstream detail"), "read_unavailable"},
		{"uuid", func(n *ironic.Node) { n.UUID = "other" }, nil, "node_mismatch"},
		{"name", func(n *ironic.Node) { n.Name = "other" }, nil, "node_mismatch"},
		{"maintenance", func(n *ironic.Node) { n.Maintenance = true }, nil, "maintenance"},
		{"pending", func(n *ironic.Node) { n.Pending = true }, nil, "transition_pending"},
		{"active", func(n *ironic.Node) { n.Provision = "active" }, nil, "not_manageable"},
		{"failed", func(n *ironic.Node) { n.Provision = "deploy failed" }, nil, "not_manageable"},
		{"on", func(n *ironic.Node) { n.Power = "power on" }, nil, "not_recorded_off"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			n := ironic.Node{UUID: i.NodeUUID, Name: "metal-m", Provision: "manageable", Power: "power off"}
			tc.change(&n)
			out := ironicOutcome(n, tc.err, i)
			if out != tc.want {
				t.Fatal(out)
			}
			for _, s := range []State{Reserved, HandoverVerified, Returning, Quarantined} {
				want := Quarantined
				if tc.label == "match" {
					want = s
				}
				if got := ironicState(s, out); got != want {
					t.Fatalf("%s -> %s", s, got)
				}
			}
		})
	}
}

func TestIronicAssignmentFence(t *testing.T) {
	e := IronicEvidence{IronicRequest: testIronicRequest, Site: "site"}
	l := Lease{Mode: Dedicated, Reservation: Reservation{ProjectID: "p", MachineID: "m"}, Generation: 8, Revision: 3, State: Reserved}
	m := Machine{ID: "m", Enrollment: Enrollment{Identity: Identity{Site: "site"}}}
	for _, tc := range []struct {
		change     func(*IronicEvidence)
		replay, ok bool
	}{
		{func(*IronicEvidence) {}, false, true}, {func(e *IronicEvidence) { e.Revision-- }, true, true},
		{func(e *IronicEvidence) { e.Generation--; e.Revision-- }, false, false}, {func(e *IronicEvidence) { e.Site = "next" }, false, false},
		{func(e *IronicEvidence) { e.MachineID = "other" }, false, false}, {func(e *IronicEvidence) { e.ProjectID = "other" }, false, false}, {func(e *IronicEvidence) { e.Revision++ }, false, false},
	} {
		v := e
		tc.change(&v)
		replay, err := ironicFence("ENABLED", l, m, v)
		if replay != tc.replay || (err == nil) != tc.ok {
			t.Fatalf("%+v: replay=%v err=%v", v, replay, err)
		}
	}
	if _, err := ironicFence("DISABLED", l, m, e); err == nil {
		t.Fatal("disabled")
	}
	l.State = Retired
	if _, err := ironicFence("ENABLED", l, m, e); err == nil {
		t.Fatal("retired")
	}
	r := Receipt{Action: ReconcileIronic, EvidenceRef: e.EvidenceRef, Ironic: &e}
	if !matchesIronic(r, e) {
		t.Fatal("exact replay")
	}
	for _, change := range []func(*IronicEvidence){func(v *IronicEvidence) { v.EvidenceRef = "another" }, func(v *IronicEvidence) { v.NodeUUID = "another" }, func(v *IronicEvidence) { v.Site = "another" }, func(v *IronicEvidence) { v.Revision++ }} {
		v := e
		change(&v)
		if matchesIronic(r, v) {
			t.Fatal("mixed receipts")
		}
	}
}

type fakeLedger func(IronicEvidence, bool) (Receipt, bool, error)

func (f fakeLedger) checkIronic(_ context.Context, _ string, e IronicEvidence, _ string, b bool) (Receipt, bool, error) {
	return f(e, b)
}

type fakeNodeReader func(string) (ironic.Node, error)

func (f fakeNodeReader) Node(_ context.Context, id string) (ironic.Node, error) { return f(id) }

func TestIronicControllerReplayAndChangedAssignment(t *testing.T) {
	for _, mode := range []string{"replay", "stale-before", "stale-after", "commit", "invalid"} {
		t.Run(mode, func(t *testing.T) {
			calls, checks := 0, 0
			c := IronicController{site: "site", reader: fakeNodeReader(func(id string) (ironic.Node, error) {
				calls++
				if checks != 1 || id != testIronicRequest.NodeUUID {
					t.Fatal("missing preflight")
				}
				return ironic.Node{}, ironic.ErrRead
			}), ledger: fakeLedger(func(e IronicEvidence, commit bool) (Receipt, bool, error) {
				checks++
				if e.Site != "site" || e.IronicRequest != testIronicRequest {
					t.Fatal("wrong command")
				}
				if !commit {
					switch mode {
					case "replay":
						return Receipt{Revision: 4}, false, nil
					case "stale-before":
						return Receipt{}, false, ErrConflict
					}
					return Receipt{}, false, nil
				}
				if calls != 1 || e.Outcome != "read_unavailable" {
					t.Fatal("missing observation")
				}
				if mode == "stale-after" {
					return Receipt{}, false, ErrConflict
				}
				return Receipt{State: Quarantined}, true, nil
			})}
			i := testIronicRequest
			if mode == "invalid" {
				i.NodeUUID = "../other"
			}
			r, created, err := c.Reconcile(context.Background(), "lease", i, "operator")
			switch mode {
			case "invalid":
				if !errors.Is(err, ErrInvalid) || checks != 0 || calls != 0 {
					t.Fatal("invalid")
				}
			case "replay":
				if err != nil || created || r.Revision != 4 || calls != 0 || checks != 1 {
					t.Fatal("replayed read")
				}
			case "stale-before":
				if !errors.Is(err, ErrConflict) || calls != 0 || checks != 1 {
					t.Fatal("read on stale preflight")
				}
			case "stale-after":
				if !errors.Is(err, ErrConflict) || created || checks != 2 {
					t.Fatal("committed across race")
				}
			case "commit":
				if err != nil || !created || r.State != Quarantined || checks != 2 {
					t.Fatal("missing quarantine receipt")
				}
			}
		})
	}
}
