// Package pveflavor is the platform-side flavor catalog for Proxmox providers.
// Proxmox has no flavor concept, so the admin curates one here (pgdoc collection
// `flavor`). The client wizard reads it through the existing LIST_FLAVORS bulk
// action (the {id,name,vcpus,ram,disk,extra_specs} flavor shape) and the create
// path resolves flavorId (the slug) back through this repo.
package pveflavor

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// Flavor is one curated flavor document.
type Flavor struct {
	ID             string     `json:"id,omitempty"` // pgdoc _id = Slug
	Slug           string     `json:"slug"`         // rides VM tags ("fl-<slug>") — lowercase [a-z0-9-]
	Name           string     `json:"name"`         // display name; defaults to Slug
	VCPUs          int        `json:"vcpus"`
	RAMMb          int        `json:"ramMb"`
	DiskGb         int        `json:"diskGb"` // root disk size a created VM is resized to
	StorageProfile string     `json:"storageProfile,omitempty"`
	GPUModel       string     `json:"gpuModel,omitempty"` // normalized alias ("nvidia-4090")
	GPUCount       int        `json:"gpuCount,omitempty"`
	NetworkMbps    *int       `json:"networkMbps,omitempty"` // nil leaves hand-set rates alone; 0 removes the limit
	DeletedAt      *time.Time `json:"deletedAt,omitempty"`
	Active         bool       `json:"active"`
	OrderNumber    int        `json:"orderNumber,omitempty"`
	CreatedAt      *time.Time `json:"createdAt,omitempty"`
}

// slugRe: the slug lands in PVE VM tags (lowercase alnum + dash) and in billing
// attribute values — keep it tight.
var slugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,30}[a-z0-9]$|^[a-z0-9]$`)

// Validate rejects an unusable flavor before it hits the catalog.
func (f *Flavor) Validate() error {
	if !slugRe.MatchString(f.Slug) {
		return fmt.Errorf("slug must match %s", slugRe)
	}
	if f.VCPUs <= 0 || f.RAMMb <= 0 {
		return fmt.Errorf("vcpus and ramMb must be positive")
	}
	if f.DiskGb < 0 || f.GPUCount < 0 {
		return fmt.Errorf("diskGb and gpuCount cannot be negative")
	}
	if f.NetworkMbps != nil && (*f.NetworkMbps < 0 || *f.NetworkMbps > 100000) {
		return fmt.Errorf("networkMbps must be between 0 and 100000")
	}
	if (f.GPUModel == "") != (f.GPUCount == 0) {
		return fmt.Errorf("gpuModel and gpuCount go together")
	}
	return nil
}

// ExtraSpecs renders the flavor's GPU demand in the extra_specs shape
// the GPU parsing/billing (cloud.GPUFromFlavor) already understands.
func (f *Flavor) ExtraSpecs() map[string]any {
	if f.GPUModel == "" || f.GPUCount <= 0 {
		return map[string]any{}
	}
	return map[string]any{"pci_passthrough:alias": fmt.Sprintf("%s:%d", f.GPUModel, f.GPUCount)}
}

// LiveShape renders the flavor as the LIST_FLAVORS rows the
// FE wizard consumes ({externalId, data:{id,name,vcpus,ram,disk,extra_specs}}).
func (f *Flavor) LiveShape(serviceID, region string) map[string]any {
	name := f.Name
	if name == "" {
		name = f.Slug
	}
	data := map[string]any{
		"id":          f.Slug,
		"name":        name,
		"vcpus":       f.VCPUs,
		"ram":         f.RAMMb,
		"disk":        f.DiskGb,
		"ephemeral":   0,
		"swap":        0,
		"extra_specs": f.ExtraSpecs(),
	}
	if f.NetworkMbps != nil && *f.NetworkMbps > 0 {
		data["networkMbps"] = *f.NetworkMbps
	}
	return map[string]any{
		"externalId": f.Slug,
		"serviceId":  serviceID,
		"region":     region,
		"type":       "SERVER",
		"data":       data,
	}
}

// Repo persists the flavor catalog.
type Repo struct{ col *pgdoc.Store }

func New(db *pgdoc.DB) *Repo { return &Repo{col: db.C("flavor")} }

// Ensure creates the catalog table when it is missing. A caller that reads or writes the catalog inside a transaction
// needs it first: a statement on a missing table fails the transaction.
func (r *Repo) Ensure(ctx context.Context) error { return r.col.Ensure(ctx) }

// ErrDeleted refuses an edit of a deleted flavor, whose servers still follow its last speed.
var ErrDeleted = errors.New("this flavor was deleted; add it again to use it")

// ErrExists refuses to create a flavor over one that is in the catalog.
var ErrExists = errors.New("a flavor with this slug exists already; edit that one, or choose another slug")

// Save upserts a flavor keyed by slug, also over a deleted one.
func (r *Repo) Save(ctx context.Context, f *Flavor) error {
	return r.save(ctx, f, func(Flavor) error { return nil })
}

// Create is Save for a new flavor: it takes the slug of a deleted one, and never that of one in the catalog.
func (r *Repo) Create(ctx context.Context, f *Flavor) error {
	return r.save(ctx, f, func(old Flavor) error {
		if old.Slug != "" && old.DeletedAt == nil {
			return ErrExists
		}
		return nil
	})
}

// Edit is Save for a form that may be older than a delete: it does not bring a deleted flavor back.
func (r *Repo) Edit(ctx context.Context, f *Flavor) error {
	return r.save(ctx, f, func(old Flavor) error {
		if old.DeletedAt != nil {
			return ErrDeleted
		}
		return nil
	})
}

func (r *Repo) save(ctx context.Context, f *Flavor, allowed func(old Flavor) error) error {
	if err := f.Validate(); err != nil {
		return err
	}
	f.ID = f.Slug
	if f.CreatedAt == nil {
		now := time.Now().UTC()
		f.CreatedAt = &now
	}
	return r.change(ctx, f.Slug, func(ctx context.Context, old Flavor) error {
		if err := allowed(old); err != nil {
			return err
		}
		f.DeletedAt = nil
		if f.NetworkMbps == nil {
			f.NetworkMbps = old.NetworkMbps
			if old.DeletedAt != nil {
				f.NetworkMbps = new(int) // a reused slug starts without the former limit
			}
		}
		return r.col.Upsert(ctx, f.ID, f)
	})
}

// Serialize the read and write even when this is the first save of a slug.
func (r *Repo) change(ctx context.Context, slug string, write func(context.Context, Flavor) error) error {
	if err := r.Ensure(ctx); err != nil {
		return err
	}
	db := r.col.DB()
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := db.LockXact(ctx, "flavor/"+slug); err != nil {
			return err
		}
		var old Flavor
		if _, err := r.col.Get(ctx, slug, &old); err != nil {
			return err
		}
		return write(ctx, old)
	})
}

// Get loads one flavor by slug (nil when absent).
func (r *Repo) Get(ctx context.Context, slug string) (*Flavor, error) {
	var f Flavor
	found, err := r.col.Get(ctx, slug, &f)
	if err != nil || !found || f.DeletedAt != nil {
		return nil, err
	}
	return &f, nil
}

// List returns the whole catalog (activeOnly filters client-facing reads).
func (r *Repo) List(ctx context.Context, activeOnly bool) ([]Flavor, error) {
	var out []Flavor
	filter := pgdoc.M{"deletedAt": nil}
	if activeOnly {
		filter["active"] = true
	}
	if err := r.col.Find(ctx, filter, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// Delete removes a flavor from the catalog. Keep a managed speed for VMs still carrying the tag.
func (r *Repo) Delete(ctx context.Context, slug string) error {
	return r.change(ctx, slug, func(ctx context.Context, old Flavor) error {
		if old.DeletedAt != nil {
			return nil
		}
		if old.NetworkMbps == nil {
			_, err := r.col.DeleteByID(ctx, slug)
			return err
		}
		_, err := r.col.SetByID(ctx, slug, pgdoc.M{"active": false, "deletedAt": time.Now().UTC()}, nil)
		return err
	})
}

// Speeds includes inactive and deleted flavors, and explicit zeroes.
func (r *Repo) Speeds(ctx context.Context) (map[string]int, error) {
	var flavors []Flavor
	if err := r.col.Find(ctx, pgdoc.M{"networkMbps": pgdoc.M{"$ne": nil}}, &flavors); err != nil {
		return nil, err
	}
	out := make(map[string]int, len(flavors))
	for _, f := range flavors {
		out[f.Slug] = *f.NetworkMbps
	}
	return out, nil
}
