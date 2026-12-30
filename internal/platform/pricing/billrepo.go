package pricing

import (
	"context"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// ProfileLockKey is the advisory lock on one profile's money. Anything that reads a bill or a credit
// balance and writes it back holds it (pgdoc.DB.LockXact inside WithTx): a bill is replaced whole, so a
// second writer silently undoes the first. The name is older than the charge path taking it, and a
// replica on the previous release still locks this exact key.
func ProfileLockKey(profileID string) string { return "billing-profile-credit:" + profileID }

// openBill returns the profile's OPEN bill of this cycle, nil when there is none. The caller holds
// ProfileLockKey. Oldest first, so a site with duplicates from before the lock (docs/billing.md) keeps
// charging one of them: an item first seen on the other one would start its watermark over.
func (r *Repo) openBill(ctx context.Context, billingProfileID string, cycleStart, cycleEnd time.Time) (*Bill, error) {
	var b Bill
	found, err := r.bills.FindOne(ctx, pgdoc.M{
		"billingProfileId":       billingProfileID,
		"status":                 string(BillStatusOpen),
		"billingCycle.startDate": pgdoc.M{"$gte": cycleStart, "$lt": cycleEnd},
	}, &b, pgdoc.Sort(pgdoc.Asc("_id")))
	if err != nil || !found {
		return nil, err
	}
	return &b, nil
}

// IssuedBill returns the profile's SENT or PAID bill of this cycle, nil when there is none. A charge
// into an issued cycle is ErrChargeReconciliation.
func (r *Repo) IssuedBill(ctx context.Context, billingProfileID string, cycleStart, cycleEnd time.Time) (*Bill, error) {
	if err := r.ensureBills(ctx); err != nil {
		return nil, err
	}
	var b Bill
	found, err := r.bills.FindOne(ctx, pgdoc.M{
		"billingProfileId":       billingProfileID,
		"status":                 pgdoc.M{"$in": []string{string(BillStatusSent), string(BillStatusPaid)}},
		"billingCycle.startDate": pgdoc.M{"$gte": cycleStart, "$lt": cycleEnd},
	}, &b)
	if err != nil || !found {
		return nil, err
	}
	return &b, nil
}

// CanCorrectOpenBill checks an ended cycle under the caller's profile lock.
// An issued bill is authoritative even when a legacy duplicate remains open.
func (r *Repo) CanCorrectOpenBill(ctx context.Context, id string, start, end time.Time) (bool, error) {
	issued, err := r.IssuedBill(ctx, id, start, end)
	if err != nil || issued != nil {
		return false, err
	}
	open, err := r.openBill(ctx, id, start, end)
	return open != nil, err
}

// Older portals replace the entire JSON document and drop fields they don't
// know. Keep the rules chosen at INSERT, including their absence on older bills.
// The resize trigger may already be installed when the scoped rules arrive.
const keepBillRateRules = `
DO $$ BEGIN
 PERFORM pg_advisory_xact_lock(hashtext('bill-keep-resize-rates'));
 IF NOT EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid = 'bill'::regclass AND tgname = 'bill_keep_resize_rates') THEN
  CREATE OR REPLACE FUNCTION bill_keep_resize_rates() RETURNS trigger LANGUAGE plpgsql AS $fn$
  BEGIN
   NEW.doc := jsonb_set_lax(NEW.doc, '{resizeRates}', OLD.doc->'resizeRates', true, 'delete_key');
   RETURN NEW;
  END $fn$;
  CREATE TRIGGER bill_keep_resize_rates BEFORE UPDATE OF doc ON bill FOR EACH ROW
   WHEN ((OLD.doc->'resizeRates') IS DISTINCT FROM (NEW.doc->'resizeRates'))
   EXECUTE FUNCTION bill_keep_resize_rates();
 END IF;
 IF NOT EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid = 'bill'::regclass AND tgname = 'bill_keep_scoped_rates') THEN
  CREATE OR REPLACE FUNCTION bill_keep_scoped_rates() RETURNS trigger LANGUAGE plpgsql AS $fn$
  BEGIN
   NEW.doc := jsonb_set_lax(NEW.doc, '{scopedRates}', OLD.doc->'scopedRates', true, 'delete_key');
   RETURN NEW;
  END $fn$;
  CREATE TRIGGER bill_keep_scoped_rates BEFORE UPDATE OF doc ON bill FOR EACH ROW
   WHEN ((OLD.doc->'scopedRates') IS DISTINCT FROM (NEW.doc->'scopedRates'))
   EXECUTE FUNCTION bill_keep_scoped_rates();
 END IF;
 IF NOT EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid = 'bill'::regclass AND tgname = 'bill_keep_plan_rates') THEN
  CREATE OR REPLACE FUNCTION bill_keep_plan_rates() RETURNS trigger LANGUAGE plpgsql AS $fn$
  BEGIN
   NEW.doc := jsonb_set_lax(NEW.doc, '{planRates}', OLD.doc->'planRates', true, 'delete_key');
   RETURN NEW;
  END $fn$;
  CREATE TRIGGER bill_keep_plan_rates BEFORE UPDATE OF doc ON bill FOR EACH ROW
   WHEN ((OLD.doc->'planRates') IS DISTINCT FROM (NEW.doc->'planRates'))
   EXECUTE FUNCTION bill_keep_plan_rates();
 END IF;
END $$;`

// createBill inserts a fresh OPEN bill for the cycle. invoiceCurrency = the billing profile's
// currency; without it the client Bill History renders the net amount as "<n> undefined".
func (r *Repo) createBill(ctx context.Context, billingProfileID string, cycleStart, cycleEnd time.Time, currency string) (*Bill, error) {
	cs, ce, now := cycleStart, cycleEnd, time.Now().UTC()
	bill := &Bill{
		Status:           BillStatusOpen,
		ResizeRates:      true,
		ScopedRates:      true,
		PlanRates:        true,
		BillingProfileID: billingProfileID,
		InvoiceCurrency:  currency,
		BillingCycle:     &BillBillingCycle{StartDate: &cs, EndDate: &ce},
		Items:            []BillItem{},
		CreatedAt:        &now,
		UpdatedAt:        &now,
	}
	id, err := r.bills.InsertOne(ctx, bill)
	if err != nil {
		return nil, err
	}
	bill.ID = id
	return bill, nil
}

// saveBill replaces the bill by _id.
func (r *Repo) saveBill(ctx context.Context, bill *Bill) (*Bill, error) {
	now := time.Now().UTC()
	bill.UpdatedAt = &now
	if _, err := r.bills.Replace(ctx, bill.ID, bill); err != nil {
		return nil, err
	}
	return bill, nil
}
