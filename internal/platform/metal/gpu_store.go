package metal

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

func allowStageAReservation(count int, err error) error {
	// Legacy unclassified Stage A leases are not GPU rental. An operator lease
	// has no quota check and no price, so known GPUs are rented by class only.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if count != 0 {
		return fmt.Errorf("%w: GPU rental requires shared device reservations", ErrConflict)
	}
	return nil
}

// RentedGPUs are the cards of one machine that a project rents.
type RentedGPUs struct {
	LeaseID string
	Model   string // as in quotas and prices
	Count   int
}

// The lease is the claim on its cards. An inventory never changes and cannot be recorded for a leased machine, so model
// and count are the same from the order to the end of the clean.
const rentedGPUs = `SELECT l.id, g.receipt->'data'->'cards'->0->>'model', g.card_count FROM metal_leases l
JOIN metal_gpu_inventories g ON g.machine_id=l.machine_id AND g.card_count > 0 WHERE `

func scanRentedGPUs(row pgx.CollectableRow) (g RentedGPUs, err error) {
	err = row.Scan(&g.LeaseID, &g.Model, &g.Count)
	g.Model = cloud.NormalizeGPUAlias(g.Model)
	return g, err
}

// RentedGPUs lists the cards of the machines that a project has: also of those being installed, erased or in quarantine.
func (s *Store) RentedGPUs(ctx context.Context, projectID string) ([]RentedGPUs, error) {
	rows, err := s.db.Pool.Query(ctx, rentedGPUs+`l.project_id=$1 AND `+activeLease, projectID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanRentedGPUs)
}

func gpuRecord[T any](row row) (r GPURecord[T], err error) {
	err = row.Scan(&r)
	return r, rowError(err)
}

const inventorySQL = `SELECT receipt FROM metal_gpu_inventories WHERE machine_id=$1`
const profileSQL = `SELECT receipt FROM metal_gpu_profiles WHERE name=$1 AND version=$2`
const comparisonSQL = `SELECT receipt FROM metal_gpu_checks WHERE evidence_ref=$1`
const newestComparisonSQL = `SELECT receipt FROM metal_gpu_checks WHERE machine_id=$1 ORDER BY (receipt->>'recorded_at')::timestamptz DESC LIMIT 1`

// cardInventory is the record of a machine's cards. Without a record it is empty, unless the agent saw a card: then
// nobody may take the machine for one without cards.
func cardInventory(ctx context.Context, q workerReader, id string) (GPUInventory, error) {
	i, err := gpuRecord[GPUInventory](q.QueryRow(ctx, inventorySQL, id))
	if !errors.Is(err, ErrNotFound) {
		return i.Data, err
	}
	b, err := scanBIOS(q.QueryRow(ctx, biosRows, id))
	if errors.Is(err, ErrNotFound) {
		return GPUInventory{}, nil
	}
	if err == nil && b.Hardware != nil && len(b.Hardware.Cards) > 0 {
		err = fmt.Errorf("%w: the agent saw GPU cards in the machine and its GPU inventory is not recorded", ErrConflict)
	}
	return GPUInventory{}, err
}

func (s *Store) GPUInventoryReceipt(ctx context.Context, id string) (GPURecord[GPUInventory], error) {
	return gpuRecord[GPUInventory](s.db.Pool.QueryRow(ctx, inventorySQL, id))
}
func (s *Store) MetalGPUInventory(ctx context.Context, id string) (GPUInventory, error) {
	r, err := s.GPUInventoryReceipt(ctx, id)
	if err == nil && r.Data.canonical() != nil {
		return GPUInventory{}, ErrConflict
	}
	return r.Data, err
}

func (s *Store) RecordGPUInventory(ctx context.Context, id string, i GPUInventory, actor string) (GPURecord[GPUInventory], bool, error) {
	var out GPURecord[GPUInventory]
	if !validID(id) || actor == "" || i.canonical() != nil {
		return out, false, ErrInvalid
	}
	created := false
	err := s.db.WithTx(ctx, func(ctx context.Context) error {
		tx, err := s.db.Tx(ctx)
		if err != nil {
			return err
		}
		m, err := machine(tx.QueryRow(ctx, machines+` WHERE id=$1 FOR UPDATE`, id))
		if err != nil {
			return err
		}
		if !m.Identity.equal(i.Identity) {
			return ErrConflict
		}
		out, err = gpuRecord[GPUInventory](tx.QueryRow(ctx, inventorySQL, id))
		if err == nil {
			if !reflect.DeepEqual(out.Data, i) {
				return ErrConflict
			}
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		var leased bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM metal_leases WHERE machine_id=$1 AND `+activeLease+`)`, id).Scan(&leased); err != nil {
			return err
		}
		if leased {
			return fmt.Errorf("%w: the machine is assigned", ErrConflict)
		}
		// The record can never be changed, so one that the agent contradicts must not become final.
		if b, err := scanBIOS(tx.QueryRow(ctx, biosRows, id)); err == nil && b.Hardware != nil {
			if wrong := b.Hardware.differs(i); wrong != "" {
				return fmt.Errorf("%w: %s", ErrConflict, wrong)
			}
		} else if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		out = GPURecord[GPUInventory]{i, time.Now().UTC(), actor}
		if _, err = tx.Exec(ctx, `INSERT INTO metal_gpu_inventories(machine_id,card_count,evidence_ref,receipt) VALUES ($1,$2,$3,$4)`, id, len(i.Cards), i.EvidenceRef, out); err != nil {
			return err
		}
		for _, card := range i.Cards {
			if _, err = tx.Exec(ctx, `INSERT INTO metal_gpu_cards(serial,machine_id) VALUES ($1,$2)`, card.Serial, id); err != nil {
				return err
			}
		}
		created = true
		return nil
	})
	if err != nil {
		return GPURecord[GPUInventory]{}, false, writeError(err)
	}
	return out, created, nil
}

func (s *Store) GPUProfile(ctx context.Context, name string, version int) (GPURecord[GPUProfile], error) {
	return gpuRecord[GPUProfile](s.db.Pool.QueryRow(ctx, profileSQL, name, version))
}

func (s *Store) RecordGPUProfile(ctx context.Context, p GPUProfile, actor string) (GPURecord[GPUProfile], bool, error) {
	if !p.valid() || actor == "" {
		return GPURecord[GPUProfile]{}, false, ErrInvalid
	}
	out := GPURecord[GPUProfile]{p, time.Now().UTC(), actor}
	r, err := s.db.Pool.Exec(ctx, `INSERT INTO metal_gpu_profiles(name,version,receipt) VALUES ($1,$2,$3) ON CONFLICT (name,version) DO NOTHING`, p.Name, p.Version, out)
	if err != nil {
		return GPURecord[GPUProfile]{}, false, err
	}
	if r.RowsAffected() == 1 {
		return out, true, nil
	}
	prior, err := s.GPUProfile(ctx, p.Name, p.Version)
	if err != nil {
		return GPURecord[GPUProfile]{}, false, err
	}
	if !reflect.DeepEqual(p, prior.Data) {
		return GPURecord[GPUProfile]{}, false, ErrConflict
	}
	return prior, false, nil
}

func (s *Store) CompareGPUProfile(ctx context.Context, id string, q ProfileCheck, actor string) (GPURecord[ProfileComparison], bool, error) {
	var zero GPURecord[ProfileComparison]
	if !validID(id) || actor == "" || q.canonical() != nil {
		return zero, false, ErrInvalid
	}
	i, err := s.MetalGPUInventory(ctx, id)
	if err != nil {
		return zero, false, err
	}
	if i.EvidenceRef != q.InventoryRef {
		return zero, false, ErrConflict
	}
	p, err := s.GPUProfile(ctx, q.Name, q.Version)
	if err != nil {
		return zero, false, err
	}
	if !p.Data.valid() || p.Data.Name != q.Name || p.Data.Version != q.Version {
		return zero, false, ErrConflict
	}
	b, err := scanBIOS(s.db.Pool.QueryRow(ctx, biosRows, id))
	if err != nil && !errors.Is(err, ErrNotFound) {
		return zero, false, err
	}
	if b.Hardware != nil && b.Hardware.BIOSVersion != "" { // the inventory keeps the one it was recorded with
		i.Platform.BIOSVersion = b.Hardware.BIOSVersion
	}
	out := GPURecord[ProfileComparison]{ProfileComparison{id, q, compareProfile(i, p.Data, q)}, time.Now().UTC(), actor}
	// A concurrent check with the same evidence ID must replay the same
	// command, never overwrite the first decision.
	r, err := s.db.Pool.Exec(ctx, `INSERT INTO metal_gpu_checks(evidence_ref,machine_id,name,version,receipt) VALUES ($1,$2,$3,$4,$5) ON CONFLICT (evidence_ref) DO NOTHING`, q.EvidenceRef, id, q.Name, q.Version, out)
	if err != nil {
		return zero, false, err
	}
	if r.RowsAffected() == 1 {
		return out, true, nil
	}
	prior, err := s.GPUComparison(ctx, id, q.EvidenceRef)
	if errors.Is(err, ErrNotFound) {
		return zero, false, ErrConflict
	}
	if err != nil {
		return zero, false, err
	}
	if !reflect.DeepEqual(prior.Data.Check, q) {
		return zero, false, ErrConflict
	}
	return prior, false, nil
}

func (s *Store) GPUComparison(ctx context.Context, id, ref string) (GPURecord[ProfileComparison], error) {
	return gpuRecord[ProfileComparison](s.db.Pool.QueryRow(ctx, comparisonSQL+` AND machine_id=$2`, ref, id))
}
