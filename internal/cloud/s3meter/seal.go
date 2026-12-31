package s3meter

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const maxMonthEvents = 50000
const maxEnvelopeBytes = 32 << 20

type signedEnvelope struct {
	Evidence           json.RawMessage `json:"evidence"`
	CountersSignature  []byte          `json:"countersSignature"`
	OwnershipSignature []byte          `json:"ownershipSignature"`
}

func strictJSON(b []byte, dest any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(dest); err != nil {
		return err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return errors.New("expected a single JSON value")
	}
	return nil
}

// Different JSON consumers can disagree about duplicate names. Neither signer
// may attest to a different interpretation (including case-insensitive names).
func unambiguousJSON(d *json.Decoder, depth int) error {
	if depth > 10 {
		return errors.New("evidence nesting limit exceeded")
	}
	token, err := d.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	if delim != '{' && delim != '[' {
		return errors.New("unexpected JSON delimiter")
	}
	var seen map[string]bool
	if delim == '{' {
		seen = map[string]bool{}
	}
	for d.More() {
		if seen != nil {
			token, err = d.Token()
			if err != nil {
				return err
			}
			name, ok := token.(string)
			name = strings.ToLower(name)
			if !ok || seen[name] {
				return errors.New("ambiguous evidence object member")
			}
			seen[name] = true
		}
		if err := unambiguousJSON(d, depth+1); err != nil {
			return err
		}
	}
	_, err = d.Token()
	return err
}

// Each party signs the exact evidence JSON value bytes with its own role prefix.
// Verification keys come from operator configuration outside the evidence file.
func ReadEvidence(in io.Reader, counterKey, ownerKey string) (MonthEvidence, error) {
	b, err := io.ReadAll(io.LimitReader(in, maxEnvelopeBytes+1))
	if err != nil {
		return MonthEvidence{}, err
	}
	if len(b) > maxEnvelopeBytes {
		return MonthEvidence{}, errors.New("evidence envelope exceeds 32 MiB")
	}
	if err := unambiguousJSON(json.NewDecoder(bytes.NewReader(b)), 0); err != nil {
		return MonthEvidence{}, err
	}
	var env signedEnvelope
	if err := strictJSON(b, &env); err != nil {
		return MonthEvidence{}, err
	}
	digest := sha256.Sum256(env.Evidence)
	var prev []byte
	for _, v := range []struct {
		role, key string
		sig       []byte
	}{{"counters", counterKey, env.CountersSignature}, {"ownership", ownerKey, env.OwnershipSignature}} {
		key, err := hex.DecodeString(v.key)
		if err != nil || len(key) != ed25519.PublicKeySize || bytes.Equal(key, prev) || !ed25519.Verify(key, []byte("proxcloud:s3-period:v1:"+v.role+":"+hex.EncodeToString(digest[:])), v.sig) {
			return MonthEvidence{}, errors.New("independent counter and ownership signatures required")
		}
		prev = key
	}
	var e MonthEvidence
	if err := strictJSON(env.Evidence, &e); err != nil {
		return MonthEvidence{}, err
	}
	if len(e.Events) > maxMonthEvents {
		return MonthEvidence{}, errors.New("period exceeds 50,000 eligible events")
	}
	return e, nil
}

func (l *Ledger) snapshot(ctx context.Context, tx pgx.Tx, month string) ([]observation, string, error) {
	start, err := ParseMonth(month)
	if err != nil {
		return nil, "", err
	}
	// SHARE also fences an older replay binary, which does not know about seals.
	if _, err = tx.Exec(ctx, `LOCK TABLE s3_gateway_usage IN SHARE MODE`); err != nil {
		return nil, "", err
	}
	return l.readObservations(ctx, tx, start)
}

type observationReader interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

// A single SELECT is a consistent point-in-time view for unsigned preflight.
// Seal/post still hold their existing table lock through the subsequent writes.
func (l *Ledger) readObservations(ctx context.Context, q observationReader, start time.Time) ([]observation, string, error) {
	rows, err := q.Query(ctx, `SELECT event_id::text,bucket,COALESCE(resource_id,''),COALESCE(project_id,''),CASE WHEN `+classAExpr+` THEN 'A' ELSE 'B' END,started_at,method='GET',`+responseBytesExpr+` FROM s3_gateway_usage WHERE service_id=$1 AND started_at >= $2 AND started_at < $3 ORDER BY event_id LIMIT $4`, l.serviceID, start, start.AddDate(0, 1, 0), maxMonthEvents+1)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	h := sha256.New()
	enc := json.NewEncoder(h)
	var obs []observation
	for rows.Next() {
		var r observation
		if err := rows.Scan(&r.id, &r.bucket, &r.generation, &r.project, &r.class, &r.started, &r.get, &r.response); err != nil {
			return nil, "", err
		}
		r.started = r.started.UTC()
		obs = append(obs, r)
		if len(obs) > maxMonthEvents {
			return nil, "", errors.New("period exceeds 50,000 eligible events")
		}
		if err := enc.Encode([]any{r.id, r.bucket, r.generation, r.project, r.class, r.started, r.get, r.response}); err != nil {
			return nil, "", err
		}
	}
	return obs, hex.EncodeToString(h.Sum(nil)), rows.Err()
}

// Seal independently verifies and records the first closed-month projection.
// CLI passes the authenticated envelope here, never a tenant-facing DTO.
func (l *Ledger) Seal(ctx context.Context, in io.Reader, counterKey, ownerKey string) (Period, error) {
	e, err := ReadEvidence(in, counterKey, ownerKey)
	if err != nil {
		return Period{}, err
	}
	var result Period
	err = l.db.WithTx(ctx, func(ctx context.Context) error {
		tx, err := l.db.Tx(ctx)
		if err != nil {
			return err
		}
		obs, snapshot, err := l.snapshot(ctx, tx, e.Month)
		if err != nil {
			return err
		}
		var now time.Time
		if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
			return err
		}
		result, err = verifyMonth(l.serviceID, e, now, obs)
		if err != nil {
			return err
		}
		body, err := json.Marshal(result)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO s3_verified_period(service_id,month,evidence,snapshot,projection) VALUES($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`, l.serviceID, e.Month, result.EvidenceSHA256, snapshot, body)
		if err != nil || tag.RowsAffected() == 1 {
			return err
		}
		var same bool
		err = tx.QueryRow(ctx, `SELECT evidence=$3 AND snapshot=$4 FROM s3_verified_period WHERE service_id=$1 AND month=$2`, l.serviceID, e.Month, result.EvidenceSHA256, snapshot).Scan(&same)
		if err == nil && !same {
			return errors.New("month already sealed with different evidence; reconcile manually")
		}
		return err
	})
	return result, err
}

// PostVerified calls apply inside the same transaction as the unique posting
// receipt. Digest confirmation and payer scope are mandatory. A retry after
// commit returns the original bill ID; a different plan cannot charge it again.
func (l *Ledger) PostVerified(ctx context.Context, month, digest, payer, plan string, apply func(context.Context, Period) (string, error)) (string, error) {
	if !validDigest(digest) || payer == "" || plan == "" {
		return "", errors.New("exact seal digest, payer and plan are required")
	}
	var bill string
	err := l.db.WithTx(ctx, func(ctx context.Context) error {
		tx, err := l.db.Tx(ctx)
		if err != nil {
			return err
		}
		var sealed, snapshot string
		var projection []byte
		err = tx.QueryRow(ctx, `SELECT evidence,snapshot,projection FROM s3_verified_period WHERE service_id=$1 AND month=$2 FOR UPDATE`, l.serviceID, month).Scan(&sealed, &snapshot, &projection)
		if errors.Is(err, pgx.ErrNoRows) {
			return errors.New("month not sealed")
		}
		if err != nil {
			return err
		}
		if digest != sealed {
			return errors.New("seal digest differs")
		}
		var postedPlan string
		err = tx.QueryRow(ctx, `SELECT plan,bill FROM s3_period_posting WHERE service_id=$1 AND month=$2 AND payer=$3`, l.serviceID, month, payer).Scan(&postedPlan, &bill)
		if err == nil {
			if plan != postedPlan {
				return errors.New("payer already posted with another plan")
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		_, current, err := l.snapshot(ctx, tx, month)
		if err != nil {
			return err
		}
		if current != snapshot {
			return errors.New("ledger changed after seal; manual reconciliation required")
		}
		var p Period
		if err := json.Unmarshal(projection, &p); err != nil {
			return err
		}
		if p.Provider != l.serviceID || p.Month != month || p.EvidenceSHA256 != digest {
			return errors.New("stored projection identity differs")
		}
		var own []PeriodLine
		for _, g := range p.Lines {
			if g.Payer == payer {
				own = append(own, g)
			}
		}
		if len(own) == 0 {
			return errors.New("no verified usage for selected payer")
		}
		p.Lines = own
		bill, err = apply(ctx, p)
		if err != nil {
			return err
		}
		if bill == "" {
			return errors.New("posting produced no open bill")
		}
		_, err = tx.Exec(ctx, `INSERT INTO s3_period_posting(service_id,month,payer,plan,bill) VALUES($1,$2,$3,$4,$5)`, l.serviceID, month, payer, plan, bill)
		return err
	})
	return bill, err
}
