package s3meter

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"io"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// maxEvidenceRow bounds one event, and the members before the events.
const maxEvidenceRow = 4096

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

func decodeRow(raw []byte, dest any) error {
	if len(raw) > maxEvidenceRow {
		return errors.New("evidence row over 4 KiB")
	}
	if err := unambiguousJSON(json.NewDecoder(bytes.NewReader(raw)), 0); err != nil {
		return err
	}
	return strictJSON(raw, dest)
}

// readMonth reads a MonthEvidence whose opening brace is already read, without keeping its events: head gets the members
// before them, event gets each one. read runs whenever the bytes up to the decoder's position are done with.
func readMonth(dec *json.Decoder, read func(), head func(MonthEvidence) error, event func(IndependentEvent) error) error {
	members := []byte("{")
	for {
		if !dec.More() {
			return errors.New("evidence needs its events")
		}
		name, err := dec.Token()
		if err != nil {
			return err
		}
		if name == "events" {
			break
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return err
		}
		key, err := json.Marshal(name)
		if err != nil {
			return err
		}
		if members = append(append(append(append(members, key...), ':'), raw...), ','); len(members) > maxEvidenceRow {
			return errors.New("evidence header over 4 KiB")
		}
	}
	var e MonthEvidence
	if err := decodeRow(append(bytes.TrimSuffix(members, []byte(",")), '}'), &e); err != nil {
		return err
	}
	if e.Events != nil {
		return errors.New("ambiguous evidence object member")
	}
	if err := head(e); err != nil {
		return err
	}
	if t, err := dec.Token(); err != nil || t != json.Delim('[') {
		return errors.New("evidence events must be an array")
	}
	for last := ""; dec.More(); {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return err
		}
		var v IndependentEvent
		if err := decodeRow(raw, &v); err != nil {
			return err
		}
		if v.ID <= last {
			return errors.New("evidence events must be in ascending eventId order, each once")
		}
		last = v.ID
		if err := event(v); err != nil {
			return err
		}
		read()
	}
	if _, err := dec.Token(); err != nil {
		return err
	}
	if t, err := dec.Token(); err != nil || t != json.Delim('}') {
		return errors.New("events must be the last member of the evidence")
	}
	read()
	return nil
}

func endOfInput(dec *json.Decoder) error {
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("expected a single JSON value")
	}
	return nil
}

// readEnvelope reads signed evidence of any size. Each party signs the exact evidence JSON value bytes with its own role
// prefix; the keys come from operator configuration outside the evidence file. head and event see the content BEFORE the
// signatures are checked: their caller keeps nothing unless this returns nil.
func readEnvelope(in io.Reader, counterKey, ownerKey string, head func(MonthEvidence) error, event func(IndependentEvent) error) error {
	var pending bytes.Buffer // read by the decoder, not hashed or dropped yet
	dec := json.NewDecoder(io.TeeReader(bufio.NewReaderSize(in, 1<<20), &pending))
	digest, inside, done := sha256.New(), false, int64(0)
	read := func() {
		n := dec.InputOffset() - done
		done += n
		if b := pending.Next(int(n)); inside {
			digest.Write(b)
		}
	}
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return errors.New("expected a signed evidence envelope")
	}
	seen := map[json.Token]bool{}
	var counters, ownership []byte
	for dec.More() {
		name, err := dec.Token()
		if err != nil {
			return err
		}
		if seen[name] {
			return errors.New("ambiguous evidence object member")
		}
		seen[name] = true
		switch name {
		case "evidence":
			if t, err := dec.Token(); err != nil || t != json.Delim('{') {
				return errors.New("evidence must be an object")
			}
			read()
			inside = true
			digest.Write([]byte("{"))
			err = readMonth(dec, read, head, event)
			inside = false
		case "countersSignature":
			err = dec.Decode(&counters)
		case "ownershipSignature":
			err = dec.Decode(&ownership)
		default:
			err = errors.New("unknown envelope member")
		}
		if err != nil {
			return err
		}
	}
	if _, err := dec.Token(); err != nil {
		return err
	}
	if err := endOfInput(dec); err != nil {
		return err
	}
	if !seen["evidence"] {
		return errors.New("the envelope has no evidence")
	}
	sum := hex.EncodeToString(digest.Sum(nil))
	var prev []byte
	for _, v := range []struct {
		role, key string
		sig       []byte
	}{{"counters", counterKey, counters}, {"ownership", ownerKey, ownership}} {
		key, err := hex.DecodeString(v.key)
		if err != nil || len(key) != ed25519.PublicKeySize || bytes.Equal(key, prev) || !ed25519.Verify(key, []byte("proxcloud:s3-period:v1:"+v.role+":"+sum), v.sig) {
			return errors.New("independent counter and ownership signatures required")
		}
		prev = key
	}
	return nil
}

// ledgerMonth streams one month of the ledger in event ID order from a single SELECT, so from one point in time.
type ledgerMonth struct {
	rows   pgx.Rows
	digest hash.Hash
	enc    *json.Encoder
}

func (l *Ledger) readLedger(ctx context.Context, start time.Time) (*ledgerMonth, error) {
	// A bare event_id in ORDER BY is the text of the output, whose order depends on the collation of the database.
	rows, err := l.db.Pool.Query(ctx, `SELECT event_id::text,bucket,COALESCE(resource_id,''),COALESCE(project_id,''),CASE WHEN `+classAExpr+` THEN 'A' ELSE 'B' END,started_at,method='GET',`+responseBytesExpr+` FROM s3_gateway_usage WHERE service_id=$1 AND started_at >= $2 AND started_at < $3 ORDER BY s3_gateway_usage.event_id`, l.serviceID, start, start.AddDate(0, 1, 0))
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	return &ledgerMonth{rows: rows, digest: h, enc: json.NewEncoder(h)}, nil
}

func (m *ledgerMonth) next() (observation, bool, error) {
	var r observation
	if !m.rows.Next() {
		return r, false, m.rows.Err()
	}
	if err := m.rows.Scan(&r.id, &r.bucket, &r.generation, &r.project, &r.class, &r.started, &r.get, &r.response); err != nil {
		return r, false, err
	}
	r.started = r.started.UTC()
	return r, true, m.enc.Encode([]any{r.id, r.bucket, r.generation, r.project, r.class, r.started, r.get, r.response})
}

// Seal independently verifies and records the closed-month projection. What reaches the ledger afterwards is in neither
// signed archive: it is not billed and does not touch the seal. Until the first posting, newly signed evidence replaces it.
// CLI passes the authenticated envelope here, never a tenant-facing DTO.
func (l *Ledger) Seal(ctx context.Context, in io.Reader, counterKey, ownerKey string) (Period, error) {
	var m *monthVerifier
	var ledger *ledgerMonth
	defer func() {
		if ledger != nil {
			ledger.rows.Close()
		}
	}()
	err := readEnvelope(in, counterKey, ownerKey, func(e MonthEvidence) error {
		var now time.Time
		err := l.db.Pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now)
		if err != nil {
			return err
		}
		if m, err = newMonthVerifier(l.serviceID, e, now); err != nil {
			return err
		}
		ledger, err = l.readLedger(ctx, m.start)
		return err
	}, func(v IndependentEvent) error {
		r, ok, err := ledger.next()
		if err != nil {
			return err
		}
		if !ok {
			return errEventsDiffer
		}
		return m.add(v, r)
	})
	if err != nil {
		return Period{}, err
	}
	if _, more, err := ledger.next(); err != nil {
		return Period{}, err
	} else if more {
		return Period{}, errEventsDiffer
	}
	result, err := m.period()
	if err != nil {
		return Period{}, err
	}
	body, err := json.Marshal(result)
	if err != nil {
		return Period{}, err
	}
	return result, l.db.WithTx(ctx, func(ctx context.Context) error {
		tx, err := l.db.Tx(ctx)
		if err != nil {
			return err
		}
		args := []any{l.serviceID, result.Month, result.EvidenceSHA256, hex.EncodeToString(ledger.digest.Sum(nil)), body}
		tag, err := tx.Exec(ctx, `INSERT INTO s3_verified_period(service_id,month,evidence,snapshot,projection) VALUES($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`, args...)
		if err != nil || tag.RowsAffected() == 1 {
			return err
		}
		// PostVerified takes this row lock too, so the next statement sees its receipt.
		var same, posted bool
		if err := tx.QueryRow(ctx, `SELECT evidence=$3 FROM s3_verified_period WHERE service_id=$1 AND month=$2 FOR UPDATE`, args[:3]...).Scan(&same); err != nil || same {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM s3_period_posting WHERE service_id=$1 AND month=$2)`, args[:2]...).Scan(&posted); err != nil {
			return err
		}
		if posted {
			return errors.New("the month is already posted from other evidence; correct the bill by hand")
		}
		_, err = tx.Exec(ctx, `UPDATE s3_verified_period SET evidence=$3,snapshot=$4,projection=$5,sealed_at=now() WHERE service_id=$1 AND month=$2`, args...)
		return err
	})
}

// PostVerified calls apply inside the same transaction as the unique posting
// receipt. Digest confirmation and payer scope are mandatory. It posts what was
// sealed, whatever reached the ledger since. A retry after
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
		var sealed string
		var projection []byte
		err = tx.QueryRow(ctx, `SELECT evidence,projection FROM s3_verified_period WHERE service_id=$1 AND month=$2 FOR UPDATE`, l.serviceID, month).Scan(&sealed, &projection)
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
