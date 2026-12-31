package s3meter

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

// An ownership snapshot holds projects and buckets, not requests.
const maxOwners = 50000
const maxSnapshotBytes = 32 << 20

type funding struct {
	Project         string `json:"projectId"`
	Payer           string `json:"billingProfileId"`
	ProjectRevision string `json:"projectRevision"`
	FundingOrg      string `json:"fundingOrganizationId"`
	OrgRevision     string `json:"organizationRevision"`
}

type generation struct {
	Bucket     string    `json:"bucket"`
	Generation string    `json:"bucketResourceId"`
	Project    string    `json:"projectId"`
	From       time.Time `json:"from"`
	Until      time.Time `json:"until"`
}

type ownerSnapshot struct {
	Provider string       `json:"provider"`
	Month    string       `json:"month"`
	Observed time.Time    `json:"observedAt"`
	Funding  []funding    `json:"funding"`
	Buckets  []generation `json:"buckets"`
}

// CaptureOwners reads the primary's inventory and funding documents, never
// gateway usage. Keep both snapshots independently, outside the database.
func (l *Ledger) CaptureOwners(ctx context.Context, month string, out io.Writer) (time.Time, error) {
	start, err := ParseMonth(month)
	if err != nil {
		return time.Time{}, err
	}
	end := start.AddDate(0, 1, 0)
	s := ownerSnapshot{Provider: l.serviceID, Month: month, Buckets: []generation{}}
	err = pgx.BeginTxFunc(ctx, l.db.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		// Bracket acquisition of the snapshot so crossing midnight cannot
		// turn a late opening or an early closing into evidence.
		var earliest, latest time.Time
		var configured bool
		if err := tx.QueryRow(ctx, `SELECT statement_timestamp(), clock_timestamp(), EXISTS(SELECT 1 FROM "billingConfiguration")`).Scan(&earliest, &latest, &configured); err != nil {
			return err
		}
		if !configured {
			return errors.New("funding moves require configured native billing")
		}
		switch {
		case latest.Before(start):
			s.Observed = latest.UTC()
		case !earliest.Before(end):
			s.Observed = earliest.UTC()
		default:
			return errors.New("capture opening funding before the month or closing inventory after it")
		}
		// Only inherited funding depends on the organization's revision.
		rows, err := tx.Query(ctx, `SELECT p.id, COALESCE(NULLIF(p.doc->>'billingProfileId',''), o.doc->>'billingProfileId'),
			COALESCE(p.doc->>'billingMoveRevision','initial'), COALESCE(o.id,'-'),
			CASE WHEN o.id IS NULL THEN '-' ELSE COALESCE(o.doc->>'billingMoveRevision','initial') END
			FROM project p LEFT JOIN organization o ON o.id=p.doc->>'organizationId' AND COALESCE(p.doc->>'billingProfileId','')=''
			WHERE p.doc->'services' @> jsonb_build_array(jsonb_build_object('serviceId',$1::text))
			AND COALESCE(NULLIF(p.doc->>'billingProfileId',''), o.doc->>'billingProfileId','') <> '' ORDER BY p.id LIMIT $2`, l.serviceID, maxOwners+1)
		if err != nil {
			return err
		}
		s.Funding, err = pgx.CollectRows(rows, pgx.RowToStructByPos[funding])
		if err != nil || s.Observed.Before(start) {
			return err
		}
		// Retain creation and deletion instants at document precision. Never
		// substitute the current live row for a deleted generation of its name.
		rows, err = tx.Query(ctx, `WITH inventory AS (
			SELECT id, doc, to_jsonb($3::timestamptz) AS until FROM "cloudResource"
			WHERE doc->>'serviceId'=$1 AND doc->>'type'=$2
			UNION ALL SELECT doc->>'cloudResourceId', doc, doc->'deletedAt' FROM "cloudResourceHistory"
			WHERE doc->>'serviceId'=$1 AND doc->>'type'=$2 AND (doc->>'deletedAt' IS NULL OR pgdoc_ts(doc->>'deletedAt') >= $4)
		) SELECT doc->>'externalId', id, doc->>'projectId', doc->'createdAt', until FROM inventory
		WHERE doc #>> '{data,storageBackend}'='RUSTFS' AND (doc->>'createdAt' IS NULL OR pgdoc_ts(doc->>'createdAt') < $3)
		ORDER BY id LIMIT $5`, l.serviceID, cloud.TypeBucket, end, start, maxOwners+1)
		if err != nil {
			return err
		}
		s.Buckets, err = pgx.CollectRows(rows, pgx.RowToStructByPos[generation])
		return err
	})
	if err != nil {
		return time.Time{}, err
	}
	if _, _, err := s.index(); err != nil {
		return time.Time{}, err
	}
	return s.Observed, json.NewEncoder(out).Encode(s)
}

func (s ownerSnapshot) index() (map[string]funding, map[string][]generation, error) {
	if !archiveID.MatchString(s.Provider) || len(s.Funding) == 0 || len(s.Funding) > maxOwners || len(s.Buckets) > maxOwners {
		return nil, nil, errors.New("invalid ownership snapshot or missing funding")
	}
	projects := map[string]funding{}
	for _, f := range s.Funding {
		direct := f.FundingOrg == "-" && f.OrgRevision == "-"
		if !archiveID.MatchString(f.Project) || projects[f.Project].Project != "" || !archiveID.MatchString(f.Payer) ||
			!archiveID.MatchString(f.ProjectRevision) || (!direct && (!archiveID.MatchString(f.FundingOrg) || !archiveID.MatchString(f.OrgRevision))) {
			return nil, nil, errors.New("invalid or duplicate project funding")
		}
		projects[f.Project] = f
	}
	seen := map[string]bool{}
	buckets := map[string][]generation{}
	for _, g := range s.Buckets {
		if !bucketPattern.MatchString(g.Bucket) || !archiveID.MatchString(g.Generation) || seen[g.Generation] ||
			!archiveID.MatchString(g.Project) || g.From.IsZero() || !g.From.Before(g.Until) || g.Until.After(s.Observed) {
			return nil, nil, errors.New("invalid or duplicate bucket generation")
		}
		seen[g.Generation] = true
		buckets[g.Bucket] = append(buckets[g.Bucket], g)
	}
	for _, history := range buckets {
		sort.Slice(history, func(i, j int) bool { return history[i].From.Before(history[j].From) })
		for i := 1; i < len(history); i++ {
			if history[i].From.Before(history[i-1].Until) {
				return nil, nil, errors.New("overlapping bucket generations")
			}
		}
	}
	return projects, buckets, nil
}

func readOwnerSnapshot(in io.Reader, provider, month string) (ownerSnapshot, error) {
	var s ownerSnapshot
	b, err := io.ReadAll(io.LimitReader(in, maxSnapshotBytes+1))
	if err != nil || len(b) > maxSnapshotBytes ||
		unambiguousJSON(json.NewDecoder(bytes.NewReader(b)), 0) != nil || strictJSON(b, &s) != nil ||
		s.Provider != provider || s.Month != month || s.Observed.IsZero() {
		return ownerSnapshot{}, errors.New("invalid ownership snapshot for provider and month")
	}
	return s, nil
}

// OwnerExport counts the rows. The two unbilled counts name why a request got no
// owner; it stays in the archive, so the signed month still holds every request.
type OwnerExport struct {
	Events         int  `json:"matchedEvents"`
	WithoutBucket  int  `json:"unbilledWithoutBucket"`
	WithoutFunding int  `json:"unbilledWithoutFunding"`
	Complete       bool `json:"complete"`
}

// ExportOwners takes only event identity, request start and bucket name from
// the counter archive. The opening snapshot supplies the payer, never today's
// profile. A move and reversal still changes the funding revision. A request
// whose owner or payer is not proven gets a row without an owner: nobody is
// charged for it, and it does not hold the other payers.
func ExportOwners(ctx context.Context, provider, month string, now time.Time, counters, before, after io.Reader, out io.Writer) (OwnerExport, error) {
	start, err := closedMonth(provider, month, now)
	if err != nil {
		return OwnerExport{}, err
	}
	opening, err := readOwnerSnapshot(before, provider, month)
	if err != nil {
		return OwnerExport{}, err
	}
	closing, err := readOwnerSnapshot(after, provider, month)
	if err != nil {
		return OwnerExport{}, err
	}
	if !opening.Observed.Before(start) || len(opening.Buckets) != 0 || closing.Observed.Before(start.AddDate(0, 1, 0)) || closing.Observed.After(now) {
		return OwnerExport{}, errors.New("ownership snapshots must bracket the full UTC month")
	}
	initial, _, err := opening.index()
	if err != nil {
		return OwnerExport{}, err
	}
	final, buckets, err := closing.index()
	if err != nil {
		return OwnerExport{}, err
	}
	var report OwnerExport
	w := bufio.NewWriterSize(out, 1<<20)
	enc := json.NewEncoder(w)
	_, err = scanArchive(ctx, counters, func(c counterRow) error {
		v, err := c.event(provider, start)
		if err != nil {
			return err
		}
		report.Events++
		row := ownershipRow{Provider: provider, ID: v.ID, Started: v.Started, Bucket: v.Bucket}
		history := buckets[v.Bucket]
		i := sort.Search(len(history), func(i int) bool { return history[i].Until.After(v.Started) })
		if i == len(history) || history[i].From.After(v.Started) || history[i].Until.Before(v.Started.Add(time.Second)) {
			report.WithoutBucket++ // no single generation covers the whole request second
		} else if f, ok := initial[history[i].Project]; !ok || f != final[history[i].Project] {
			report.WithoutFunding++
		} else {
			row.Generation, row.Project, row.Payer = history[i].Generation, history[i].Project, f.Payer
		}
		return enc.Encode(row)
	})
	if err != nil {
		return OwnerExport{}, fmt.Errorf("counter archive: %w", err)
	}
	if report.Events == 0 {
		return OwnerExport{}, errors.New("empty counter archive provides no independent evidence")
	}
	return report, w.Flush()
}
