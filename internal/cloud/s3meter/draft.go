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
	"sort"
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
	limited := &io.LimitedReader{R: input, N: maxEnvelopeBytes + 1}
	h := sha256.New()
	r := bufio.NewReaderSize(io.TeeReader(limited, h), 4096)
	for n := 1; ; n++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		line, err := r.ReadSlice('\n')
		if err == io.EOF && len(line) == 0 {
			break
		}
		if n > maxMonthEvents {
			return "", errors.New("archive exceeds 50,000 rows")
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
	if limited.N == 0 {
		return "", errors.New("archive exceeds 32 MiB")
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// DraftMonth emits an INCOMPLETE, unsigned MonthEvidence with exactly the
// seal command's inner schema. Even equal, nonempty input sets cannot prove
// a closed period is complete. Only the independent authorities can assert it.
func DraftMonth(ctx context.Context, provider, month string, now time.Time, counters, owners io.Reader) (MonthEvidence, error) {
	start, err := ParseMonth(month)
	if err != nil {
		return MonthEvidence{}, err
	}
	end := start.AddDate(0, 1, 0)
	if !archiveID.MatchString(provider) || now.Before(end) {
		return MonthEvidence{}, errors.New("need a valid provider and closed UTC month")
	}
	valid := func(site, id, bucket string, ts time.Time) bool {
		return site == provider && eventIDPattern.MatchString(id) && bucketPattern.MatchString(bucket) && !ts.Before(start) && ts.Before(end) && ts.Nanosecond() == 0
	}
	events := map[string]IndependentEvent{}
	e := MonthEvidence{Version: 1, Provider: provider, Month: month, Events: []IndependentEvent{}, Complete: false}
	e.CounterArchive, err = scanArchive(ctx, counters, func(c counterRow) error {
		if !valid(c.Provider, c.ID, c.Bucket, c.Started) || c.Status < 200 || c.Status >= 300 || (c.Scope != "bucket" && c.Scope != "object") {
			return errors.New("invalid counter identity, eligibility or period")
		}
		if _, ok := events[c.ID]; ok {
			return errors.New("duplicate counter event")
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
			return errors.New("not an eligible method")
		}
		if c.Response == nil || c.Payload == nil || *c.Payload < 0 || *c.Response < *c.Payload || (c.Method != "GET" && *c.Response != 0) {
			return errors.New("invalid or missing independent byte counter")
		}
		events[c.ID] = IndependentEvent{ID: c.ID, Bucket: c.Bucket, Started: c.Started.UTC(), Class: class, GatewayGETBytes: c.Response, PayloadGETBytes: c.Payload}
		return nil
	})
	if err != nil {
		return MonthEvidence{}, fmt.Errorf("counter archive: %w", err)
	}
	byGeneration := map[string][3]string{}
	e.OwnershipArchive, err = scanArchive(ctx, owners, func(o ownershipRow) error {
		v, ok := events[o.ID]
		if !ok || !valid(o.Provider, o.ID, o.Bucket, o.Started) || !v.Started.Equal(o.Started) || v.Bucket != o.Bucket {
			return errors.New("no unique matching counter identity, bucket and second")
		}
		if !archiveID.MatchString(o.Project) || !archiveID.MatchString(o.Payer) || !archiveID.MatchString(o.Generation) {
			return errors.New("invalid ownership identifiers")
		}
		owner := [3]string{o.Bucket, o.Project, o.Payer}
		if old, ok := byGeneration[o.Generation]; ok && old != owner {
			return errors.New("conflicting bucket generation ownership")
		}
		byGeneration[o.Generation] = owner
		v.Project = o.Project
		v.Payer = o.Payer
		v.Generation = o.Generation
		e.Events = append(e.Events, v)
		delete(events, o.ID)
		return nil
	})
	if err != nil {
		return MonthEvidence{}, fmt.Errorf("ownership archive: %w", err)
	}
	if len(events) != 0 {
		return MonthEvidence{}, errors.New("missing independent ownership events")
	}
	if len(e.Events) == 0 {
		return MonthEvidence{}, errors.New("two empty archives provide no independent evidence")
	}
	sort.Slice(e.Events, func(i, j int) bool { return e.Events[i].ID < e.Events[j].ID })
	return e, nil
}
