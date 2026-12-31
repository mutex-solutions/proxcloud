package media

import (
	"context"
	"errors"
	"slices"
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
	Compression                                               URLCompression
	RawBytes                                                  int64
	SignatureURL, PublicKey, LicenceURL                       string
}

// The publisher's 26.7 announcement provides the packed checksum and key:
// https://github.com/opnsense/changelog/blob/master/community/26.7/26.7
// The raw checksum was measured after verification of the same unpacked file
// against the official mirror's detached signature.
var catalogReleases = map[string]catalogRelease{
	"opnsense-26.7-dvd-amd64": {
		Name:              "OPNsense-26.7-dvd-amd64.iso",
		SourceURL:         "https://pkg.opnsense.org/releases/26.7/OPNsense-26.7-dvd-amd64.iso.bz2",
		SignatureURL:      "https://pkg.opnsense.org/releases/26.7/OPNsense-26.7-dvd-amd64.iso.sig",
		PackedSHA256:      "95cafedda6d5b22ce832e249dc2309110fbee19f813ad78cf28bb3d387186bfb",
		RawSHA256:         "1efd5dc9fa12a1f93571183fe5e3823e22e332872de8417fafb5e4e4d48d5dcd",
		LicenceRevision:   "opnsense-core-26.7",
		LicenceURL:        "https://github.com/opnsense/core/blob/26.7/LICENSE",
		Compression:       URLBzip2,
		RawBytes:          2101714944,
		SignatureRequired: true,
		PublicKey: `-----BEGIN PUBLIC KEY-----
MIICIjANBgkqhkiG9w0BAQEFAAOCAg8AMIICCgKCAgEAziSNKuzrL2cwLx5LXmLn
cWS5Lk+i9CzRMXO/4xQYBQCaSnd8GBg/HA/g4aPoTUa6ovAI0AHfW8KQJQyBkFzn
pi6MLZJ9tEaFcn0CiV+tSTJd1RV4bB8jtpKl5oTkgFrPsyaB7iBlG5Cd49VCW19h
DxClQ24lkWkVoYfsfCQEt4ADNGLygWCPyf4bxGD/t6/tiW9SsOs2+gfOZ9C/G2d/
EBhJFoBEoz5lvULVxTdfY5PScYrHD/waZnk3rGc2A+9pI/SM2JAwKqsgZ6MSFbXO
DNocSjqFUUkdqhty+Qcc0OJ+hMbKKVE+f3QJBQIwT3ayys8QK0m5CCo91/f+DjoN
noj+t5YN9x8GREkF0wrdIi7hevkwrL2/SJQbq1bL1BLB+mMSXYR611lgT8YfYjyZ
7tmpNVC3O5Pj7l20snm1lVUSqS0PsFBvh6HQtBRwQDGppaIIhH1Nt9yIatmSiGZt
2YrMVNBzbQrJzSX+vWcAulkaPIt4t+XxmpO5IDNZ+4uMZ7XyJq1lAhIeyXx+Falf
v7S+ZpJWFVNz0/N5z6lBbADD855i+gFY6B5209xGyhd6FwaPOjISgQKkgBwF1AiW
MDuTuP9lkh/U5gGBZIFTnbdEMgOAL4P+Hsw9Nozav+3QIpiU3Pv9F29a1erCkq09
rpQyNglY7Jqme/RipzbYia8CAwEAAQ==
-----END PUBLIC KEY-----
`,
	},
}

// CatalogRelease describes an approved artifact without exposing fetch inputs.
type CatalogRelease struct {
	ID              string `json:"releaseId"`
	Name            string `json:"name"`
	LicenceRevision string `json:"licenceRevision"`
	LicenceURL      string `json:"licenceUrl"`
}

func ApprovedCatalogRelease(id string) (CatalogRelease, bool) {
	pin, ok := catalogReleases[id]
	return CatalogRelease{id, pin.Name, pin.LicenceRevision, pin.LicenceURL}, ok
}

func ApprovedCatalogReleases() []CatalogRelease {
	out := make([]CatalogRelease, 0, len(catalogReleases))
	for id := range catalogReleases {
		release, _ := ApprovedCatalogRelease(id)
		out = append(out, release)
	}
	slices.SortFunc(out, func(a, b CatalogRelease) int { return strings.Compare(a.ID, b.ID) })
	return out
}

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

// FindCatalogImport identifies a single admitted operation, including one
// still staging or with an uncertain PVE outcome. Its caller serializes inserts.
func (r *Repo) FindCatalogImport(ctx context.Context, service, release string) (Row, error) {
	if service == "" || release == "" {
		return Row{}, ErrState
	}
	rows, err := r.List(ctx, pgdoc.M{"serviceId": service, "projectId": "", "source": CatalogSource, "catalogReleaseId": release})
	if err != nil {
		return Row{}, err
	}
	switch len(rows) {
	case 0:
		return Row{}, ErrNotFound
	case 1:
		return rows[0], nil
	default:
		return Row{}, ErrState
	}
}

// CatalogRemovalEligible is a journal-only indication. Removal must also
// recheck the original site, storage backing, live inventory and VM references.
func (r Row) CatalogRemovalEligible() bool {
	if r.ID == "" || r.ServiceID == "" || r.ProjectID != "" || r.Source != CatalogSource || r.CatalogReleaseID == "" ||
		r.AcceptedBy == "" || r.AcceptedAt.IsZero() || r.HasClaims() || r.StagingBytes != 0 {
		return false
	}
	if len(r.Attempts) == 0 {
		return r.State == Failed && r.Size == 0 && r.Volume == "" && r.StageVolume != "" && r.StageInode != ""
	}
	if len(r.Attempts) != 1 || r.ClusterKey == "" || !validISODigest(r.SHA256) ||
		r.CatalogProvenance == nil || r.CatalogProvenance.ReleaseID != r.CatalogReleaseID {
		return false
	}
	a := r.Attempts[0]
	if !a.Settled || a.Node == "" || a.Storage == "" || a.Backing == "" || a.StartedAt.IsZero() ||
		a.Size <= 0 || a.Name != "pc-"+r.ID+"-1.iso" {
		return false
	}
	if r.State == Failed {
		return r.Size == 0 && r.Volume == "" && a.CTime == 0
	}
	return (r.State == Ready || r.State == Deleting) && r.Node == a.Node && a.Size == r.Size && a.CTime > 0 &&
		(r.Volume == a.Storage+":iso/"+a.Name || r.State == Deleting && r.Volume == "")
}

// BeginCatalogDelete fences new claims while the provider copy is checked and removed.
func (r *Row) BeginCatalogDelete() error {
	if r.HasClaims() {
		return ErrInUse
	}
	if (r.State != Ready && r.State != Deleting) || !r.CatalogRemovalEligible() {
		return ErrState
	}
	r.State = Deleting
	return nil
}

// DeleteCatalog removes the settled journal only after the caller, holding the
// operation lock, has verified absence or removed the original provider copy.
func (r *Repo) DeleteCatalog(ctx context.Context, service, id string) error {
	return r.delete(ctx, service, "", id, time.Time{}, func(row *Row) error {
		if row.HasClaims() {
			return ErrInUse
		}
		if (row.State != Failed && row.State != Deleting) || row.Volume != "" || !row.CatalogRemovalEligible() {
			return ErrState
		}
		return nil
	})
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
