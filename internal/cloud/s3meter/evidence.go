package s3meter

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"time"
)

// MonthEvidence is supplied by a trusted, independent operator pipeline, never
// by tenants. The record join, not matching aggregate sums, proves attribution.
type MonthEvidence struct {
	Version          int                `json:"version"`
	Provider         string             `json:"provider"`
	Month            string             `json:"month"`
	CounterArchive   string             `json:"counterArchiveSHA256"`
	OwnershipArchive string             `json:"ownershipArchiveSHA256"`
	Complete         bool               `json:"complete"`
	Events           []IndependentEvent `json:"events"`
}

type IndependentEvent struct {
	ID         string    `json:"eventId"`
	Started    time.Time `json:"startedAt"`
	Bucket     string    `json:"bucket"`
	Generation string    `json:"bucketResourceId"`
	Project    string    `json:"projectId"`
	Payer      string    `json:"billingProfileId"`
	Class      string    `json:"requestClass"`
	// Require explicit zeroes, not absent measurements. GatewayGETBytes uses
	// %B semantics for the independent cross-check; only PayloadGETBytes can be rated.
	GatewayGETBytes *int64 `json:"gatewayGETBytes,string"`
	PayloadGETBytes *int64 `json:"payloadGETBytes,string"`
}

type observation struct {
	id, bucket, generation, project, class string
	started                                time.Time
	get                                    bool
	response                               int64
}

type PeriodLine struct {
	Bucket          string `json:"bucket"`
	Generation      string `json:"bucketResourceId"`
	Project         string `json:"projectId"`
	Payer           string `json:"billingProfileId"`
	RequestsA       int64  `json:"requestsA,string"`
	RequestsB       int64  `json:"requestsB,string"`
	PayloadGETBytes int64  `json:"payloadGETBytes,string"`
}

type Period struct {
	Provider       string       `json:"provider"`
	Month          string       `json:"month"`
	EvidenceSHA256 string       `json:"evidenceSHA256"`
	Lines          []PeriodLine `json:"lines"`
}

func validDigest(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == sha256.Size && hex.EncodeToString(b) == s
}

func verifyMonth(provider string, e MonthEvidence, now time.Time, rows []observation) (Period, error) {
	start, err := ParseMonth(e.Month)
	if err != nil {
		return Period{}, err
	}
	end := start.AddDate(0, 1, 0)
	if provider == "" || e.Provider != provider || e.Version != 1 || !e.Complete || now.Before(end) || e.Events == nil || !validDigest(e.CounterArchive) || !validDigest(e.OwnershipArchive) || e.CounterArchive == e.OwnershipArchive {
		return Period{}, errors.New("need a complete, closed provider-month and distinct independent counter and ownership archive digests")
	}
	if len(rows) != len(e.Events) {
		return Period{}, errors.New("eligible event count differs from independent evidence")
	}
	events := make(map[string]IndependentEvent, len(rows))
	for _, v := range e.Events {
		if _, exists := events[v.ID]; exists {
			return Period{}, errors.New("duplicate independent event ID")
		}
		events[v.ID] = v
	}
	groups := map[string]*PeriodLine{}
	for _, r := range rows {
		v, ok := events[r.id]
		if !ok || !eventIDPattern.MatchString(r.id) || !r.started.Equal(v.Started) || r.started.Before(start) || !r.started.Before(end) || v.Bucket != r.bucket || !bucketPattern.MatchString(r.bucket) || v.Generation == "" || v.Generation != r.generation || v.Project == "" || v.Project != r.project || v.Payer == "" || v.Class != r.class || (v.Class != "A" && v.Class != "B") {
			return Period{}, errors.New("event identity, time, class or ownership evidence differs")
		}
		delete(events, r.id)
		if !bytesConsistent(v, r) {
			return Period{}, errors.New("independent byte measurements missing or inconsistent")
		}
		g := groups[v.Generation]
		if g == nil {
			g = &PeriodLine{Bucket: v.Bucket, Generation: v.Generation, Project: v.Project, Payer: v.Payer}
			groups[v.Generation] = g
		}
		if g.Bucket != v.Bucket || g.Project != v.Project || g.Payer != v.Payer {
			return Period{}, errors.New("ambiguous generation or payer during the evidence period")
		}
		if v.Class == "A" {
			g.RequestsA++
		} else {
			g.RequestsB++
		}
		if math.MaxInt64-g.PayloadGETBytes < *v.PayloadGETBytes {
			return Period{}, errors.New("period byte count overflow")
		}
		g.PayloadGETBytes += *v.PayloadGETBytes
	}
	// Canonical ID order makes redelivery of the same evidence independent of file order.
	sort.Slice(e.Events, func(i, j int) bool { return e.Events[i].ID < e.Events[j].ID })
	b, err := json.Marshal(e)
	if err != nil {
		return Period{}, err
	}
	p := Period{Provider: provider, Month: e.Month, EvidenceSHA256: fmt.Sprintf("%x", sha256.Sum256(b)), Lines: []PeriodLine{}}
	for _, g := range groups {
		p.Lines = append(p.Lines, *g)
	}
	sort.Slice(p.Lines, func(i, j int) bool { return p.Lines[i].Generation < p.Lines[j].Generation })
	return p, nil
}

// The ledger can check response bytes and bound payload bytes, not measure payload.
func bytesConsistent(v IndependentEvent, r observation) bool {
	return v.GatewayGETBytes != nil && v.PayloadGETBytes != nil && *v.GatewayGETBytes == r.response && *v.PayloadGETBytes >= 0 && *v.PayloadGETBytes <= *v.GatewayGETBytes && (r.get || (*v.GatewayGETBytes == 0 && *v.PayloadGETBytes == 0))
}
