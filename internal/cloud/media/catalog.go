package media

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

const CatalogSource = "catalog"

// CatalogProvenance can only be recorded by a trusted import after it checks
// the packed digest and, where supplied, the signature over the raw ISO.
// It is not accepted from project or operator HTTP requests.
type CatalogProvenance struct {
	ReleaseID         string `json:"releaseId"`
	SourceURL         string `json:"sourceUrl"`
	PackedSHA256      string `json:"packedSha256"`
	LicenceRevision   string `json:"licenceRevision"`
	SignatureVerified bool   `json:"signatureVerified"`
}

type CatalogLicence struct {
	By         string            `json:"by"`
	At         time.Time         `json:"at"`
	Provenance CatalogProvenance `json:"provenance"`
	ISOSHA256  string            `json:"isoSha256"`
}

type catalogRelease struct {
	Name, SourceURL, PackedSHA256, RawSHA256, LicenceRevision string
	SignatureRequired                                         bool
}

// No official artifact has been reviewed and pinned in this increment. Site
// configuration and request input cannot add entries. Do not publish a pin
// without a verified import path and the corresponding upstream evidence.
var catalogReleases = map[string]catalogRelease{}

var ErrCatalogUnverified = errors.New("the ISO has no approved catalog provenance")

func (r Row) verifiedCatalogRelease(releases map[string]catalogRelease) bool {
	p := r.CatalogProvenance
	if r.ProjectID != "" || r.ServiceID == "" || r.Source != CatalogSource || p == nil || r.Size <= 0 {
		return false
	}
	pin, ok := releases[p.ReleaseID]
	return ok && p.ReleaseID != "" && pin.Name != "" && r.Name == pin.Name &&
		strings.HasPrefix(pin.SourceURL, "https://") && p.SourceURL == pin.SourceURL &&
		pin.LicenceRevision != "" && p.LicenceRevision == pin.LicenceRevision &&
		validISODigest(pin.PackedSHA256) && strings.EqualFold(p.PackedSHA256, pin.PackedSHA256) &&
		validISODigest(pin.RawSHA256) && strings.EqualFold(r.SHA256, pin.RawSHA256) &&
		(!pin.SignatureRequired || p.SignatureVerified)
}

func (r Row) CatalogVerified() bool { return r.verifiedCatalogRelease(catalogReleases) }

func (r Row) CatalogLicenceApplies() bool {
	a := r.CatalogLicence
	return a != nil && strings.TrimSpace(a.By) != "" && !a.At.IsZero() && r.CatalogProvenance != nil &&
		a.Provenance == *r.CatalogProvenance && strings.EqualFold(a.ISOSHA256, r.SHA256)
}

// CustomerReady is checked at list/resolve and inside the row lock before a
// claim or an attach intent. Legacy ownerless rows are private by default.
func (r Row) CustomerReady() bool { return r.customerReady(catalogReleases) }

func (r Row) customerReady(releases map[string]catalogRelease) bool {
	return r.State == Ready && (r.ProjectID != "" || r.verifiedCatalogRelease(releases) && r.CatalogLicenceApplies())
}

func (r *Row) acknowledgeCatalogue(releases map[string]catalogRelease, by string, now time.Time) error {
	if strings.TrimSpace(by) == "" || now.IsZero() || r.State != Ready {
		return ErrState
	}
	if !r.verifiedCatalogRelease(releases) {
		return ErrCatalogUnverified
	}
	if !r.CatalogLicenceApplies() {
		r.CatalogLicence = &CatalogLicence{By: by, At: now.UTC(), Provenance: *r.CatalogProvenance, ISOSHA256: r.SHA256}
	}
	return nil
}

func (r *Repo) AcknowledgeCatalogLicence(ctx context.Context, service, id, by string) (Row, error) {
	return r.Edit(ctx, service, "", id, func(row *Row) error {
		return row.acknowledgeCatalogue(catalogReleases, by, time.Now())
	})
}

func (r *Repo) ListCatalog(ctx context.Context, service string) ([]Row, error) {
	if service == "" {
		return nil, ErrState
	}
	return r.List(ctx, pgdoc.M{"serviceId": service, "projectId": ""})
}

func (r Row) HasClaims() bool { return len(r.UsedBy) != 0 || len(r.PendingAttach) != 0 }

// BeginDelete serializes a removal with Claim and AttachIntent inside the row
// lock. An uncertain attach blocks deletion even if its claim list is damaged.
func (r *Row) BeginDelete() error {
	if r.HasClaims() {
		return ErrInUse
	}
	// Release provenance identifies content, not ownership of a storage object.
	if r.ProjectID == "" || r.InFlight() || r.StagingBytes != 0 || r.State != Ready && r.State != Failed && r.State != Deleting {
		return ErrState
	}
	r.State = Deleting
	return nil
}
