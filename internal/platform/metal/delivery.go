package metal

import (
	"context"
	"strconv"

	"github.com/google/uuid"
	"github.com/mutex-solutions/proxcloud/internal/cloud/ironic"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

type DeliveryStep string

const (
	PrepareHandoff   DeliveryStep = "prepare_handoff"
	ConfirmDelivery  DeliveryStep = "confirm_delivery"
	ReportDrift      DeliveryStep = "report_drift"
	RequestReturn    DeliveryStep = "request_return"
	ConfirmIsolation DeliveryStep = "confirm_isolation"
	RetireDelivery   DeliveryStep = "retire_delivery"
	// RestoreDelivery takes a delivered rental out of the quarantine of a port fault. Only Maintainer.Restore records it.
	RestoreDelivery DeliveryStep = "restore_delivery"
	// ReturnToStock ends a rental. Only the machine job records it.
	ReturnToStock DeliveryStep = "return_to_stock"
	// WriteOff ends a rental whose machine never comes back to stock. Only RetireMachine records it.
	WriteOff DeliveryStep = "write_off"
)

type DeliveryPhase string

const (
	AwaitingBoot     DeliveryPhase = "awaiting_boot_proof"
	Delivered        DeliveryPhase = "delivered"
	ReturnHeld       DeliveryPhase = "return_held"
	Isolated         DeliveryPhase = "isolated"
	DeliveryHeld     DeliveryPhase = "quarantined"
	DeliveryRetired  DeliveryPhase = "permanently_retired"
	DeliveryReturned DeliveryPhase = "returned"
)

// These are independent operator evidence references, not engine assertions.
// In a rental they name what the machine job read back itself.
type DeliveryProof struct {
	Identity         Identity          `json:"identity"`
	PowerOffRef      string            `json:"power_off_ref,omitempty"`
	IsolationRef     string            `json:"isolation_ref,omitempty"`
	WirePolicyRef    string            `json:"wire_policy_ref,omitempty"`
	BootAccessRef    string            `json:"boot_access_ref,omitempty"`
	IP               string            `json:"ip,omitempty"`
	Gateway          string            `json:"gateway,omitempty"`
	BaselineRef      string            `json:"baseline_ref,omitempty"`
	SanitizationRefs map[string]string `json:"sanitization_refs,omitempty"`
}

type DeliveryRequest struct {
	IronicRequest
	Step  DeliveryStep   `json:"step"`
	Proof *DeliveryProof `json:"proof,omitempty"`
}

type DeliveryEvidence struct {
	DeliveryRequest
	Site         string        `json:"site"`
	InstanceUUID string        `json:"instance_uuid"`
	Phase        DeliveryPhase `json:"phase"`
	Outcome      string        `json:"outcome"`
}

// Stable correlation ID, not a secret. Enrollment must provision this value
// as instance_uuid; the controller never claims an arbitrary unassigned node.
func DeliveryInstance(id string, generation int64) string {
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte("urn:proxcloud:metal:"+id+":"+strconv.FormatInt(generation, 10))).String()
}

func (in *DeliveryRequest) validate(id, actor string) error {
	if !validID(id) || !validID(in.ProjectID) || !validID(in.MachineID) || !ironic.ValidUUID(in.NodeUUID) || !validID(in.EvidenceRef) || in.Generation < 1 || in.Revision < 1 || actor == "" {
		return ErrInvalid
	}
	p := in.Proof
	if in.Step == RequestReturn || in.Step == ReportDrift {
		if p != nil {
			return ErrInvalid
		}
		return nil
	}
	if p == nil {
		return ErrInvalid
	}
	canonical, err := p.Identity.canonical()
	if err != nil {
		return err
	}
	copy := *p
	copy.Identity = canonical
	in.Proof = &copy
	for _, ref := range []string{p.PowerOffRef, p.IsolationRef, p.WirePolicyRef, p.BootAccessRef, p.BaselineRef} {
		if ref != "" && !validID(ref) {
			return ErrInvalid
		}
	}
	if in.Step != RetireDelivery && p.SanitizationRefs != nil {
		return ErrInvalid
	}
	switch in.Step {
	case PrepareHandoff, ConfirmIsolation:
		if p.PowerOffRef == "" || p.IsolationRef == "" || p.WirePolicyRef == "" || p.BootAccessRef != "" || p.BaselineRef != "" || p.IP != "" || p.Gateway != "" {
			return ErrInvalid
		}
	case ConfirmDelivery:
		if p.BootAccessRef == "" || p.WirePolicyRef == "" || p.IP == "" || p.Gateway == "" || p.PowerOffRef != "" || p.IsolationRef != "" || p.BaselineRef != "" {
			return ErrInvalid
		}
	case RetireDelivery:
		if p.BaselineRef == "" || p.PowerOffRef == "" || p.IsolationRef == "" || p.WirePolicyRef == "" || p.BootAccessRef != "" || p.IP != "" || p.Gateway != "" || len(p.SanitizationRefs) != len(canonical.DiskSerials) {
			return ErrInvalid
		}
		for _, serial := range canonical.DiskSerials {
			if !validID(p.SanitizationRefs[serial]) {
				return ErrInvalid
			}
		}
	default:
		return ErrInvalid
	}
	return nil
}

func nextDelivery(phase DeliveryPhase, lease State, step DeliveryStep) (DeliveryPhase, error) {
	switch step {
	case PrepareHandoff:
		if phase == "" && lease == HandoverVerified {
			return AwaitingBoot, nil
		}
	case ConfirmDelivery:
		if phase == AwaitingBoot && lease == HandoverVerified {
			return Delivered, nil
		}
	case ReportDrift:
		// A report can only freeze an adopted assignment. It cannot adopt a
		// machine, accept a return, or authorize retiring on earlier evidence.
		if (phase == AwaitingBoot || phase == Delivered) && lease == HandoverVerified || phase == DeliveryHeld && lease == Quarantined {
			return DeliveryHeld, nil
		}
		if (phase == ReturnHeld || phase == Isolated) && (lease == Returning || lease == Quarantined) {
			return ReturnHeld, nil
		}
	case RequestReturn:
		if (phase == AwaitingBoot || phase == Delivered) && lease == HandoverVerified || phase == DeliveryHeld && lease == Quarantined {
			return ReturnHeld, nil
		}
	case RestoreDelivery:
		if phase == DeliveryHeld && lease == Quarantined {
			return Delivered, nil
		}
	case ConfirmIsolation:
		if phase == ReturnHeld && (lease == Returning || lease == Quarantined) {
			return Isolated, nil
		}
	case RetireDelivery:
		if phase == Isolated && (lease == Returning || lease == Quarantined) {
			return DeliveryRetired, nil
		}
	}
	return "", ErrConflict
}

// nextRental is nextDelivery for a rental, which has no offline handover by an
// operator before it: the machine job starts from the reservation.
func nextRental(phase DeliveryPhase, lease State, step DeliveryStep) (DeliveryPhase, error) {
	if phase != "" {
		return nextDelivery(phase, lease, step)
	}
	if lease == Reserved {
		switch step {
		case PrepareHandoff:
			return AwaitingBoot, nil
		case ReportDrift:
			return DeliveryHeld, nil
		case RequestReturn:
			return ReturnHeld, nil
		}
	}
	return "", ErrConflict
}

// Preserve the authorized return and its last verified checkpoint on failure.
// A retry needs a fresh proof and revision, not a second authorization.
func deliveryResult(previous, next DeliveryPhase, state State, step DeliveryStep, outcome string) (DeliveryPhase, State) {
	if step == ReportDrift {
		return next, Quarantined // never a verified physical observation
	}
	if outcome != "verified" && outcome != "return_authorized" {
		if previous == ReturnHeld || previous == Isolated {
			return previous, Quarantined
		}
		return DeliveryHeld, Quarantined
	}
	switch step {
	case RequestReturn, ConfirmIsolation:
		return next, Returning
	case RetireDelivery:
		return next, Retired
	}
	return next, state
}

type assignedReader interface {
	AssignedNode(context.Context, string) (ironic.Node, string, error)
}
type deliveryLedger interface {
	deliveryCheckpoint(context.Context, string, DeliveryEvidence, string, string) (Receipt, bool, error)
}
type DeliveryController struct {
	store  deliveryLedger
	site   string
	reader assignedReader
}

func NewDeliveryController(s *Store, site string, r assignedReader) (*DeliveryController, error) {
	if s == nil || !validID(site) || r == nil {
		return nil, ErrInvalid
	}
	return &DeliveryController{s, site, r}, nil
}

func (c *DeliveryController) Advance(ctx context.Context, id string, in DeliveryRequest, actor string) (Receipt, bool, error) {
	if err := in.validate(id, actor); err != nil {
		return Receipt{}, false, err
	}
	if err := pgdoc.RejectInheritedTransaction(ctx); err != nil {
		return Receipt{}, false, err
	}
	e := DeliveryEvidence{DeliveryRequest: in, Site: c.site, InstanceUUID: DeliveryInstance(id, in.Generation)}
	// Neither a return authorization nor a drift report needs a reachable engine.
	switch in.Step {
	case ReportDrift:
		return c.store.deliveryCheckpoint(ctx, id, e, actor, "operator_reported_drift")
	case RequestReturn:
		return c.store.deliveryCheckpoint(ctx, id, e, actor, "return_authorized")
	}
	r, _, err := c.store.deliveryCheckpoint(ctx, id, e, actor, "")
	if err != nil || r.Revision != 0 {
		return r, false, err
	}
	n, owner, err := c.reader.AssignedNode(ctx, in.NodeUUID)
	if ctx.Err() != nil {
		return Receipt{}, false, ctx.Err()
	}
	return c.store.deliveryCheckpoint(ctx, id, e, actor, deliveryObservation(e, n, owner, err))
}

func deliveryObservation(e DeliveryEvidence, n ironic.Node, owner string, err error) string {
	switch {
	case err != nil:
		return "read_unavailable"
	case n.UUID != e.NodeUUID || n.Name != "metal-"+e.MachineID:
		return "node_mismatch"
	case n.Maintenance || n.Pending:
		return "engine_busy_or_maintenance"
	case e.Step == RetireDelivery:
		if owner != "" || n.Provision != "manageable" || n.Power != "power off" {
			return "retirement_not_verified"
		}
	case owner != e.InstanceUUID || n.Provision != "active":
		return "assignment_mismatch"
	case e.Step == ConfirmDelivery && n.Power != "power on" || e.Step != ConfirmDelivery && n.Power != "power off":
		return "power_record_mismatch"
	}
	return "verified"
}
