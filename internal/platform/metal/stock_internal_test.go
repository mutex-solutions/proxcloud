package metal

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
)

func FinishRentalReturnForTest(s *Store, ctx context.Context, l Lease) error {
	return s.finishRentalReturn(ctx, l, "returned-"+l.ID, DeliveryProof{}, "job")
}

func TestDurableJobPayloads(t *testing.T) {
	raw, err := os.ReadFile("../../durablejobs/testdata/payloads.json")
	if err != nil {
		t.Fatal(err)
	}
	var samples map[string]struct{ Payload json.RawMessage }
	if err := json.Unmarshal(raw, &samples); err != nil {
		t.Fatal(err)
	}
	var p machinePayload
	if err := durablejobs.DecodePayload(samples[durablejobs.MetalMachine].Payload, &p, 0); err != nil || p.MachineID == "" || p.Generation == 0 {
		t.Fatal(p, err)
	}
}

// SweepForTest is one look of Run for returns that could not start.
func (r *Maintainer) SweepForTest(ctx context.Context) error { return r.sweepReturns(ctx) }

// CompareForTest is one look of Run at the engine's records.
func (r *Maintainer) CompareForTest(ctx context.Context) error { return r.compareRecords(ctx, 0) }

func (r *Maintainer) SweepISOOrdersForTest(ctx context.Context) error { return r.sweepISOOrders(ctx) }

func (r *Maintainer) SweepRentalsForTest(ctx context.Context) error { return r.sweepRentals(ctx) }
