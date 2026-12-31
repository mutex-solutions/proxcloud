package project

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/netip"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// RunnerNetworkQualification supplies only site-reviewed, current values (not
// HTTP or environment input). It must attest that no project or other allocator
// owns this isolated zone/subnet and all site-local destinations are denied.
// Resolve must refuse unqualified image/storage/network, or any missing S-gate.
type RunnerNetworkQualification interface {
	Settings(context.Context, runners.Pool, runners.VM) (RunnerNetworkSettings, error)
}
type RunnerNetworkSettings struct{ CIDR, Gateway, Resolver, Deny string }
type runnerLeases struct {
	db   *pgdoc.DB
	site RunnerNetworkQualification
}
type runnerLeaseRow struct {
	Project, Pool, Service, Node string
	VMID                         int
	Attachment                   pve.RunnerAttachment
}

func NewRunnerSiteLeases(db *pgdoc.DB, site RunnerNetworkQualification) RunnerSiteLeases {
	if db == nil || site == nil {
		return nil
	}
	return &runnerLeases{db, site}
}

func runnerLeaseOwner(p runners.Pool, v runners.VM) runnerLeaseRow {
	return runnerLeaseRow{Project: p.ProjectID, Pool: p.ID, Service: p.ServiceID, Node: v.Placement.Node, VMID: v.VMID, Attachment: pve.RunnerAttachment{Slot: v.ID, Cluster: v.Cluster, UUID: v.UUID}}
}
func (r runnerLeaseRow) owns(p runners.Pool, v runners.VM) bool {
	return r.Project == p.ProjectID && r.Pool == p.ID && r.Service == p.ServiceID && r.Node == v.Placement.Node && r.VMID == v.VMID && r.Attachment.Valid(v.ID, v.Cluster, v.UUID)
}
func runnerAddress(settings RunnerNetworkSettings, used map[string]bool) (string, error) {
	s, e := netip.ParsePrefix(settings.CIDR)
	gw, e2 := netip.ParseAddr(settings.Gateway)
	if e != nil || e2 != nil || !s.Addr().Is4() || !s.Addr().IsPrivate() || s.Masked() != s || s.Bits() < 16 || s.Bits() > 30 || !s.Contains(gw) {
		return "", runners.ErrBlocked
	}
	for ip := s.Addr().Next(); ip.IsValid() && s.Contains(ip.Next()); ip = ip.Next() {
		if ip != gw && !used[ip.String()] {
			return ip.String(), nil
		}
	}
	return "", runners.ErrBlocked
}
func (l *runnerLeases) Resolve(ctx context.Context, p runners.Pool, v runners.VM) (pve.RunnerAttachment, error) {
	var a pve.RunnerAttachment
	if v.PoolID != p.ID || p.ProjectID == "" || p.ID == "" || v.ID == "" || v.VMID < 100 || v.UUID == "" || v.Cluster == "" || v.Placement.ServiceID != p.ServiceID {
		return a, runners.ErrBlocked
	}
	settings, e := l.site.Settings(ctx, p, v)
	if e != nil {
		return a, runners.Refused("site network", e)
	}
	store := l.db.C("runner_address")
	if e = store.Ensure(ctx); e != nil {
		return a, e
	}
	e = l.db.WithTx(ctx, func(tc context.Context) error {
		if e := l.db.LockXact(tc, "runner-address:"+v.Cluster); e != nil {
			return e
		}
		var r runnerLeaseRow
		ok, e := store.GetForUpdate(tc, v.ID, &r)
		if e != nil {
			return e
		}
		if ok {
			a = r.Attachment
			if !r.owns(p, v) || a.CIDR != settings.CIDR || a.Gateway != settings.Gateway || a.Resolver != settings.Resolver || a.Deny != settings.Deny || (v.Attachment.Lease != "" && v.Attachment != a) {
				return runners.Refused("the stored lease differs from this VM or the site network", nil)
			}
			return nil
		}
		if v.Runtime != runners.LeaseIntent || v.Attachment.Lease != "" {
			return runners.Refused("the stored lease is missing", nil)
		} // never reallocate a missing existing lease
		var rows []runnerLeaseRow
		if e = store.Find(tc, pgdoc.M{"Attachment.Cluster": v.Cluster}, &rows); e != nil {
			return e
		}
		used := map[string]bool{}
		macs := map[string]bool{}
		for _, r := range rows {
			at := r.Attachment
			if !at.Valid(at.Slot, v.Cluster, at.UUID) || used[at.IP] || macs[at.MAC] {
				return runners.Refused("another stored lease is invalid or used twice", nil)
			}
			used[at.IP], macs[at.MAC] = true, true
		}
		ip, e := runnerAddress(settings, used)
		if e != nil {
			return runners.Refused("no free address in the runner network", nil)
		}
		r = runnerLeaseOwner(p, v)
		a = r.Attachment
		a.Lease = pgdoc.NewID()
		h := sha256.Sum256([]byte(v.Cluster + "/" + a.Lease))
		a.MAC = fmt.Sprintf("02:%02x:%02x:%02x:%02x:%02x", h[0], h[1], h[2], h[3], h[4])
		a.IP, a.CIDR, a.Gateway, a.Resolver, a.Deny = ip, settings.CIDR, settings.Gateway, settings.Resolver, settings.Deny
		if !a.Valid(v.ID, v.Cluster, v.UUID) || macs[a.MAC] {
			return runners.Refused("the new lease is not valid", nil)
		}
		r.Attachment = a
		return store.Upsert(tc, v.ID, r)
	})
	if e != nil {
		return pve.RunnerAttachment{}, e
	}
	return a, nil
}

func (l *runnerLeases) Release(ctx context.Context, p runners.Pool, v runners.VM) error {
	if v.State != runners.Removing || v.Runtime == "" || v.ID == "" || v.Cluster == "" || v.UUID == "" || v.PoolID != p.ID {
		return runners.ErrBlocked
	}
	s := l.db.C("runner_address")
	if e := s.Ensure(ctx); e != nil {
		return e
	}
	return l.db.WithTx(ctx, func(tc context.Context) error {
		if e := l.db.LockXact(tc, "runner-address:"+v.Cluster); e != nil {
			return e
		}
		var r runnerLeaseRow
		ok, e := s.GetForUpdate(tc, v.ID, &r)
		if e != nil || !ok {
			return e
		}
		if !r.owns(p, v) || v.Attachment.Lease != "" && r.Attachment != v.Attachment || v.Attachment.Lease == "" && v.Runtime != runners.LeaseIntent {
			return runners.ErrConflict
		}
		_, e = s.DeleteByID(tc, v.ID)
		return e
	})
}
