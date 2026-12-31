package metal

import (
	"context"
	"fmt"
	"slices"
	"time"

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
}

// ServerData is the part of a rental's row that is counted and rated, in the shape of a virtual server's
// (pve.ServerData). extra_specs stays, also empty: without it the project's GPU count is unknown.
func (c Class) ServerData() map[string]any {
	return map[string]any{"flavorName": c.Slug, "server": map[string]any{
		"status": "ACTIVE",
		"flavor": map[string]any{"id": c.Slug, "slug": c.Slug, "name": c.Slug, "vcpus": c.VCPUs, "ram": c.RAMMB, "disk": c.DiskGB,
			"extra_specs": map[string]any{}},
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
	if l.Mode != Rental || l.rentalOrder == nil || b.LeaseID != l.ID || m.ID != l.MachineID || at.IsZero() {
		return ErrInvalid
	}
	i := slices.IndexFunc(r.Classes, func(c Class) bool { return c.Slug == l.rentalOrder.Class })
	if i < 0 {
		return fmt.Errorf("%w: the site file no longer has the class %.64q", ErrInvalid, l.rentalOrder.Class)
	}
	if err := r.Cloud.Ensure(ctx); err != nil {
		return err
	}
	ended, err := r.Cloud.FindArchivedSince(ctx, l.ProjectID, b.ServiceID, time.Time{})
	if err != nil || slices.ContainsFunc(ended, func(h cloud.History) bool { return h.Type == cloud.TypeBaremetalServer && h.ExternalID == l.ID }) {
		return err
	}
	data := r.Classes[i].ServerData()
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

// EndRow ends the charge at the first authorized return and archives the row, in the transaction of that checkpoint. It
// does nothing on a repeat, or for a rental that was never delivered.
func (r CloudRows) EndRow(ctx context.Context, l Lease, at time.Time) error {
	if _, err := r.Cloud.DB().Tx(ctx); err != nil {
		return err
	}
	_, err := r.Cloud.EndRows(ctx, pgdoc.M{"type": cloud.TypeBaremetalServer, "externalId": l.ID}, at)
	return err
}
