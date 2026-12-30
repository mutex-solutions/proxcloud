package s3meter

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// Counters use strings on the wire so a browser never rounds byte counts.
type Counters struct {
	RequestsA            int64 `json:"requestsA,string"`
	RequestsB            int64 `json:"requestsB,string"`
	GatewayResponseBytes int64 `json:"gatewayResponseBytes,string"`
}

type Preview struct {
	Provider        string   `json:"provider"`
	Month           string   `json:"month"`
	LedgerAvailable bool     `json:"ledgerAvailable"`
	Observed        Counters `json:"observed"`
	Unattributed    Counters `json:"unattributed"`
}

func ParseMonth(s string) (time.Time, error) {
	start, err := time.Parse("2006-01", s)
	if err != nil || start.Year() < 1970 {
		return time.Time{}, errors.New("month must be YYYY-MM, 1970 or later")
	}
	return start, nil
}

// PreviewMonth includes every eligible event in Observed; Unattributed is a
// subset. Keep the two in one DB snapshot even while a collector is running.
func (l *Ledger) PreviewMonth(ctx context.Context, month string) (Preview, error) {
	start, err := ParseMonth(month)
	if err != nil {
		return Preview{}, err
	}
	p := Preview{Provider: l.serviceID, Month: month}
	err = l.db.Pool.QueryRow(ctx, `WITH events AS (
		SELECT `+classAExpr+` AS class_a, `+responseBytesExpr+` AS response_bytes, project_id IS NULL AS unmatched
		FROM s3_gateway_usage WHERE service_id=$1 AND started_at >= $2 AND started_at < $3)
		SELECT count(*) FILTER (WHERE class_a),count(*) FILTER (WHERE NOT class_a),COALESCE(sum(response_bytes),0)::bigint,
		count(*) FILTER (WHERE unmatched AND class_a),count(*) FILTER (WHERE unmatched AND NOT class_a),
		COALESCE(sum(response_bytes) FILTER (WHERE unmatched),0)::bigint FROM events`, l.serviceID, start, start.AddDate(0, 1, 0)).Scan(
		&p.Observed.RequestsA, &p.Observed.RequestsB, &p.Observed.GatewayResponseBytes, &p.Unattributed.RequestsA, &p.Unattributed.RequestsB, &p.Unattributed.GatewayResponseBytes)
	var pgErr *pgconn.PgError
	// Before the first operator replay, the ledger table does not exist.
	if errors.As(err, &pgErr) && pgErr.Code == "42P01" {
		return p, nil
	}
	p.LedgerAvailable = err == nil
	return p, err
}

type Comparison struct {
	Preview
	Expected              Counters `json:"expected"`
	ObservedMinusExpected Counters `json:"observedMinusExpected"`
	CountersMatch         bool     `json:"countersMatch"`
}

// Compare compares counts, not coverage or ownership. The inputs are observed
// nonnegative int64 counters so their signed differences cannot overflow.
func (p Preview) Compare(expected Counters) (Comparison, error) {
	if !p.LedgerAvailable {
		return Comparison{}, errors.New("usage ledger has not been initialized")
	}
	if expected.RequestsA < 0 || expected.RequestsB < 0 || expected.GatewayResponseBytes < 0 {
		return Comparison{}, errors.New("expected counters must be nonnegative")
	}
	return Comparison{
		Preview: p, Expected: expected, CountersMatch: p.Observed == expected,
		ObservedMinusExpected: Counters{
			RequestsA: p.Observed.RequestsA - expected.RequestsA, RequestsB: p.Observed.RequestsB - expected.RequestsB,
			GatewayResponseBytes: p.Observed.GatewayResponseBytes - expected.GatewayResponseBytes,
		},
	}, nil
}
