package media

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestMediaCatalogRequiresExactApprovedArtifactAndAcknowledgement(t *testing.T) {
	const release = "test-only"
	const source = "https://example.invalid/test.iso.bz2"
	const terms = "test-license-v1"
	packed, raw := strings.Repeat("a", 64), strings.Repeat("b", 64)
	approved := map[string]catalogRelease{release: {Name: "Test ISO", SourceURL: source, PackedSHA256: packed, RawSHA256: raw, LicenceRevision: terms, SignatureRequired: true}}
	r := Row{ID: "row", ServiceID: "a", State: Ready, Size: 65536, Name: "Test ISO", SHA256: raw, Source: CatalogSource,
		AcceptedBy: "old actor", AcceptedAt: time.Now(),
		CatalogProvenance: &CatalogProvenance{ReleaseID: release, SourceURL: source, PackedSHA256: packed, LicenceRevision: terms, SignatureVerified: true}}
	if r.CustomerReady() || r.customerReady(approved) || !r.verifiedCatalogRelease(approved) {
		t.Fatal("unacknowledged catalog row or unknown release admitted")
	}
	if err := r.acknowledgeCatalogue(nil, "operator", time.Now()); !errors.Is(err, ErrCatalogUnverified) || r.CatalogLicence != nil {
		t.Fatalf("unapproved release acknowledgement: %v", err)
	}
	if err := r.acknowledgeCatalogue(approved, "operator", time.Now()); err != nil || !r.customerReady(approved) {
		t.Fatalf("acknowledged verified catalog row did not open: %v", err)
	}
	if err := r.acknowledgeCatalogue(approved, "retry", time.Now()); err != nil || r.CatalogLicence.By != "operator" {
		t.Fatal("retry overwrote acknowledgement")
	}
	for _, change := range []func(*Row){
		func(r *Row) { r.Source = "url" },
		func(r *Row) { r.Name = "rebranded" },
		func(r *Row) { r.SHA256 = packed },
		func(r *Row) { r.CatalogProvenance.SourceURL += "?different" },
		func(r *Row) { r.CatalogProvenance.PackedSHA256 = raw },
		func(r *Row) { r.CatalogProvenance.SignatureVerified = false },
		func(r *Row) { r.CatalogProvenance.LicenceRevision = "different" },
		func(r *Row) { r.CatalogLicence.Provenance.LicenceRevision = "different" },
		func(r *Row) { r.CatalogLicence.At = time.Time{} },
	} {
		changed, p, a := r, *r.CatalogProvenance, *r.CatalogLicence
		changed.CatalogProvenance, changed.CatalogLicence = &p, &a
		change(&changed)
		if changed.customerReady(approved) {
			t.Fatalf("changed row still visible: %+v %+v %+v", changed, p, a)
		}
	}
	r.ProjectID = "project"
	if err := r.acknowledgeCatalogue(approved, "operator", time.Now()); !errors.Is(err, ErrCatalogUnverified) || !r.CustomerReady() {
		t.Fatalf("changed project media behavior: %v", err)
	}
}

func TestMediaCatalogDeleteFencesAllClaimsAndUncertainWrites(t *testing.T) {
	for _, r := range []Row{
		{State: Ready, UsedBy: []string{"server-one", "server-two"}},
		{State: Ready, PendingAttach: map[string]string{"server": "pending-nonce"}},
		{State: Deleting, UsedBy: []string{"server"}},
	} {
		before := r.State
		if err := r.BeginDelete(); !errors.Is(err, ErrInUse) || r.State != before {
			t.Fatalf("claimed row changed: %+v, %v", r, err)
		}
	}
	for _, r := range []Row{
		{ProjectID: "p", State: Checking}, {ProjectID: "p", State: Ready, StagingBytes: 128}, {ProjectID: "p", State: Ready, Attempts: []Attempt{{Settled: false}}},
	} {
		if err := r.BeginDelete(); !errors.Is(err, ErrState) {
			t.Fatalf("uncertain row allowed for deletion: %+v, %v", r, err)
		}
	}
	r := Row{ID: "legacy", State: Ready}
	if err := r.BeginDelete(); !errors.Is(err, ErrState) || r.State != Ready || r.CustomerReady() {
		t.Fatalf("unclaimed legacy row treated as portal-owned: %+v, %v", r, err)
	}
	if err := (&Repo{}).Delete(t.Context(), "site", "", r.ID); !errors.Is(err, ErrState) {
		t.Fatalf("ownerless delete reached the store: %v", err)
	}
	r.ProjectID = "p"
	if err := r.BeginDelete(); err != nil || r.State != Deleting {
		t.Fatalf("project cleanup refused: %+v, %v", r, err)
	}
}

func TestMediaCatalogDeleteNeedsImportJournal(t *testing.T) {
	row := func() Row {
		return Row{ID: "row", ServiceID: "site", State: Ready, Source: CatalogSource, CatalogReleaseID: "release", AcceptedBy: "operator", AcceptedAt: time.Now(),
			CatalogProvenance: &CatalogProvenance{ReleaseID: "release"}, SHA256: strings.Repeat("a", 64), ClusterKey: "cluster", Node: "pve1", Size: 65536, Volume: "store:iso/pc-row-1.iso",
			Attempts: []Attempt{{Name: "pc-row-1.iso", Node: "pve1", Storage: "store", Backing: "backing", Size: 65536, CTime: 1, StartedAt: time.Now(), Settled: true}}}
	}
	r := row()
	for range 2 { // a retry resumes the removal
		if err := r.BeginCatalogDelete(); err != nil || r.State != Deleting || r.CustomerReady() {
			t.Fatalf("settled import not removable: %+v, %v", r, err)
		}
	}
	for name, change := range map[string]func(*Row){
		"legacy row":           func(r *Row) { r.Attempts = nil },
		"no import admission":  func(r *Row) { r.CatalogReleaseID = "" },
		"project file":         func(r *Row) { r.ProjectID = "project" },
		"uncertain copy":       func(r *Row) { r.Attempts[0].Settled = false },
		"staging not released": func(r *Row) { r.StagingBytes = 1 },
		"other file":           func(r *Row) { r.Volume = "store:iso/vendor.iso" },
		"other node":           func(r *Row) { r.Node = "pve2" },
		"other size":           func(r *Row) { r.Size++ },
		"unknown file time":    func(r *Row) { r.Attempts[0].CTime = 0 },
		"still copying":        func(r *Row) { r.State = Checking },
	} {
		r := row()
		change(&r)
		if err := r.BeginCatalogDelete(); !errors.Is(err, ErrState) || r.State == Deleting {
			t.Errorf("%s: removal began: %v", name, err)
		}
	}
	for _, claim := range []func(*Row){
		func(r *Row) { r.UsedBy = []string{"server"} },
		func(r *Row) { r.PendingAttach = map[string]string{"server": "nonce"} },
	} {
		r := row()
		claim(&r)
		if err := r.BeginCatalogDelete(); !errors.Is(err, ErrInUse) || r.State != Ready {
			t.Errorf("claimed import: %v", err)
		}
	}
}

func TestMediaCatalogOwnerScopeIsNotAWildcard(t *testing.T) {
	for _, test := range []struct {
		row   Row
		site  string
		owner string
		id    string
		want  bool
	}{
		{Row{ID: "row", ServiceID: "site"}, "site", "", "row", true},
		{Row{ID: "row", ServiceID: "site"}, "site", "project", "row", false},
		{Row{ID: "row", ServiceID: "other-site"}, "site", "", "row", false},
		{Row{ID: "row", ServiceID: "site", ProjectID: "project"}, "site", "", "row", false},
		{Row{ID: "different", ServiceID: "site"}, "site", "", "row", false},
	} {
		if test.row.inScope(test.site, test.owner, test.id) != test.want {
			t.Errorf("incorrect scope: %+v", test)
		}
	}
}
