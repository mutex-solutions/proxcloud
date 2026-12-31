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
func scanArchive[T any](ctx context.Context, input io.Reader, limit int, visit func(T) error) (string, error) {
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
		if n > limit {
			return "", fmt.Errorf("archive exceeds %d rows", limit)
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

func readCounters(ctx context.Context, counters io.Reader, provider string, start time.Time) (map[string]IndependentEvent, string, error) {
	events := map[string]IndependentEvent{}
	digest, err := scanArchive(ctx, counters, maxMonthEvents, func(c counterRow) error {
		v, err := c.event(provider, start)
		if err != nil {
			return err
		}
		if _, ok := events[c.ID]; ok {
			return errors.New("duplicate counter event")
		}
		events[c.ID] = v
		return nil
	})
	if err != nil {
		return nil, "", fmt.Errorf("counter archive: %w", err)
	}
	if len(events) == 0 {
		return nil, "", errors.New("empty counter archive provides no independent evidence")
	}
	return events, digest, nil
}

// DraftMonth emits an INCOMPLETE, unsigned MonthEvidence with exactly the
// seal command's inner schema. Even equal, nonempty input sets cannot prove
// a closed period is complete. Only the independent authorities can assert it.
func DraftMonth(ctx context.Context, provider, month string, now time.Time, counters, owners io.Reader) (MonthEvidence, error) {
	start, err := closedMonth(provider, month, now)
	if err != nil {
		return MonthEvidence{}, err
	}
	events, digest, err := readCounters(ctx, counters, provider, start)
	if err != nil {
		return MonthEvidence{}, err
	}
	e := MonthEvidence{Version: 1, Provider: provider, Month: month, CounterArchive: digest, Complete: false}
	byGeneration := map[string][3]string{}
	e.OwnershipArchive, err = scanArchive(ctx, owners, maxMonthEvents, func(o ownershipRow) error {
		v, ok := events[o.ID]
		if !ok || o.Provider != provider || !v.Started.Equal(o.Started) || v.Bucket != o.Bucket {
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
	sort.Slice(e.Events, func(i, j int) bool { return e.Events[i].ID < e.Events[j].ID })
	return e, nil
}
