package billingjob

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/s3meter"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
)

// An authorized tariff (s3_period_tariff) is a promise that the payer's month is settled: its period is posted, or the
// operator records that nothing is charged for it. Until then the invoice of that month stays open.

// S3Settlement is where one authorized payer-month stands. Sealed, Approved, NoCharge and BillID are empty until the
// month is sealed, its posting approved, waived with this reason, posted to this bill.
type S3Settlement struct {
	Provider   string `json:"provider"`
	Month      string `json:"month"`
	Payer      string `json:"payer"`
	Plan       string `json:"plan"`
	Currency   string `json:"currency"`
	Sealed     string `json:"sealedEvidenceSHA256,omitempty"`
	PayerUsage bool   `json:"payerHasSealedUsage"`
	Approved   string `json:"approvedEvidenceSHA256,omitempty"`
	NoCharge   string `json:"noChargeReason,omitempty"`
	BillID     string `json:"billId,omitempty"`
	// HoldsInvoice: the payer's invoice of the month is not issued yet because of this row.
	HoldsInvoice bool `json:"holdsInvoice"`
}

// The two columns are read through to_jsonb: the API reads tables that an older s3-meter may have created.
const s3SettlementsSQL = `SELECT t.service_id,t.month,t.payer,t.plan,t.currency,COALESCE(v.evidence,''),
	COALESCE(v.projection->'lines' @> jsonb_build_array(jsonb_build_object('billingProfileId',t.payer)),false),
	COALESCE(to_jsonb(t)->>'approved_evidence',''),COALESCE(to_jsonb(t)->>'no_charge_reason',''),COALESCE(p.bill,'')
	FROM s3_period_tariff t
	LEFT JOIN s3_verified_period v ON v.service_id=t.service_id AND v.month=t.month
	LEFT JOIN s3_period_posting p ON p.service_id=t.service_id AND p.month=t.month AND p.payer=t.payer
	WHERE ($1='' OR t.service_id=$1) AND ($2='' OR t.month=$2) AND ($3='' OR t.payer=$3)
	ORDER BY t.month,t.service_id,t.payer`

// S3Settlements lists the authorized payer-months of the provider, month and payer; "" is any. It joins the caller's
// transaction and answers nothing on a site that never authorized one.
func S3Settlements(ctx context.Context, db *pgdoc.DB, provider, month, payer string) ([]S3Settlement, error) {
	out := []S3Settlement{}
	err := db.WithTx(ctx, func(ctx context.Context) error {
		tx, err := db.Tx(ctx)
		if err != nil {
			return err
		}
		var used bool
		if err := tx.QueryRow(ctx, `SELECT to_regclass('s3_period_tariff') IS NOT NULL`).Scan(&used); err != nil || !used {
			return err
		}
		rows, err := tx.Query(ctx, s3SettlementsSQL, provider, month, payer)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (S3Settlement, error) {
			var s S3Settlement
			err := row.Scan(&s.Provider, &s.Month, &s.Payer, &s.Plan, &s.Currency, &s.Sealed, &s.PayerUsage, &s.Approved, &s.NoCharge, &s.BillID)
			s.HoldsInvoice = s.BillID == "" && s.NoCharge == ""
			return s, err
		})
		return err
	})
	return out, err
}

func s3Settlement(ctx context.Context, db *pgdoc.DB, provider, month, payer string) (S3Settlement, error) {
	if provider == "" || month == "" || payer == "" {
		return S3Settlement{}, errors.New("provider, month and payer are required")
	}
	all, err := S3Settlements(ctx, db, provider, month, payer)
	if err != nil {
		return S3Settlement{}, err
	}
	if len(all) == 0 {
		return S3Settlement{}, errors.New("no S3 tariff was authorized for this payer and month")
	}
	return all[0], nil
}

// WithS3Hold adds the unsettled S3 periods to the backlog that defers an invoice. The bill sender calls it in its
// transaction, under the profile lock; it only reads the stored state and never waits for evidence.
func WithS3Hold(db *pgdoc.DB, backlog func(context.Context, string, time.Time, time.Time) (bool, error)) func(context.Context, string, time.Time, time.Time) (bool, error) {
	return func(ctx context.Context, payer string, start, end time.Time) (bool, error) {
		if pending, err := backlog(ctx, payer, start, end); err != nil || pending {
			return pending, err
		}
		return S3HoldsInvoice(ctx, db, payer, start)
	}
}

// S3HoldsInvoice reports whether the payer's invoice of the cycle that begins at start waits for an S3 period. The
// caller holds the profile lock.
func S3HoldsInvoice(ctx context.Context, db *pgdoc.DB, payer string, start time.Time) (bool, error) {
	if payer == "" { // S3Settlements reads it as any payer
		return false, nil
	}
	month := start.UTC().Format("2006-01")
	all, err := S3Settlements(ctx, db, "", month, payer)
	if err != nil {
		return false, err
	}
	for _, s := range all {
		if s.HoldsInvoice {
			slog.Warn("invoice not issued: its S3 period is neither posted nor recorded as no charge (s3-meter settlements)",
				"billingProfile", payer, "month", month, "provider", s.Provider, "sealed", s.Sealed != "", "approved", s.Approved != "")
			return true, nil
		}
	}
	return false, nil
}

// S3PostedToBill reports whether a period of the payer in the month that begins at start is posted to the bill. The
// caller holds the profile lock.
func S3PostedToBill(ctx context.Context, db *pgdoc.DB, payer string, start time.Time, billID string) (bool, error) {
	if payer == "" {
		return false, nil
	}
	all, err := S3Settlements(ctx, db, "", start.UTC().Format("2006-01"), payer)
	return slices.ContainsFunc(all, func(s S3Settlement) bool { return s.BillID == billID }), err
}

// changeS3Settlement runs one operator decision under the lock that the posting and the bill sender take too, so
// exactly one of a charge and a no-charge record stands.
func changeS3Settlement(ctx context.Context, db *pgdoc.DB, provider, month, payer string, decide func(S3Settlement) (column, value string, err error)) error {
	if err := s3meter.Install(ctx, db); err != nil {
		return err
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := db.LockXact(ctx, pricing.ProfileLockKey(payer)); err != nil {
			return err
		}
		s, err := s3Settlement(ctx, db, provider, month, payer)
		if err != nil {
			return err
		}
		if s.BillID != "" {
			return fmt.Errorf("the period is already posted to bill %s", s.BillID)
		}
		column, value, err := decide(s)
		if err != nil {
			return err
		}
		tx, err := db.Tx(ctx)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE s3_period_tariff SET `+column+`=$4 WHERE service_id=$1 AND month=$2 AND payer=$3`, provider, month, payer, value)
		return err
	})
}

// ApproveS3Period records the operator's yes to charge exactly this sealed evidence to the payer on the authorized plan.
// It posts nothing: PostApprovedS3Periods does, when the site turned it on.
func ApproveS3Period(ctx context.Context, db *pgdoc.DB, provider, month, digest, payer, plan string) error {
	return changeS3Settlement(ctx, db, provider, month, payer, func(s S3Settlement) (string, string, error) {
		switch {
		case s.NoCharge != "":
			return "", "", errors.New("the period is recorded as no charge")
		case s.Plan != plan:
			return "", "", errors.New("the tariff was authorized for another plan")
		case s.Sealed == "" || s.Sealed != digest:
			return "", "", errors.New("the month is not sealed with this evidence digest")
		case !s.PayerUsage:
			return "", "", errors.New("the sealed month has no usage of this payer; record it with no-charge")
		}
		return "approved_evidence", digest, nil
	})
}

// WaiveS3Period records that nothing is charged for the payer's month, and why: no usage in the sealed month, evidence
// that never came, or a decision. It releases the invoice and refuses a later posting.
func WaiveS3Period(ctx context.Context, db *pgdoc.DB, provider, month, payer, reason string) error {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return errors.New("a reason is required")
	}
	return changeS3Settlement(ctx, db, provider, month, payer, func(s S3Settlement) (string, string, error) {
		if s.NoCharge != "" && s.NoCharge != reason {
			return "", "", fmt.Errorf("already recorded as no charge: %s", s.NoCharge)
		}
		return "no_charge_reason", reason, nil
	})
}

// PostApprovedS3Periods posts every approved period that is not posted yet, each as PostS3Period does by hand: the
// receipt makes a repeat harmless, and one that is refused stays open and does not hold the others.
func PostApprovedS3Periods(ctx context.Context, db *pgdoc.DB) (int, error) {
	all, err := S3Settlements(ctx, db, "", "", "")
	if err != nil {
		return 0, err
	}
	posted := 0
	var errs []error
	for _, s := range all {
		if !s.HoldsInvoice || s.Approved == "" {
			continue
		}
		ledger, err := s3meter.ForProvider(ctx, db, s.Provider)
		if err == nil {
			_, err = PostS3Period(ctx, db, ledger, s.Month, s.Approved, s.Payer, s.Plan)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("provider %s, month %s, payer %s: %w", s.Provider, s.Month, s.Payer, err))
			continue
		}
		posted++
	}
	return posted, errors.Join(errs...)
}
