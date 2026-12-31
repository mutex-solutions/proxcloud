package s3meter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"sort"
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
	b, err := io.ReadAll(io.LimitReader(in, maxEnvelopeBytes+1))
	if err != nil {
		return DraftCheck{}, err
	}
	if len(b) > maxEnvelopeBytes {
		return DraftCheck{}, errors.New("draft exceeds 32 MiB")
	}
	var e MonthEvidence
	if unambiguousJSON(json.NewDecoder(bytes.NewReader(b)), 0) != nil || strictJSON(b, &e) != nil {
		return DraftCheck{}, errors.New("invalid or ambiguous draft JSON")
	}
	if err := validateDraft(l.serviceID, start, e); err != nil {
		return DraftCheck{}, err
	}
	obs, _, err := l.readObservations(ctx, l.db.Pool, start)
	if err != nil {
		return DraftCheck{}, err
	}
	return compareDraft(e, obs), nil
}

func validateDraft(provider string, start time.Time, e MonthEvidence) error {
	if e.Complete || e.Version != 1 || e.Provider != provider || e.Month != start.Format("2006-01") || len(e.Events) == 0 || len(e.Events) > maxMonthEvents || !validDigest(e.CounterArchive) || !validDigest(e.OwnershipArchive) || e.CounterArchive == e.OwnershipArchive {
		return errors.New("expected an incomplete operator draft for this provider and month")
	}
	end := start.AddDate(0, 1, 0)
	seen := map[string]bool{}
	owners := map[string][3]string{}
	for _, v := range e.Events {
		if !eventIDPattern.MatchString(v.ID) || seen[v.ID] {
			return errors.New("invalid or duplicate draft event ID")
		}
		seen[v.ID] = true
		if v.Started.Nanosecond() != 0 || v.Started.Before(start) || !v.Started.Before(end) {
			return errors.New("draft event outside request-start UTC month or not a whole second")
		}
		if !bucketPattern.MatchString(v.Bucket) || !archiveID.MatchString(v.Project) || !archiveID.MatchString(v.Generation) || !archiveID.MatchString(v.Payer) || (v.Class != "A" && v.Class != "B") || v.PayloadGETBytes == nil || v.GatewayGETBytes == nil || *v.PayloadGETBytes < 0 || *v.PayloadGETBytes > *v.GatewayGETBytes {
			return errors.New("invalid draft event fields")
		}
		owner := [3]string{v.Bucket, v.Project, v.Payer}
		if prev, ok := owners[v.Generation]; ok && prev != owner {
			return errors.New("conflicting draft bucket generation ownership")
		}
		owners[v.Generation] = owner
	}
	return nil
}

func compareDraft(e MonthEvidence, obs []observation) DraftCheck {
	r := DraftCheck{Provider: e.Provider, Month: e.Month, LedgerEvents: len(obs), DraftEvents: len(e.Events), Samples: []DraftFinding{}}
	draft := make(map[string]IndependentEvent, len(e.Events))
	for _, v := range e.Events {
		draft[v.ID] = v
	}
	add := func(id, reason string) {
		if len(r.Samples) < 10 {
			r.Samples = append(r.Samples, DraftFinding{id, reason})
		}
	}
	for _, o := range obs {
		v, ok := draft[o.id]
		if !ok {
			r.LedgerOnly++
			add(o.id, "ledger_only")
			continue
		}
		delete(draft, o.id)
		var reason string
		switch {
		case o.project == "" || o.generation == "":
			reason = "ledger_unattributed"
		case v.Project != o.project || v.Generation != o.generation || v.Bucket != o.bucket:
			reason = "bucket_or_project"
		case !v.Started.Equal(o.started) || v.Class != o.class:
			reason = "time_or_class"
		case !bytesConsistent(v, o):
			reason = "byte_counters"
		default:
			r.MatchedEvents++
			continue
		}
		r.Conflicting++
		add(o.id, reason)
	}
	r.DraftOnly = len(draft)
	if len(r.Samples) < 10 && len(draft) > 0 {
		ids := make([]string, 0, len(draft))
		for id := range draft {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids[:min(len(ids), 10-len(r.Samples))] {
			add(id, "draft_only")
		}
	}
	r.LedgerFieldsMatch = r.LedgerOnly == 0 && r.DraftOnly == 0 && r.Conflicting == 0
	return r
}
