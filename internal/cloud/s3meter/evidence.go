package s3meter

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"sort"
	"time"
)

// MonthEvidence is supplied by a trusted, independent operator pipeline, never
// by tenants. The record join, not matching aggregate sums, proves attribution.
type MonthEvidence struct {
	Version          int    `json:"version"`
	Provider         string `json:"provider"`
	Month            string `json:"month"`
	CounterArchive   string `json:"counterArchiveSHA256"`
	OwnershipArchive string `json:"ownershipArchiveSHA256"`
	Complete         bool   `json:"complete"`
	// Events are in ascending ID order. An event without a proven owner has three empty owner fields and is not billed.
	Events []IndependentEvent `json:"events"`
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
	// Unbilled is what the ownership authority signed without an owner. Nobody is charged for it.
	Unbilled UnbilledUsage `json:"unbilled"`
}

type UnbilledUsage struct {
	RequestsA       int64 `json:"requestsA,string"`
	RequestsB       int64 `json:"requestsB,string"`
	PayloadGETBytes int64 `json:"payloadGETBytes,string"`
}

// unowned: the ownership authority states that no single payer is proven for this event.
func (v IndependentEvent) unowned() bool {
	return v.Generation == "" && v.Project == "" && v.Payer == ""
}

func validDigest(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == sha256.Size && hex.EncodeToString(b) == s
}

var errEventsDiffer = errors.New("eligible events differ from the independent evidence; check-draft names them")

// evidenceWriter writes a MonthEvidence event by event. With an empty sep the bytes are those of json.Marshal.
type evidenceWriter struct {
	w      io.Writer
	sep    string
	events int
}

func newEvidenceWriter(w io.Writer, e MonthEvidence, sep string) (*evidenceWriter, error) {
	e.Events = []IndependentEvent{}
	b, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	_, err = w.Write(bytes.TrimSuffix(b, []byte("]}")))
	return &evidenceWriter{w: w, sep: sep}, err
}

func (x *evidenceWriter) add(v IndependentEvent) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	before := x.sep
	if x.events > 0 {
		before = "," + x.sep
	}
	x.events++
	_, err = x.w.Write(append([]byte(before), b...))
	return err
}

func (x *evidenceWriter) close() error {
	_, err := io.WriteString(x.w, x.sep+"]}")
	return err
}

// monthVerifier joins the independent events with the ledger's one by one, both in ascending ID order, and keeps only
// the totals per bucket: a month may hold any number of requests.
type monthVerifier struct {
	head       MonthEvidence
	start, end time.Time
	groups     map[string]*PeriodLine
	unbilled   PeriodLine
	digest     hash.Hash
	canonical  *evidenceWriter
}

func newMonthVerifier(provider string, e MonthEvidence, now time.Time) (*monthVerifier, error) {
	start, err := ParseMonth(e.Month)
	if err != nil {
		return nil, err
	}
	end := start.AddDate(0, 1, 0)
	if provider == "" || e.Provider != provider || e.Version != 1 || !e.Complete || now.Before(end) || !validDigest(e.CounterArchive) || !validDigest(e.OwnershipArchive) || e.CounterArchive == e.OwnershipArchive {
		return nil, errors.New("need a complete, closed provider-month and distinct independent counter and ownership archive digests")
	}
	m := &monthVerifier{head: e, start: start, end: end, groups: map[string]*PeriodLine{}, digest: sha256.New()}
	m.canonical, err = newEvidenceWriter(m.digest, e, "")
	return m, err
}

func (m *monthVerifier) add(v IndependentEvent, r observation) error {
	if v.ID != r.id {
		return errEventsDiffer
	}
	if !eventIDPattern.MatchString(r.id) || !r.started.Equal(v.Started) || r.started.Before(m.start) || !r.started.Before(m.end) || v.Bucket != r.bucket || !bucketPattern.MatchString(r.bucket) || v.Class != r.class || (v.Class != "A" && v.Class != "B") {
		return errors.New("event identity, time or class evidence differs")
	}
	if !bytesConsistent(v, r) {
		return errors.New("independent byte measurements missing or inconsistent")
	}
	g := &m.unbilled
	if !v.unowned() {
		if r.generation == "" || r.project == "" {
			return fmt.Errorf("event %s has an owner in the evidence and none in the ledger: replay its gateway log, or sign it without an owner", v.ID)
		}
		if v.Generation != r.generation || v.Project != r.project || v.Payer == "" {
			return errors.New("ownership evidence differs")
		}
		if g = m.groups[v.Generation]; g == nil {
			g = &PeriodLine{Bucket: v.Bucket, Generation: v.Generation, Project: v.Project, Payer: v.Payer}
			m.groups[v.Generation] = g
		}
		if g.Bucket != v.Bucket || g.Project != v.Project || g.Payer != v.Payer {
			return errors.New("ambiguous generation or payer during the evidence period")
		}
	}
	if v.Class == "A" {
		g.RequestsA++
	} else {
		g.RequestsB++
	}
	if math.MaxInt64-g.PayloadGETBytes < *v.PayloadGETBytes {
		return errors.New("period byte count overflow")
	}
	g.PayloadGETBytes += *v.PayloadGETBytes
	return m.canonical.add(v)
}

func (m *monthVerifier) period() (Period, error) {
	if err := m.canonical.close(); err != nil {
		return Period{}, err
	}
	u := m.unbilled
	p := Period{Provider: m.head.Provider, Month: m.head.Month, EvidenceSHA256: hex.EncodeToString(m.digest.Sum(nil)), Lines: []PeriodLine{},
		Unbilled: UnbilledUsage{u.RequestsA, u.RequestsB, u.PayloadGETBytes}}
	for _, g := range m.groups {
		p.Lines = append(p.Lines, *g)
	}
	sort.Slice(p.Lines, func(i, j int) bool { return p.Lines[i].Generation < p.Lines[j].Generation })
	return p, nil
}

// The ledger can check response bytes and bound payload bytes, not measure payload.
func bytesConsistent(v IndependentEvent, r observation) bool {
	return v.GatewayGETBytes != nil && v.PayloadGETBytes != nil && *v.GatewayGETBytes == r.response && *v.PayloadGETBytes >= 0 && *v.PayloadGETBytes <= *v.GatewayGETBytes && (r.get || (*v.GatewayGETBytes == 0 && *v.PayloadGETBytes == 0))
}
