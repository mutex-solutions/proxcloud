package csigw

// billing.go turns the registry into the project's VOLUME rows, so tenant cluster disks bill like any volume, and
// settles rows PVE disagrees with. The PVE volume sync skips these disks (they belong to no VM of the project) and
// keeps these rows; this provider keeps the others. Both reconcile the same (provider, project, VOLUME) set.

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// creatingGrace is how long a creating row may exist with no disk before the reconciler drops it: a create
// whose answer was lost writes its disk within that, or never.
const creatingGrace = 15 * time.Minute

// VolumeRows is the sync provider of one project's tenant cluster disks on one compute provider.
type VolumeRows struct {
	Reg       *Store
	ServiceID string
	Project   string
	Region    string
	// GW builds the gateway's client of the compute provider; the reconcile reads the stores with it.
	GW func(ctx context.Context, serviceID string) (*pve.Client, error)
	// Portal builds the portal's own, to tell a store that was removed (census.removed). nil: that cannot be told.
	Portal func(ctx context.Context, serviceID string) (*pve.Client, error)
	// ProfileOf names the storage profile and class of a store (externalservice.PVEVolumeProfileFunc). nil = the store.
	ProfileOf pve.VolumeProfileFunc
	Now       func() time.Time
}

func (p *VolumeRows) Type() string          { return cloud.TypeVolume }
func (p *VolumeRows) ProjectID() string     { return p.Project }
func (p *VolumeRows) CompareKeys() []string { return []string{} }

// KeepUnread keeps every row that is not a cluster disk: those are the PVE volume sync's.
func (p *VolumeRows) KeepUnread(cached *cloud.CloudResource) (keep, changed bool) {
	return pve.CSIClusterOf(cached.Data) == "", false
}

func (p *VolumeRows) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now().UTC()
}

// List settles the project's rows against PVE, then maps what is left alive (ready, deleting) to VOLUME rows. A store
// that cannot be read leaves its rows as they are: the registry, not a failed read, says what exists.
func (p *VolumeRows) List(ctx context.Context) ([]cloud.CloudResource, error) {
	var rows []Volume
	if err := p.Reg.vols.Find(ctx, pgdoc.M{"projectId": p.Project, "computeServiceId": p.ServiceID,
		"state": pgdoc.M{"$ne": StateDeleted}}, &rows); err != nil {
		return nil, err
	}
	closed, err := p.closed(ctx)
	if err != nil {
		return nil, err
	}
	if len(rows)+len(closed) > 0 && p.GW != nil {
		if cl, err := p.GW(ctx, p.ServiceID); err == nil {
			c := newCensus(cl)
			if p.Portal != nil {
				c.portal = func(ctx context.Context) (*pve.Client, error) { return p.Portal(ctx, p.ServiceID) }
			}
			if rows, err = p.settle(ctx, c, rows); err != nil {
				return nil, err
			}
			rows = append(rows, p.reopen(ctx, c, closed)...)
		}
	}
	out := make([]cloud.CloudResource, 0, len(rows))
	for i := range rows {
		if rows[i].State == StateReady || rows[i].State == StateDeleting {
			out = append(out, p.row(&rows[i]))
		}
	}
	return out, nil
}

// settle applies what PVE shows. A creating row is left to its create for the grace; past it, the row of a
// disk PVE lists turns ready (a create whose answer and confirm were both lost: the name was unused, so the disk is
// this row's), and the row of none goes. A live row whose disk is gone is deleted; a ready row takes the disk's real
// size and volid, but no smaller size while the disk may still grow (Store.growing). Disks match by Volume.isDisk,
// since a file store lists them under "9999/". Without a proof that a disk is gone (census.find) its row stays. A disk
// whose node or store was removed from the provider is gone: its bill ends. Should it come back, reopen opens the row. A
// write holds only for the row as it was read: reading the stores takes time, and meanwhile another sync, a retry of
// the create or a resize may have changed it. It returns the project's rows as they are now.
func (p *VolumeRows) settle(ctx context.Context, c *census, rows []Volume) ([]Volume, error) {
	now := p.now()
	growing, err := p.Reg.growing(ctx, c.cl, p.ServiceID, rows, now) // before the stores are read: a resize that ended shows there
	if err != nil {
		return nil, err
	}
	out := rows[:0]
	for _, v := range rows {
		if v.young(now) {
			out = append(out, v)
			continue
		}
		d, node, err := c.find(ctx, &v)
		lost := errors.Is(err, errLost)
		if err != nil && !lost {
			out = append(out, v)
			continue
		}
		err = nil
		to, written := v, true
		switch {
		case v.State == StateCreating && node == "":
			if written, err = p.Reg.DropVolume(ctx, &v); err == nil && written {
				continue
			}
		case node == "":
			to.State, to.DeletedAt = StateDeleted, &now
		case v.State == StateCreating || v.State == StateReady:
			to.State, to.VolID = StateReady, d.VolID
			if d.Size > v.SizeBytes || d.Size > 0 && !growing[v.ID] {
				to.SizeBytes = d.Size
			}
		}
		if err == nil && to != v {
			written, err = p.Reg.SwapVolume(ctx, &v, &to)
		}
		if lost && err == nil && written {
			v.logLost()
		}
		switch {
		case err != nil:
			out = append(out, v)
		case written && to.State != StateDeleted:
			out = append(out, to)
		case !written:
			if cur, err := p.Reg.Volume(ctx, v.ID); err != nil {
				out = append(out, v)
			} else if p.holds(cur) {
				out = append(out, *cur)
			}
		}
	}
	return out, nil
}

// holds: the row is alive and the project's. A name whose row was dropped may be another project's by now.
func (p *VolumeRows) holds(v *Volume) bool {
	return v != nil && v.State != StateDeleted && v.ProjectID == p.Project
}

// growing names the volumes whose disk may still grow to the size on the row: a resize was let through within the grace,
// so that its request may still be on the way, or its task runs. A task that stopped is settled here. One that cannot be
// read counts as running until its poll expires.
func (s *Store) growing(ctx context.Context, cl *pve.Client, compute string, rows []Volume, now time.Time) (map[string]bool, error) {
	out, ids := map[string]bool{}, make([]string, 0, len(rows))
	for i := range rows {
		v := &rows[i]
		ids = append(ids, v.ID)
		out[v.ID] = v.ResizingAt != nil && now.Sub(*v.ResizingAt) <= creatingGrace
	}
	var open []Task
	if err := s.tasks.Find(ctx, pgdoc.M{"volumeId": pgdoc.M{"$in": ids}, "kind": "resize", "done": pgdoc.M{"$ne": true}}, &open); err != nil {
		return nil, err
	}
	gw := func(context.Context, string) (*pve.Client, error) { return cl, nil }
	for i := range open {
		t := &open[i]
		if runs, err := s.settleTask(ctx, t, compute, gw); runs || err != nil && now.Before(t.ExpiresAt) {
			out[t.VolumeID] = true
		}
	}
	return out, nil
}

// closed is the project's deleted rows of clusters that still have their credential. A row closed within the grace is
// left out: a store may list a disk for a moment after its delete.
func (p *VolumeRows) closed(ctx context.Context) ([]Volume, error) {
	var rows []Volume
	if err := p.Reg.vols.Find(ctx, pgdoc.M{"projectId": p.Project, "computeServiceId": p.ServiceID, "state": StateDeleted,
		"deletedAt": pgdoc.M{"$lt": p.now().Add(-creatingGrace)}}, &rows); err != nil || len(rows) == 0 {
		return nil, err
	}
	var creds []Credential
	if err := p.Reg.creds.Find(ctx, pgdoc.M{"projectId": p.Project, "computeServiceId": p.ServiceID}, &creds); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(rows, func(v Volume) bool {
		return !slices.ContainsFunc(creds, func(c Credential) bool { return c.ID == v.ClusterID && c.RevokedAt == nil })
	}), nil
}

// reopen opens the closed rows whose disk is on its store, for the sync: Store.reopen.
// ponytail: a deleted volume on a shared store makes each sync read that store on every node, once per project; drop old
// closed rows if that gets slow.
func (p *VolumeRows) reopen(ctx context.Context, c *census, closed []Volume) []Volume {
	var out []Volume
	for _, v := range closed {
		if cur, err := p.Reg.reopen(ctx, c, v, p.now()); err == nil && p.holds(cur) {
			out = append(out, *cur)
		}
	}
	return out
}

// reopen makes the deleted row v ready again when its store lists the disk: releases up to v0.20.0-rc.1 closed the row of
// a live disk after one empty list. A name is taken once and its row stays, so the disk is this row's. It bills from now:
// its time until the row closed is billed already, and the time between is not charged. Only the row as v was read opens:
// one that another sync opened and a delete closed since has lost the disk of this list. It returns the row as it is
// then, nil when the disk is gone.
func (s *Store) reopen(ctx context.Context, c *census, v Volume, now time.Time) (*Volume, error) {
	d, node, err := c.find(ctx, &v)
	if err != nil || node == "" {
		return nil, err
	}
	to, done := v, false
	to.State, to.VolID, to.CreatedAt, to.DeletedAt = StateReady, d.VolID, &now, nil
	if d.Size > 0 {
		to.SizeBytes = d.Size
	}
	// The lock of a cluster's close (CloseDrainedCluster, RevokeCredential): no row comes back once the cluster's
	// volumes are counted.
	if err := s.Locked(ctx, quotaLock(v.ComputeServiceID, v.ProjectID), func(tc context.Context) error {
		cred, err := s.Credential(tc, v.ClusterID)
		if err != nil || cred == nil || cred.RevokedAt != nil {
			return err
		}
		done, err = s.SwapVolume(tc, &v, &to)
		return err
	}); err != nil {
		return nil, err
	}
	if !done { // another sync may have opened it
		return s.Volume(ctx, v.ID)
	}
	slog.Warn("csi gateway: the disk of a closed row is on its store, the row is open again", "cluster", v.ClusterID, "project", v.ProjectID, "volume", d.VolID)
	return &to, nil
}

// row is a disk as a VOLUME row of the project. The name is the PersistentVolume's (pvc-<uid>).
func (p *VolumeRows) row(v *Volume) cloud.CloudResource {
	_, disk, _ := strings.Cut(v.VolID, ":")
	name := disk[strings.LastIndex(disk, "/")+1:]
	if i := strings.Index(name, "-pvc-"); i >= 0 {
		name = strings.TrimSuffix(strings.TrimSuffix(name[i+1:], ".raw"), ".qcow2")
	}
	profile, class := "", ""
	if p.ProfileOf != nil {
		profile, class = p.ProfileOf(v.Node, v.Storage, "")
	}
	volType := v.Storage
	if profile != "" {
		volType = profile
	}
	status := "in-use"
	if v.State == StateDeleting {
		status = "deleting"
	}
	return cloud.CloudResource{
		ExternalID: v.VolID,
		ProjectID:  p.Project,
		Region:     p.Region,
		Type:       cloud.TypeVolume,
		Data: map[string]any{
			"volume": map[string]any{
				"name":              name,
				"size":              gibUp(v.SizeBytes),
				"bootable":          false,
				"volume_type":       volType,
				"profile":           profile,
				"storage_class":     class,
				"status":            status,
				"attachments":       []any{},
				"availability_zone": v.Node,
				"storage":           v.Storage,
				pve.DataK8sCluster:  v.ClusterID,
			},
		},
		// The disk's age, not the first sync's: billing accrues from it.
		CreatedAt: v.CreatedAt,
		Info:      &cloud.Info{CreatedAt: v.CreatedAt},
	}
}
