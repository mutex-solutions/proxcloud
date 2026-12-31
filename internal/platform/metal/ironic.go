package metal

import (
	"context"
	"errors"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/ironic"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

type IronicRequest struct {
	ProjectID   string `json:"project_id"`
	MachineID   string `json:"machine_id"`
	Generation  int64  `json:"generation"`
	Revision    int64  `json:"revision"`
	NodeUUID    string `json:"node_uuid"`
	EvidenceRef string `json:"evidence_ref"`
}

// Only bounded dispositions are persisted, not raw engine fields, history or errors.
type IronicEvidence struct {
	IronicRequest
	Site    string `json:"site"`
	Outcome string `json:"outcome"`
}

type nodeReader interface {
	Node(context.Context, string) (ironic.Node, error)
}
type reconciliationLedger interface {
	checkIronic(context.Context, string, IronicEvidence, string, bool) (Receipt, bool, error)
}

type IronicController struct {
	ledger reconciliationLedger
	site   string
	reader nodeReader
}

func NewIronicController(store *Store, site string, reader nodeReader) (*IronicController, error) {
	if store == nil || reader == nil || !validID(site) {
		return nil, ErrInvalid
	}
	return &IronicController{store, site, reader}, nil
}

// Reconcile never treats an engine observation as physical proof. A consistent
// record leaves the state alone; a discrepancy can only ADD a quarantine hold.
func (c *IronicController) Reconcile(ctx context.Context, id string, in IronicRequest, actor string) (Receipt, bool, error) {
	if !validID(id) || !validID(in.ProjectID) || !validID(in.MachineID) || !ironic.ValidUUID(in.NodeUUID) || !validID(in.EvidenceRef) || in.Generation < 1 || in.Revision < 1 || actor == "" {
		return Receipt{}, false, ErrInvalid
	}
	if err := pgdoc.RejectInheritedTransaction(ctx); err != nil {
		return Receipt{}, false, err
	}
	e := IronicEvidence{IronicRequest: in, Site: c.site}
	r, _, err := c.ledger.checkIronic(ctx, id, e, actor, false)
	if err != nil || r.Revision != 0 {
		return r, false, err
	}
	n, err := c.reader.Node(ctx, in.NodeUUID)
	if ctx.Err() != nil {
		return Receipt{}, false, ctx.Err()
	}
	e.Outcome = ironicOutcome(n, err, in)
	return c.ledger.checkIronic(ctx, id, e, actor, true)
}

func ironicOutcome(n ironic.Node, err error, in IronicRequest) string {
	switch {
	case err != nil:
		return "read_unavailable"
	case n.UUID != in.NodeUUID || n.Name != "metal-"+in.MachineID:
		return "node_mismatch"
	case n.Maintenance:
		return "maintenance"
	case n.Pending:
		return "transition_pending"
	case n.Provision != "manageable":
		return "not_manageable"
	case n.Power != "power off":
		return "not_recorded_off"
	default:
		return "engine_record_only"
	}
}

// Both passes use the same lock order as Advance. No lock spans an API call.
// An exact concurrent winner is replayed; unrelated changes discard this read.
func (s *Store) checkIronic(ctx context.Context, id string, e IronicEvidence, actor string, commit bool) (Receipt, bool, error) {
	var out Receipt
	var applied bool
	err := s.db.WithTx(ctx, func(ctx context.Context) error {
		status, err := s.lockProject(ctx, e.ProjectID)
		if err != nil {
			return err
		}
		tx, err := s.db.Tx(ctx)
		if err != nil {
			return err
		}
		l, err := lease(tx.QueryRow(ctx, leases+` WHERE id=$1 AND project_id=$2 FOR UPDATE`, id, e.ProjectID))
		if err != nil {
			return err
		}
		m, err := machine(tx.QueryRow(ctx, machines+` WHERE id=$1`, l.MachineID))
		if err != nil {
			return err
		}
		replay, err := ironicFence(status, l, m, e)
		if err != nil {
			return err
		}
		if replay {
			out, err = receipt(tx.QueryRow(ctx, receipts+` WHERE lease_id=$1 AND revision=$2`, id, e.Revision+1))
			if errors.Is(err, ErrNotFound) || err == nil && !matchesIronic(out, e) {
				return ErrConflict
			}
			return err
		}
		if err := beforeDelivery(ctx, tx, id); err != nil {
			return err
		}
		if !commit {
			return nil
		}
		state := ironicState(l.State, e.Outcome)
		out, err = receipt(tx.QueryRow(ctx, `INSERT INTO metal_receipts (lease_id,revision,state,action,evidence_ref,ironic,recorded_at,recorded_by)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8) RETURNING `+receiptColumns, id, l.Revision+1, state, ReconcileIronic, e.EvidenceRef, e, time.Now().UTC(), actor))
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE metal_leases SET assignment_state=$2,revision=$3 WHERE id=$1`, id, state, out.Revision)
		applied = err == nil
		return err
	})
	if err != nil {
		return Receipt{}, false, writeError(err)
	}
	return out, applied, nil
}

func ironicFence(status string, l Lease, m Machine, e IronicEvidence) (replay bool, err error) {
	if l.Mode != Dedicated || l.Generation != e.Generation || l.ProjectID != e.ProjectID || l.MachineID != e.MachineID || m.ID != e.MachineID || m.Identity.Site != e.Site {
		return false, ErrConflict
	}
	if e.Revision < l.Revision {
		return true, nil
	} // only matchesIronic can satisfy it
	if e.Revision != l.Revision || status != "ENABLED" {
		return false, ErrConflict
	}
	switch l.State {
	case Reserved, HandoverVerified, Returning, Quarantined:
		return false, nil
	default:
		return false, ErrConflict
	}
}

func ironicState(state State, outcome string) State {
	if outcome == "engine_record_only" {
		return state
	}
	return Quarantined
}

func matchesIronic(r Receipt, e IronicEvidence) bool {
	return r.Action == ReconcileIronic && r.EvidenceRef == e.EvidenceRef && r.Ironic != nil && r.Ironic.IronicRequest == e.IronicRequest && r.Ironic.Site == e.Site
}
