package s3meter

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"time"
)

// These are eligible-event exports of independent site measurements, not the
// HAProxy preview log. Never default a missing measurement or infer a payer.
type counterRow struct {
	Provider string    `json:"provider"`
	ID       string    `json:"eventId"`
	Started  time.Time `json:"startedAt"`
	Bucket   string    `json:"bucket"`
	Method   string    `json:"method"`
	Scope    string    `json:"scope"`
	Status   int       `json:"status"`
	Response *int64    `json:"gatewayGETBytes,string"`
	Payload  *int64    `json:"payloadGETBytes,string"`
}

type ownershipRow struct {
	Provider   string    `json:"provider"`
	ID         string    `json:"eventId"`
	Started    time.Time `json:"startedAt"`
	Bucket     string    `json:"bucket"`
	Generation string    `json:"bucketResourceId"`
	Project    string    `json:"projectId"`
	Payer      string    `json:"billingProfileId"`
}

var archiveID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,127}$`)

// scanArchive hashes the exact archive bytes, including line terminators.
// All error messages exclude row contents; rejected input can contain secrets.
func scanArchive[T any](ctx context.Context, input io.Reader, visit func(T) error) (string, error) {
	h := sha256.New()
	r := bufio.NewReaderSize(io.TeeReader(input, h), maxEvidenceRow)
	for n := 1; ; n++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		line, err := r.ReadSlice('\n')
		if err == io.EOF && len(line) == 0 {
			break
		}
		if err != nil || len(line) == 0 {
			return "", fmt.Errorf("row %d is unreadable, over 4 KiB, or missing its newline", n)
		}
		var v T
		if err := unambiguousJSON(json.NewDecoder(bytes.NewReader(line)), 0); err != nil {
			return "", fmt.Errorf("row %d: invalid or ambiguous JSON", n)
		}
		if err := strictJSON(line, &v); err != nil {
			return "", fmt.Errorf("row %d: invalid fields", n)
		}
		if err := visit(v); err != nil {
			return "", fmt.Errorf("row %d: %w", n, err)
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func closedMonth(provider, month string, now time.Time) (time.Time, error) {
	start, err := ParseMonth(month)
	if err != nil {
		return time.Time{}, err
	}
	if !archiveID.MatchString(provider) || now.Before(start.AddDate(0, 1, 0)) {
		return time.Time{}, errors.New("need a valid provider and closed UTC month")
	}
	return start, nil
}

func (c counterRow) event(provider string, start time.Time) (IndependentEvent, error) {
	if c.Provider != provider || !eventIDPattern.MatchString(c.ID) || !bucketPattern.MatchString(c.Bucket) ||
		c.Started.Before(start) || !c.Started.Before(start.AddDate(0, 1, 0)) || c.Started.Nanosecond() != 0 ||
		c.Status < 200 || c.Status >= 300 || (c.Scope != "bucket" && c.Scope != "object") {
		return IndependentEvent{}, errors.New("invalid counter identity, eligibility or period")
	}
	class := "B"
	switch c.Method {
	case "PUT", "POST":
		class = "A"
	case "GET":
		if c.Scope == "bucket" {
			class = "A"
		}
	case "DELETE", "HEAD":
	default:
		return IndependentEvent{}, errors.New("not an eligible method")
	}
	if c.Response == nil || c.Payload == nil || *c.Payload < 0 || *c.Response < *c.Payload || (c.Method != "GET" && *c.Response != 0) {
		return IndependentEvent{}, errors.New("invalid or missing independent byte counter")
	}
	return IndependentEvent{ID: c.ID, Bucket: c.Bucket, Started: c.Started.UTC(), Class: class, GatewayGETBytes: c.Response, PayloadGETBytes: c.Payload}, nil
}

func validOwnership(o ownershipRow, provider string) error {
	if o.Provider != provider {
		return errors.New("ownership of another provider")
	}
	if o.Generation == "" && o.Project == "" && o.Payer == "" {
		return nil // no proven owner: signed as such, never billed
	}
	if !archiveID.MatchString(o.Project) || !archiveID.MatchString(o.Payer) || !archiveID.MatchString(o.Generation) {
		return errors.New("invalid ownership identifiers")
	}
	return nil
}

type DraftReport struct {
	Events   int  `json:"matchedEvents"`
	Unbilled int  `json:"unbilledEvents"` // in the draft without an owner
	Complete bool `json:"complete"`       // only the independent authorities can attest
}

// DraftMonth writes an INCOMPLETE, unsigned MonthEvidence with exactly the
// seal command's inner schema, one event per line in ID order. Even equal,
// nonempty input sets cannot prove a closed period is complete. Only the
// independent authorities can assert it. dir takes private temporary files;
// out is private staging: publish only on success.
func DraftMonth(ctx context.Context, provider, month string, now time.Time, counters, owners io.Reader, dir string, out io.Writer) (DraftReport, error) {
	start, err := closedMonth(provider, month, now)
	if err != nil {
		return DraftReport{}, err
	}
	events := &sorter[IndependentEvent]{dir: dir, id: func(v IndependentEvent) string { return v.ID }}
	defer events.close()
	e := MonthEvidence{Version: 1, Provider: provider, Month: month, Complete: false}
	e.CounterArchive, err = scanArchive(ctx, counters, func(c counterRow) error {
		v, err := c.event(provider, start)
		if err != nil {
			return err
		}
		return events.add(v)
	})
	if err == nil {
		err = events.merge()
	}
	if err != nil {
		return DraftReport{}, fmt.Errorf("counter archive: %w", err)
	}
	if events.count == 0 {
		return DraftReport{}, errors.New("empty counter archive provides no independent evidence")
	}
	owned := &sorter[ownershipRow]{dir: dir, id: func(o ownershipRow) string { return o.ID }}
	defer owned.close()
	e.OwnershipArchive, err = scanArchive(ctx, owners, func(o ownershipRow) error {
		if err := validOwnership(o, provider); err != nil {
			return err
		}
		return owned.add(o)
	})
	if err == nil {
		err = owned.merge()
	}
	if err != nil {
		return DraftReport{}, fmt.Errorf("ownership archive: %w", err)
	}
	if events.count != owned.count {
		return DraftReport{}, errors.New("the archives do not hold the same events")
	}
	w := bufio.NewWriterSize(out, 1<<20)
	x, err := newEvidenceWriter(w, e, "\n")
	if err != nil {
		return DraftReport{}, err
	}
	var report DraftReport
	byGeneration := ownerIndex{}
	for {
		if err := ctx.Err(); err != nil {
			return DraftReport{}, err
		}
		v, ok, err := events.next()
		if err != nil {
			return DraftReport{}, fmt.Errorf("counter archive: %w", err)
		}
		if !ok {
			break
		}
		o, ok, err := owned.next()
		if err != nil {
			return DraftReport{}, fmt.Errorf("ownership archive: %w", err)
		}
		if !ok || v.ID != o.ID || !v.Started.Equal(o.Started) || v.Bucket != o.Bucket {
			return DraftReport{}, errors.New("no unique matching counter identity, bucket and second")
		}
		v.Generation, v.Project, v.Payer = o.Generation, o.Project, o.Payer
		if err := byGeneration.check(v); err != nil {
			return DraftReport{}, err
		}
		if v.unowned() {
			report.Unbilled++
		}
		if err := x.add(v); err != nil {
			return DraftReport{}, err
		}
	}
	report.Events = x.events
	return report, errors.Join(x.close(), w.Flush())
}

// ownerIndex holds bucket, project and payer of each bucket generation: they never change within a month.
type ownerIndex map[string][3]string

func (x ownerIndex) check(v IndependentEvent) error {
	if v.unowned() {
		return nil
	}
	owner := [3]string{v.Bucket, v.Project, v.Payer}
	if old, ok := x[v.Generation]; ok && old != owner {
		return errors.New("conflicting bucket generation ownership")
	}
	x[v.Generation] = owner
	return nil
}
