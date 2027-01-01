package metal

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// Class is the hardware of a machine class, from the site file.
type Class struct {
	Slug   string
	Name   string
	VCPUs  int
	RAMMB  int
	DiskGB int
	// The cards of each machine, all of one model, by its name in quotas and prices. The profile is optional.
	GPUModel          string
	GPUCount          int
	GPUProfile        string
	GPUProfileVersion int
}

// ServerData is the part of a rental's row that is counted and rated, in the shape of a virtual server's
// (pve.ServerData). extra_specs stays, also empty: without it the project's GPU count is unknown.
func (c Class) ServerData() map[string]any {
	specs := map[string]any{}
	if c.GPUCount > 0 {
		specs["pci_passthrough:alias"] = fmt.Sprintf("%s:%d", cloud.NormalizeGPUAlias(c.GPUModel), c.GPUCount) // cloud.GPUFromFlavor
	}
	return map[string]any{"flavorName": c.Slug, "server": map[string]any{
		"status": "ACTIVE",
		"flavor": map[string]any{"id": c.Slug, "slug": c.Slug, "name": c.Slug, "vcpus": c.VCPUs, "ram": c.RAMMB, "disk": c.DiskGB,
			"extra_specs": specs},
	}}
}

// CloudRows keeps the one cloud resource row of a delivered rental. The project's lists and the charge read it.
type CloudRows struct {
	Cloud   *cloud.Repo
	Classes []Class
}

// WriteRow starts the charge of a rental at its verified delivery. It must run in the transaction of that checkpoint. A
// repeat changes nothing, also after the return.
func (r CloudRows) WriteRow(ctx context.Context, l Lease, m Machine, b NetworkBinding, at time.Time) error {
	if _, err := r.Cloud.DB().Tx(ctx); err != nil {
		return err
	}
	if err := r.Cloud.Ensure(ctx); err != nil {
		return err
	}
	ended, err := r.Cloud.FindArchivedSince(ctx, l.ProjectID, b.ServiceID, time.Time{})
	if err != nil || slices.ContainsFunc(ended, func(h cloud.History) bool { return h.Type == cloud.TypeBaremetalServer && h.ExternalID == l.ID }) {
		return err
	}
	return r.ResumeRow(ctx, l, m, b, at)
}

// ResumeRow starts the charge again in a new row. The archived one keeps the time before.
func (r CloudRows) ResumeRow(ctx context.Context, l Lease, m Machine, b NetworkBinding, at time.Time) error {
	tx, err := r.Cloud.DB().Tx(ctx)
	if err != nil {
		return err
	}
	if l.Mode != Rental || l.rentalOrder == nil || b.LeaseID != l.ID || m.ID != l.MachineID || at.IsZero() {
		return ErrInvalid
	}
	i := slices.IndexFunc(r.Classes, func(c Class) bool { return c.Slug == l.rentalOrder.Class })
	if i < 0 {
		return fmt.Errorf("%w: the site file no longer has the class %.64q", ErrInvalid, l.rentalOrder.Class)
	}
	// The cards are those of the machine, which the quota counts, whatever the site file says by now.
	rows, err := tx.Query(ctx, rentedGPUs+`l.id=$1`, l.ID)
	if err != nil {
		return err
	}
	cards, err := pgx.CollectRows(rows, scanRentedGPUs)
	if err != nil {
		return err
	}
	class := r.Classes[i]
	class.GPUModel, class.GPUCount = "", 0
	for _, g := range cards {
		class.GPUModel, class.GPUCount = g.Model, g.Count
	}
	data := class.ServerData()
	server := data["server"].(map[string]any)
	server["name"] = l.rentalOrder.Name
	server["image"] = map[string]any{"id": l.rentalOrder.Image}
	server["addresses"] = map[string]any{"private": []any{map[string]any{"addr": b.IP, "version": 4}}}
	_, err = r.Cloud.InsertIfAbsent(ctx, &cloud.CloudResource{
		ProjectID: l.ProjectID, ServiceID: b.ServiceID, ExternalID: l.ID, Type: cloud.TypeBaremetalServer, Region: m.Identity.Site,
		Data: data, CreatedAt: &at, UpdatedAt: &at,
	})
	return err
}

// EndRow ends the charge at a port fault or the first authorized return and archives the row, in the transaction of that checkpoint. It
// does nothing on a repeat, or for a rental that was never delivered.
func (r CloudRows) EndRow(ctx context.Context, l Lease, at time.Time) error {
	if _, err := r.Cloud.DB().Tx(ctx); err != nil {
		return err
	}
	_, err := r.Cloud.EndRows(ctx, pgdoc.M{"type": cloud.TypeBaremetalServer, "externalId": l.ID}, at)
	return err
}
