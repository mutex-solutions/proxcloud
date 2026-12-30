package project

import (
	"context"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/csigw"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/lbgw"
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

func checkRegisteredInfrastructure(ctx context.Context, repo *cloud.Repo, ips *PublicIPRepo, a cloud.ClusterLifecycle) error {
	rows, err := ips.ForServer(ctx, a.ComputeID, kamajiReservation(a.ClusterID))
	if err != nil {
		return err
	}
	if !registeredAddresses(a, rows) {
		return cloud.ErrClusterLifecycle
	}
	return csigw.NewStore(repo.DB()).CheckClusterDrained(ctx, a.ClusterID, a.ProjectID, a.ComputeID, a.Pool, a.SecretUIDs[kamaji.CSIGatewaySecretName(a.ClusterID)] != "")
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
		if err := verifyWorkers(); err != nil {
			return err
		}
		if err := checkRegisteredInfrastructure(ctx, repo, ips, a); err != nil {
			return err
		}
		if a.SecretUIDs[kamaji.LBGatewaySecretName(a.ClusterID)] != "" {
			reg := lbgw.NewStore(repo.DB())
			cred, err := reg.Credential(ctx, a.ClusterID)
			if err != nil {
				return err
			}
			if lb == nil || cred == nil || cred.ProjectID != a.ProjectID || cred.KubernetesServiceID != a.ServiceID || cred.ComputeServiceID != a.ComputeID || cred.Vnet != a.Bridge {
				return cloud.ErrClusterLifecycle
			}
			ext := lbClusterExternalID(a.ClusterID)
			cr, err := repo.FindByServiceIDAndExternalID(ctx, a.ComputeID, ext)
			if err != nil {
				return err
			}
			if cr != nil {
				balancer, err := lbOfRow(cr)
				if err != nil || cr.Type != cloud.TypeLoadBalancer || cr.ProjectID != a.ProjectID || balancer.Cluster == nil || balancer.Cluster.ID != a.ClusterID {
					return cloud.ErrClusterLifecycle
				}
			}
			if err := guard(); err != nil {
				return err
			}
			if err := lb(ctx, a.ComputeID, a.ProjectID, a.ClusterID); err != nil {
				return err
			}
			if live, err := repo.FindByServiceIDAndExternalID(ctx, a.ComputeID, ext); err != nil || live != nil {
				return cloud.ErrClusterLifecycle
			}
			if cred, err = reg.Credential(ctx, a.ClusterID); err != nil || cred == nil || cred.RevokedAt == nil {
				return cloud.ErrClusterLifecycle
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
			n, err := ips.col.DeleteMany(tc, pgdoc.M{"serviceId": a.ComputeID, "projectId": a.ProjectID, "networkId": a.Bridge, "serverId": kamajiReservation(a.ClusterID), "nic": ReservedNIC, "ip": pgdoc.M{"$in": a.Addresses}, "createdAt": a.AddressStamp.Format(time.RFC3339Nano)})
			if err != nil {
				return err
			}
			if n != int64(len(a.Addresses)) {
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
