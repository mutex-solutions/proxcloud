package metal

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/ironic"
)

// After the loss of the engine's database, or of the portal's: the engine gets back its record of a running rental, and
// until the records agree no other request leaves for the site.
const (
	adopting        = "adopt_"
	stepAdoptRecord = adopting + "record"
	stepAdoptManage = adopting + "manage"
	stepAdoptTake   = adopting + "take_over"
	stepAdoptFail   = "adoption_ends"
	stepAdopted     = "adopted"
	stepAdoptFailed = "adoption_failed"
)

// Adopt gives the engine a new record of a delivered rental, from the portal's saved identity and settings. It sends no
// power request, touches no wire and never lets the engine clean. A failure leaves the rental as it runs.
func (r *Maintainer) Adopt(ctx context.Context, machineID, evidence, actor string) (m Maintenance, created bool, err error) {
	if !validID(machineID) || !validID(evidence) || actor == "" {
		return m, false, ErrInvalid
	}
	s := r.Store
	l, err := lease(s.db.Pool.QueryRow(ctx, leases+` WHERE machine_id=$1 AND `+activeLease, machineID))
	if errors.Is(err, ErrNotFound) {
		if _, err := s.Machine(ctx, machineID); err != nil {
			return m, false, err
		}
		return m, false, fmt.Errorf("%w: no rental runs on this machine", ErrConflict)
	}
	if err != nil {
		return m, false, err
	}
	err = s.db.WithTx(ctx, func(ctx context.Context) error {
		l, mc, phase, _, err := s.lockRental(ctx, l.ID)
		if err != nil {
			return err
		}
		tx, err := s.db.Tx(ctx)
		if err != nil {
			return err
		}
		held, err := scanMaintenance(tx.QueryRow(ctx, maintenances+` WHERE machine_id=$1 AND ended_at IS NULL`, mc.ID))
		if err == nil && strings.HasPrefix(held.Step, adopting) {
			m = held
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return errors.Join(err, fmt.Errorf("%w: other work on the machine is not finished", ErrConflict))
		}
		if phase != Delivered || l.State != HandoverVerified || mc.Identity.Site != r.Wiring.Site {
			return fmt.Errorf("%w: only a delivered rental can be adopted", ErrConflict)
		}
		m, err = s.hold(ctx, tx, r.Jobs, r.Wiring, r.Network, Maintenance{MachineID: mc.ID, LeaseID: l.ID, EvidenceRef: evidence, StartedBy: actor, Progress: Progress{Step: stepAdoptRecord}})
		created = err == nil
		return err
	})
	if err != nil {
		return Maintenance{}, false, writeError(err)
	}
	return m, created, nil
}

func (r *machineRun) adoptRecord(ctx context.Context) error {
	want, err := r.spec(ctx)
	if err != nil {
		return err
	}
	if _, _, err := r.ensureRecord(ctx, want); err != nil {
		return err
	}
	return r.ensurePort(ctx, want)
}

// adoptManage lets the engine log in to the BMC and read, not change, the power state.
func (r *machineRun) adoptManage(ctx context.Context) error {
	n, err := r.record(ctx)
	switch {
	case err != nil:
		return err
	case n.Pending || n.Provision == "verifying" || n.Maintenance:
		return waiting("the engine is logging in to the BMC")
	case n.Provision == "manageable" || n.Provision == "active":
		return nil
	case !slices.Contains([]string{"enroll", "available", "clean failed", "inspect failed", "adopt failed"}, n.Provision):
		return refuse("the engine's record is in state %q", n.Provision)
	}
	if err := r.again(ctx, 3, "the engine could not log in to the BMC and read the power state"); err != nil {
		return err
	}
	if err := r.Engine.Manage(ctx, n.UUID); err != nil {
		return err
	}
	return waiting("the engine is logging in to the BMC")
}

func (r *machineRun) adoptTake(ctx context.Context) error {
	n, err := r.record(ctx)
	switch {
	case err != nil:
		return err
	case n.Pending || n.Provision == "adopting":
		return waiting("the engine is taking over the installation")
	case n.Provision == "active":
		_, err := r.installed(ctx)
		return err
	case n.Provision == "adopt failed":
		return r.failed(ctx, "the engine did not take over the installation")
	case n.Provision != "manageable":
		return refuse("the engine's record is in state %q", n.Provision)
	}
	if err := r.again(ctx, 3, "the engine does not take over the installation"); err != nil {
		return err
	}
	if err := r.Engine.Assign(ctx, n.UUID, r.instance(), ironic.Image{}); err != nil {
		return err
	}
	if err := r.Engine.Adopt(ctx, n.UUID); err != nil {
		return err
	}
	return waiting("the engine is taking over the installation")
}

type records struct {
	mu    sync.Mutex
	at    time.Time
	wrong []string
}

// Disagreements are the differences that the last comparison of the engine's records with the portal's found.
func (r *Maintainer) Disagreements() []string {
	r.records.mu.Lock()
	defer r.records.mu.Unlock()
	return slices.Clone(r.records.wrong)
}

// compareRecords reads the engine's records unless the last answer is younger than age. A database that was restored, on
// either side, shows as a record that is missing, that is unknown here, or that serves an assignment nobody holds. An
// engine that does not answer changes nothing.
func (r *Maintainer) compareRecords(ctx context.Context, age time.Duration) error {
	start := time.Now()
	r.records.mu.Lock()
	fresh := !r.records.at.IsZero() && start.Sub(r.records.at) < age
	r.records.mu.Unlock()
	if fresh {
		return nil
	}
	nodes, err := r.Engine.Assignments(ctx) // before the portal's rows: those are saved before the engine hears of them
	if err != nil {
		return err
	}
	if err := r.Store.compareMark(ctx, r.Engine); err != nil {
		return err
	}
	rows, err := r.Store.db.Pool.Query(ctx, `SELECT m.id,m.node_uuid,m.stock_state,coalesce(l.id,''),coalesce(l.generation,0),coalesce(l.assignment_mode='rental' AND d.phase='delivered',false),
EXISTS(SELECT 1 FROM metal_maintenance h WHERE h.machine_id=m.id AND h.ended_at IS NULL),
EXISTS(SELECT 1 FROM metal_leases o WHERE o.machine_id=m.id AND o.assignment_mode='dedicated'),
EXISTS(SELECT 1 FROM metal_hosts h WHERE h.machine_id=m.id)
FROM metal_machines m LEFT JOIN metal_leases l ON l.machine_id=m.id AND `+activeLease+` LEFT JOIN metal_deliveries d ON d.lease_id=l.id
WHERE m.identity->>'site'=$1 ORDER BY m.id`, r.Wiring.Site)
	if err != nil {
		return err
	}
	defer rows.Close()
	var wrong []string
	byHand := map[string]bool{} // machines that the portal has never given a record
	for rows.Next() {
		var id, node, leaseID string
		var stock StockState
		var generation int64
		var delivered, working bool // work under way meets a wrong record itself, and ends in quarantine
		var dedicated bool          // now or before its retirement: the operator made and named its record
		var host bool
		if err := rows.Scan(&id, &node, &stock, &leaseID, &generation, &delivered, &working, &dedicated, &host); err != nil {
			return err
		}
		if host {
			delete(nodes, node)
			continue
		}
		if node == "" {
			byHand["metal-"+id] = true
			continue
		}
		n, found := nodes[node]
		delete(nodes, node)
		switch {
		case stock == StockRetired: // nothing of the portal runs there any more; the operator removes the record
		case !found && working, !found && !delivered && stock != StockAvailable:
		case !found && delivered:
			wrong = append(wrong, "machine "+id+": the engine has no record of this running rental. Adopt it")
		case !found:
			wrong = append(wrong, "machine "+id+": the engine has no record of this stock. Release it, and it is prepared again")
		case !dedicated && n.Name != "metal-"+id:
			wrong = append(wrong, "machine "+id+": the engine's record has another name")
		case n.Instance != "" && (leaseID == "" || n.Instance != DeliveryInstance(leaseID, generation)):
			wrong = append(wrong, "machine "+id+": the engine's record serves an assignment that the portal does not hold")
		case delivered && !working && (n.Instance == "" || n.Provision != "active"):
			wrong = append(wrong, "machine "+id+": the engine's record does not show this running rental")
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for id, n := range nodes {
		if strings.HasPrefix(n.Name, "metal-") && !byHand[n.Name] {
			wrong = append(wrong, "engine node "+id+": the portal has no such machine")
		}
	}
	slices.Sort(wrong)
	r.records.mu.Lock()
	defer r.records.mu.Unlock()
	if start.Before(r.records.at) { // another job was faster
		return nil
	}
	if len(wrong) > 0 && !slices.Equal(wrong, r.records.wrong) {
		r.Log.Error("the records of the metal engine and the portal disagree: no new request leaves for this site", "differences", wrong)
	}
	r.records.at, r.records.wrong = start, wrong
	return nil
}

func (s *Store) projectEnabled(ctx context.Context, id string) (on bool, err error) {
	err = s.db.Pool.QueryRow(ctx, `SELECT coalesce(doc->>'status','')='ENABLED' FROM "project" WHERE id=$1`, id).Scan(&on)
	return on, rowError(err)
}
