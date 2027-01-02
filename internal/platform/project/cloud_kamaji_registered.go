package project

import (
	"context"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/csigw"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/lbgw"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

func registeredAddresses(a cloud.ClusterLifecycle, rows []PublicIP) bool {
	if len(a.Addresses) != kamajiWorkerAddrs+kamajiLBAddrs || len(rows) != len(a.Addresses) || a.AddressStamp.IsZero() {
		return false
	}
	seen := map[string]bool{}
	for _, r := range rows {
		if r.ServiceID != a.ComputeID || r.ProjectID != a.ProjectID || r.NetworkID != a.Bridge || r.ServerID != kamajiReservation(a.ClusterID) || r.NIC != ReservedNIC || r.ID != a.ComputeID+"/"+a.Bridge+"/"+r.IP || r.CreatedAt == nil || !r.CreatedAt.Equal(a.AddressStamp) || r.IP == "" || seen[r.IP] || !slices.Contains(a.Addresses, r.IP) {
			return false
		}
		seen[r.IP] = true
	}
	return true
}

func registeredLB(a cloud.ClusterLifecycle, cred *lbgw.Credential, state *lbgw.State, cr *cloud.CloudResource, closed bool) bool {
	if a.SecretUIDs[kamaji.LBGatewaySecretName(a.ClusterID)] == "" {
		return cred == nil && state == nil && cr == nil
	}
	if cred == nil || cred.ID != a.ClusterID || cred.ProjectID != a.ProjectID || cred.KubernetesServiceID != a.ServiceID || cred.ComputeServiceID != a.ComputeID || cred.Vnet != a.Bridge || cred.NetworkID == "" {
		return false
	}
	if closed {
		return cred.RevokedAt != nil && cr == nil && state == nil
	}
	if state != nil && (state.ID != a.ClusterID || state.CertificateProject != "" && state.CertificateProject != a.ProjectID) {
		return false
	}
	if cr == nil {
		return true
	}
	b, err := lbOfRow(cr)
	return err == nil && cr.Type == cloud.TypeLoadBalancer && cr.ProjectID == a.ProjectID && cr.ServiceID == a.ComputeID && cr.ExternalID == lbClusterExternalID(a.ClusterID) &&
		"lb-"+b.ID == cr.ExternalID && b.Cluster != nil && b.Cluster.ID == a.ClusterID && b.NetworkID == a.Bridge && b.NetworkRef == cred.NetworkID
}

func checkRegisteredLB(ctx context.Context, repo *cloud.Repo, a cloud.ClusterLifecycle, closed bool) error {
	reg := lbgw.NewStore(repo.DB())
	cred, err := reg.Credential(ctx, a.ClusterID)
	if err != nil {
		return err
	}
	state, err := reg.State(ctx, a.ClusterID)
	if err != nil {
		return err
	}
	cr, err := repo.FindByServiceIDAndExternalID(ctx, a.ComputeID, lbClusterExternalID(a.ClusterID))
	if err != nil {
		return err
	}
	if !registeredLB(a, cred, state, cr, closed) {
		return cloud.ErrClusterLifecycle
	}
	return nil
}

func checkRegisteredInfrastructure(ctx context.Context, repo *cloud.Repo, ips *PublicIPRepo, a cloud.ClusterLifecycle) error {
	rows, err := ips.ForServer(ctx, a.ComputeID, kamajiReservation(a.ClusterID))
	if err != nil {
		return err
	}
	if !registeredAddresses(a, rows) {
		return cloud.ErrClusterLifecycle
	}
	if err := checkRegisteredLB(ctx, repo, a, a.ReleasedAt != nil); err != nil {
		return err
	}
	csi := csigw.NewStore(repo.DB())
	required := a.SecretUIDs[kamaji.CSIGatewaySecretName(a.ClusterID)] != ""
	if err := csi.CheckClusterDrained(ctx, a.ClusterID, a.ProjectID, a.ComputeID, a.Pool, required); err != nil {
		return err
	}
	if required && a.AcceptedAt != nil {
		cred, err := csi.Credential(ctx, a.ClusterID)
		if err != nil || cred == nil || cred.RevokedAt == nil {
			return cloud.ErrClusterLifecycle
		}
	}
	return ctx.Err()
}

// settleCSI brings the CSI registry up to date before the drain check counts it: it finishes the cluster's tasks that
// Proxmox ended and no poll closed, and opens the rows of disks that an earlier release took for gone.
func settleCSI(ctx context.Context, ks *kamaji.Service, repo *cloud.Repo, csi *CSIGateway, a cloud.ClusterLifecycle) error {
	portal := func(ctx context.Context, id string) (*pve.Client, error) {
		ps, err := ks.WorkerProxmox(ctx, id)
		if err != nil {
			return nil, err
		}
		if ps == nil {
			return nil, cloud.ErrClusterLifecycle
		}
		return ps.C, nil
	}
	clients := []func(context.Context, string) (*pve.Client, error){portal}
	if csi != nil && csi.GW != nil {
		clients = slices.Insert(clients, 0, csi.GW)
	}
	reg := csigw.NewStore(repo.DB())
	if err := reg.SettleTasks(ctx, a.ClusterID, a.ComputeID, clients...); err != nil || csi == nil || csi.GW == nil {
		return err
	}
	return reg.RecoverVolumes(ctx, a.ClusterID, a.ComputeID, csi.GW, portal)
}

// The legacy hooks tolerate missing providers and partial cleanup. Registered
// release instead fails closed. Addresses stay reserved until all prior steps
// are confirmed, including a fresh complete worker census.
func registeredInfrastructure(ks *kamaji.Service, repo *cloud.Repo, ips *PublicIPRepo, csi *CSIGateway, lb func(context.Context, string, string, string) error) func(context.Context, cloud.ClusterLifecycle) error {
	return func(ctx context.Context, a cloud.ClusterLifecycle) error {
		guard := func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if ks.WorkerReleaseGuard != nil {
				return ks.WorkerReleaseGuard(ctx, a.ServiceID, a.ProjectID, a.ClusterID, a.ApplicationUID)
			}
			return nil
		}
		ps, err := ks.WorkerProxmox(ctx, a.ComputeID)
		if err != nil {
			return err
		}
		if ps == nil || ps.ServiceID != a.ComputeID || a.ServiceID != ks.ServiceID() {
			return cloud.ErrClusterLifecycle
		}
		verifyWorkers := func() error {
			if err := guard(); err != nil {
				return err
			}
			return ps.VerifyClusterWorkersGone(ctx, a.ProjectID, a.ClusterID, a.Pool)
		}
		// The caller has listed the cluster's Machines and found none (kamaji's clusterGone).
		if err := guard(); err != nil {
			return err
		}
		ps.RemoveLostClones(ctx, a.ProjectID, a.ClusterID)
		if err := verifyWorkers(); err != nil {
			return err
		}
		// Proxmox may have answered a call of the controller only after the delete closed the cluster's access: that task
		// is new since the last check, and the controller can no longer poll it.
		if err := settleCSI(ctx, ks, repo, csi, a); err != nil {
			return err
		}
		if err := checkRegisteredInfrastructure(ctx, repo, ips, a); err != nil {
			return err
		}
		if a.SecretUIDs[kamaji.LBGatewaySecretName(a.ClusterID)] != "" {
			if lb == nil {
				return cloud.ErrClusterLifecycle
			}
			if err := guard(); err != nil {
				return err
			}
			if err := lb(ctx, a.ComputeID, a.ProjectID, a.ClusterID); err != nil {
				return err
			}
			if err := checkRegisteredLB(ctx, repo, a, true); err != nil {
				return err
			}
		}
		if a.SecretUIDs[kamaji.CSIGatewaySecretName(a.ClusterID)] != "" {
			if csi == nil || csi.Reg == nil {
				return cloud.ErrClusterLifecycle
			}
			if cred, err := csi.Reg.Credential(ctx, a.ClusterID); err != nil || cred == nil || cred.RevokedAt == nil {
				return cloud.ErrClusterLifecycle
			}
		}
		if err := guard(); err != nil {
			return err
		}
		if err := ps.DeleteWorkerGroup(ctx, a.ProjectID, a.ClusterID); err != nil {
			return err
		}
		if group, err := ps.WorkerGroup(ctx, a.ProjectID, a.ClusterID); err != nil || group != "" {
			return cloud.ErrClusterLifecycle
		}
		if err := guard(); err != nil {
			return err
		}
		if err := ps.C.RevokeClusterTokens(ctx, a.ClusterID); err != nil {
			return err
		}
		if err := ps.C.VerifyClusterTokensGone(ctx, a.ClusterID); err != nil {
			return err
		}
		if err := verifyWorkers(); err != nil {
			return err
		}
		if err := guard(); err != nil {
			return err
		}
		return ctx.Err()
	}
}

// Keep the complete address set through marker deletion. Release it with the
// archive in one transaction or roll back both; no empty-list inference.
func archiveRegisteredCluster(ctx context.Context, repo *cloud.Repo, ips *PublicIPRepo, a cloud.ClusterLifecycle, archive func(context.Context) error) error {
	rows, err := ips.ForServer(ctx, a.ComputeID, kamajiReservation(a.ClusterID))
	if err != nil {
		return err
	}
	if !registeredAddresses(a, rows) {
		return cloud.ErrClusterLifecycle
	}
	commit := func() error {
		return repo.DB().WithTx(ctx, func(tc context.Context) error {
			// Revoking share access can take time: re-read the entire set after
			// that wait. Never release a replacement or a newly attached row.
			current, err := ips.ForServer(tc, a.ComputeID, kamajiReservation(a.ClusterID))
			if err != nil {
				return err
			}
			if !registeredAddresses(a, current) {
				return cloud.ErrClusterLifecycle
			}
			ids := make([]string, len(current))
			for i, row := range current {
				ids[i] = row.ID
			}
			n, err := ips.col.DeleteMany(tc, pgdoc.M{"_id": pgdoc.M{"$in": ids}, "serviceId": a.ComputeID, "projectId": a.ProjectID, "networkId": a.Bridge, "serverId": kamajiReservation(a.ClusterID), "nic": ReservedNIC, "ip": pgdoc.M{"$in": a.Addresses}, "createdAt": a.AddressStamp.Format(time.RFC3339Nano)})
			if err != nil {
				return err
			}
			if n != int64(len(a.Addresses)) {
				return cloud.ErrClusterLifecycle
			}
			if left, err := ips.ForServer(tc, a.ComputeID, kamajiReservation(a.ClusterID)); err != nil || len(left) != 0 {
				return cloud.ErrClusterLifecycle
			}
			return archive(tc)
		})
	}
	if ips.guard != nil {
		return ips.guard(ctx, a.ProjectID, rows, commit)
	}
	return commit()
}
