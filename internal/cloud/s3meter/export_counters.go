package s3meter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"time"
)

// The site's HTTP observer journals the exchange and the downstream GET
// delivery separately. Neither stream contains headers, targets or body data.
type exchange struct {
	ID       string    `json:"eventId"`
	Started  time.Time `json:"startedAt"`
	Bucket   string    `json:"bucket"`
	Method   string    `json:"method"`
	Scope    string    `json:"scope"`
	Status   int       `json:"status"`
	Response *int64    `json:"responseBytes"`
}

type delivery struct {
	ID      string    `json:"eventId"`
	Started time.Time `json:"startedAt"`
	Outcome string    `json:"outcome"`
	Body    *int64    `json:"bodyBytes"`
}

// Sequence numbers are allocated at the source, not reconstructed from the
// file. The final record advances the request-start watermark after drain.
func scanJournal[T any](ctx context.Context, in io.Reader, provider, source string, start time.Time, visit func(T) error) error {
	type record struct {
		Provider  string `json:"provider"`
		Source    string `json:"source"`
		Sequence  int    `json:"seq"`
		Entry     *T     `json:"entry"`
		Watermark *struct {
			From  time.Time `json:"from"`
			Until time.Time `json:"until"`
		} `json:"watermark"`
	}
	seq, drained := 0, false
	_, err := scanArchive(ctx, in, maxMonthEvents+1, func(r record) error {
		seq++
		if drained || r.Provider != provider || r.Source != source || r.Sequence != seq || (r.Entry == nil) == (r.Watermark == nil) {
			return errors.New("wrong source, sequence gap or invalid journal record")
		}
		if w := r.Watermark; w != nil {
			if !w.From.Equal(start) || !w.Until.Equal(start.AddDate(0, 1, 0)) {
				return errors.New("wrong source watermark interval")
			}
			drained = true
			return nil
		}
		return visit(*r.Entry)
	})
	if err == nil && !drained {
		return errors.New("missing full-month source watermark")
	}
	return err
}

type CounterExport struct {
	Source          string `json:"source"`
	Month           string `json:"month"`
	MeasuredGETs    int    `json:"measuredGETs"`
	InterruptedGETs int    `json:"interruptedGETs"`
	Counters
	PayloadGETBytes int64 `json:"payloadGETBytes,string"`
	Complete        bool  `json:"complete"` // only the independent authorities can attest
}

// ExportCounters projects the two journals into draft's counter archive.
// out is private staging: publish only on success, including both watermarks.
func ExportCounters(ctx context.Context, provider, month, source string, now time.Time, requests, deliveries io.Reader, out io.Writer) (CounterExport, error) {
	start, err := closedMonth(provider, month, now)
	if err != nil {
		return CounterExport{}, err
	}
	if !archiveID.MatchString(source) {
		return CounterExport{}, errors.New("invalid observation source")
	}
	bodies := map[string]delivery{}
	err = scanJournal(ctx, deliveries, provider, source, start, func(d delivery) error {
		if !eventIDPattern.MatchString(d.ID) || bodies[d.ID].ID != "" || d.Body == nil || *d.Body < 0 || (d.Outcome != "finished" && d.Outcome != "interrupted") {
			return errors.New("invalid, duplicate or unmeasured GET delivery")
		}
		bodies[d.ID] = d
		return nil
	})
	if err != nil {
		return CounterExport{}, fmt.Errorf("deliveries: %w", err)
	}
	report := CounterExport{Source: source, Month: month, MeasuredGETs: len(bodies)}
	seen := map[string]bool{}
	enc := json.NewEncoder(out)
	err = scanJournal(ctx, requests, provider, source, start, func(x exchange) error {
		if seen[x.ID] || x.Response == nil || *x.Response < 0 {
			return errors.New("duplicate exchange or missing response measurement")
		}
		seen[x.ID] = true
		c := counterRow{Provider: provider, ID: x.ID, Started: x.Started.UTC(), Bucket: x.Bucket, Method: x.Method, Scope: x.Scope, Status: x.Status}
		if x.Method == "GET" {
			d, ok := bodies[x.ID]
			if !ok || !d.Started.Equal(x.Started) {
				return errors.New("no matching GET delivery at request start")
			}
			delete(bodies, x.ID)
			if d.Outcome == "interrupted" {
				report.InterruptedGETs++
			}
			c.Response, c.Payload = x.Response, d.Body
		} else {
			// These dimensions are GET-only, even if a POST returned a body.
			c.Response, c.Payload = new(int64), new(int64)
		}
		v, err := c.event(provider, start)
		if err != nil {
			return err
		}
		if v.Class == "A" {
			report.RequestsA++
		} else {
			report.RequestsB++
		}
		if math.MaxInt64-report.GatewayResponseBytes < *c.Response {
			return errors.New("response byte total overflow")
		}
		report.GatewayResponseBytes += *c.Response
		report.PayloadGETBytes += *c.Payload
		return enc.Encode(c)
	})
	if err != nil {
		return CounterExport{}, fmt.Errorf("exchanges: %w", err)
	}
	if len(seen) == 0 || len(bodies) != 0 {
		return CounterExport{}, errors.New("empty exchange journal or unmatched GET deliveries")
	}
	return report, nil
}
