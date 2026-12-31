package s3meter

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"
)

type DraftFinding struct {
	EventID string `json:"eventId"`
	Reason  string `json:"reason"`
}
type DraftCheck struct {
	Provider          string         `json:"provider"`
	Month             string         `json:"month"`
	LedgerEvents      int            `json:"ledgerEvents"`
	DraftEvents       int            `json:"draftEvents"`
	MatchedEvents     int            `json:"matchedEvents"`
	LedgerOnly        int            `json:"ledgerOnly"`
	DraftOnly         int            `json:"draftOnly"`
	Conflicting       int            `json:"conflicting"`
	Unbilled          int            `json:"unbilledEvents"` // draft events without an owner
	LedgerFieldsMatch bool           `json:"ledgerFieldsMatch"`
	Samples           []DraftFinding `json:"samples"`
}

// CheckDraft is read-only. Neither a matching set nor an archived digest proves
// independent source coverage. Do not use this result in the posting gate.
func (l *Ledger) CheckDraft(ctx context.Context, month string, in io.Reader) (DraftCheck, error) {
	start, err := ParseMonth(month)
	if err != nil {
		return DraftCheck{}, err
	}
	if time.Now().UTC().Before(start.AddDate(0, 1, 0)) {
		return DraftCheck{}, errors.New("check-draft requires a closed UTC month")
	}
	ledger, err := l.readLedger(ctx, start)
	if err != nil {
		return DraftCheck{}, err
	}
	defer ledger.rows.Close()
	return checkDraft(l.serviceID, start, in, ledger.next)
}

func checkDraft(provider string, start time.Time, in io.Reader, next func() (observation, bool, error)) (DraftCheck, error) {
	r := DraftCheck{Provider: provider, Month: start.Format("2006-01"), Samples: []DraftFinding{}}
	end := start.AddDate(0, 1, 0)
	owners := ownerIndex{}
	o, more, err := next()
	if err != nil {
		return DraftCheck{}, err
	}
	// ledgerUntil passes the ledger events before id; "" is all that remain.
	ledgerUntil := func(id string) error {
		for more && (id == "" || o.id < id) {
			r.LedgerOnly++
			r.sample(o.id, "ledger_only")
			if o, more, err = next(); err != nil {
				return err
			}
		}
		return nil
	}
	dec := json.NewDecoder(bufio.NewReaderSize(in, 1<<20))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return DraftCheck{}, errors.New("invalid draft JSON")
	}
	err = readMonth(dec, func() {}, func(e MonthEvidence) error {
		if e.Complete || e.Version != 1 || e.Provider != provider || e.Month != r.Month || !validDigest(e.CounterArchive) || !validDigest(e.OwnershipArchive) || e.CounterArchive == e.OwnershipArchive {
			return errors.New("expected an incomplete operator draft for this provider and month")
		}
		return nil
	}, func(v IndependentEvent) error {
		if !eventIDPattern.MatchString(v.ID) {
			return errors.New("invalid draft event ID")
		}
		if v.Started.Nanosecond() != 0 || v.Started.Before(start) || !v.Started.Before(end) {
			return errors.New("draft event outside request-start UTC month or not a whole second")
		}
		if !bucketPattern.MatchString(v.Bucket) || (!v.unowned() && (!archiveID.MatchString(v.Project) || !archiveID.MatchString(v.Generation) || !archiveID.MatchString(v.Payer))) || (v.Class != "A" && v.Class != "B") || v.PayloadGETBytes == nil || v.GatewayGETBytes == nil || *v.PayloadGETBytes < 0 || *v.PayloadGETBytes > *v.GatewayGETBytes {
			return errors.New("invalid draft event fields")
		}
		if err := owners.check(v); err != nil {
			return err
		}
		if err := ledgerUntil(v.ID); err != nil {
			return err
		}
		r.DraftEvents++
		if v.unowned() {
			r.Unbilled++
		}
		if !more || o.id != v.ID {
			r.DraftOnly++
			r.sample(v.ID, "draft_only")
			return nil
		}
		if reason := draftConflict(v, o); reason != "" {
			r.Conflicting++
			r.sample(v.ID, reason)
		} else {
			r.MatchedEvents++
		}
		var err error
		o, more, err = next()
		return err
	})
	if err == nil {
		err = endOfInput(dec)
	}
	if err == nil && r.DraftEvents == 0 {
		err = errors.New("the draft has no events")
	}
	if err == nil {
		err = ledgerUntil("")
	}
	if err != nil {
		return DraftCheck{}, err
	}
	r.LedgerEvents = r.LedgerOnly + r.Conflicting + r.MatchedEvents
	r.LedgerFieldsMatch = r.LedgerOnly == 0 && r.DraftOnly == 0 && r.Conflicting == 0
	return r, nil
}

func (r *DraftCheck) sample(id, reason string) {
	if len(r.Samples) < 10 {
		r.Samples = append(r.Samples, DraftFinding{id, reason})
	}
}

func draftConflict(v IndependentEvent, o observation) string {
	switch {
	case !v.unowned() && (o.project == "" || o.generation == ""):
		return "ledger_unattributed"
	case v.Bucket != o.bucket, !v.unowned() && (v.Project != o.project || v.Generation != o.generation):
		return "bucket_or_project"
	case !v.Started.Equal(o.started) || v.Class != o.class:
		return "time_or_class"
	case !bytesConsistent(v, o):
		return "byte_counters"
	}
	return ""
}
