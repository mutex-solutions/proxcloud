package pricing

import (
	"context"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// PrepareCharges warms financial tables before workers start a transaction.
// Failures are NOT cached forever; a canceled preflight can be retried safely.
func (r *Repo) PrepareCharges(ctx context.Context) error {
	if err := r.ensureBills(ctx); err != nil {
		return err
	}
	r.ensureMu.Lock()
	defer r.ensureMu.Unlock()
	if r.receiptsReady {
		return nil
	}
	if err := r.db.C("billingChargeReceipt").Ensure(ctx); err != nil {
		return err
	}
	if tx, err := r.db.Tx(ctx); err == nil {
		// The new table may only exist in this transaction. Don't cache the
		// preflight until the table and its trigger are committed.
		_, err = tx.Exec(ctx, keepBillResizeRates)
		return err
	}
	if _, err := r.db.Pool.Exec(ctx, keepBillResizeRates); err != nil {
		return err
	}
	r.receiptsReady = true
	return nil
}

// WithChargeReceipt joins WithTx, serializes the profile's money using the SAME
// legacy profile lock, and commits ALL service mutations with one durable receipt.
// fn is strictly database/pure computation: never a cloud, HTTP, SMTP or gateway call.
// A receipt survives queue-row retention, so a crash after business commit before
// job acknowledgment, or an operator replay, cannot charge the original cycle twice.
func (r *Repo) WithChargeReceipt(ctx context.Context, profile, unit string, cutoff time.Time, fn func(context.Context) error) error {
	if err := r.PrepareCharges(ctx); err != nil {
		return err
	}
	receipts := r.db.C("billingChargeReceipt")
	key := profile + "|" + unit + "|" + cutoff.UTC().Format(time.RFC3339Nano)
	return r.db.WithTx(ctx, func(ctx context.Context) error {
		if err := r.db.LockXact(ctx, ProfileLockKey(profile)); err != nil {
			return err
		}
		var receipt pgdoc.M
		found, err := receipts.Get(ctx, key, &receipt)
		if err != nil || found {
			return err
		}
		if err := fn(ctx); err != nil {
			return err
		}
		_, err = receipts.InsertOne(ctx, pgdoc.M{"_id": key, "billingProfileId": profile, "timeUnit": unit, "cycleAt": cutoff.UTC()})
		return err
	})
}

// cycleCharged reports whether a pass inside the cycle committed for the profile: a month pass from
// the cycle's first day, a minute or hour pass after its start (the one at the start closed the month
// before, the one at the end closes this one). Those are the passes that open the cycle's bill, so
// without one the cycle never had a bill. Only the durable charge writes receipts; for any other
// caller this is false. Runs in the caller's transaction, after PrepareCharges.
func (r *Repo) cycleCharged(ctx context.Context, profile string, cycleStart, cycleEnd time.Time) (bool, error) {
	return r.db.C("billingChargeReceipt").Exists(ctx, pgdoc.M{"billingProfileId": profile, "$or": []pgdoc.M{
		{"timeUnit": TimeUnitMonth, "cycleAt": pgdoc.M{"$gte": cycleStart, "$lt": cycleEnd}},
		{"timeUnit": pgdoc.M{"$in": []string{TimeUnitMinute, TimeUnitHour}}, "cycleAt": pgdoc.M{"$gt": cycleStart, "$lt": cycleEnd}},
	}})
}
