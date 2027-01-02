package syncjob

// addressclaims.go: the sync writes the addresses of what it finds into the portal's table. A portal whose database was
// restored from a backup finds the servers and clusters made since on the providers and makes their rows again. Without
// their addresses in the table, the next customer would get one that a running server has.

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

// auditAddressConflict: a server has an address that the table gives to another one. Nothing is changed on either.
const auditAddressConflict = "ADDRESS_CONFLICT"

// claimAddresses claims what the configurations of the project's servers show: private addresses in networks where the
// platform assigns them, public ones, and those that move between the VMs of a load balancer pair.
func (j *Job) claimAddresses(ctx context.Context, ps *pve.Service, p *project.Project, es *externalservice.ExternalService, servers *pve.ServerSyncProvider) {
	if j.ipInventory == nil {
		return
	}
	shown, err := servers.Addresses(ctx)
	if err != nil {
		j.log.Warn("syncjob: read the addresses of servers, retrying on the next sync", "project", p.ID, "serviceId", es.ID, "err", err)
		return
	}
	if len(shown) == 0 {
		return
	}
	networks, err := j.cloud.FindByServiceProjectAndType(ctx, es.ID, p.ID, cloud.TypeNetwork)
	if err != nil {
		j.log.Warn("syncjob: read the networks of a project, its addresses wait for the next sync", "project", p.ID, "serviceId", es.ID, "err", err)
		return
	}
	rows, err := j.cloud.FindByServiceProjectAndType(ctx, es.ID, p.ID, cloud.TypeServer)
	if err != nil {
		j.log.Warn("syncjob: read the servers of a project, its addresses wait for the next sync", "project", p.ID, "serviceId", es.ID, "err", err)
		return
	}
	byVM := make(map[string]*cloud.CloudResource, len(rows))
	for i := range rows {
		byVM[rows[i].ExternalID] = &rows[i]
	}
	for _, a := range shown {
		pool := addressPool(es, networks, a)
		if pool == nil {
			continue
		}
		_, prefix, _ := pool.Pool()
		ip := project.PublicIP{ServiceID: es.ID, NetworkID: a.Network, IP: a.IP, Prefix: cmp.Or(a.Prefix, prefix),
			ProjectID: p.ID, ServerID: strconv.Itoa(a.VMID), NIC: a.NIC}
		if a.LB != "" {
			ip.ServerID = project.LBAddressOwner(a.LB)
		} else if row := byVM[ip.ServerID]; row != nil && a.UUID != "" && row.Data["pveUUID"] == a.UUID {
			ip.RowID = row.ID
		}
		j.claim(ctx, es, ip,
			func(ctx context.Context) (bool, error) {
				if has, err := ps.HasGuestAddress(ctx, a); err != nil || !has {
					return false, err
				}
				// An unsettled restore brought the archive's address and filter, and its settlement goes by the allocations. Asked
				// after the config is read: the record is there before the restore begins, and ends once the addresses are right.
				restored, err := j.cloud.ServersWithVolumeRestore(ctx, es.ID, p.ID)
				return !slices.ContainsFunc(restored, func(r cloud.CloudResource) bool { return r.ExternalID == strconv.Itoa(a.VMID) }), err
			})
	}
}

// addressPool is the pool the platform would have given a from, nil when it gives out no such address: one of a network
// with DHCP, one outside the ranges of the public network, or one on a bridge that is not the project's.
func addressPool(es *externalservice.ExternalService, networks []cloud.CloudResource, a pve.GuestAddress) *externalservice.PVEPublicNetwork {
	if a.NIC != "net0" { // the first NIC is always on a network of the project
		for _, pn := range es.PVENetworkConfig().PublicNetworks {
			if pn.ID == a.Network && pn.Offers(a.IP) {
				return &pn
			}
		}
	}
	for i := range networks {
		if networks[i].ExternalID != a.Network {
			continue
		}
		network, _ := networks[i].Data["network"].(map[string]any)
		subnets, _ := network["subnetDetails"].([]any)
		for _, s := range subnets {
			sub, _ := s.(map[string]any)
			cidr, _ := sub["cidr"].(string)
			gateway, _ := sub["gateway"].(string)
			if sub["staticPool"] != true {
				continue
			}
			if a.IP == gateway {
				if pool := project.GatewayPool(a.Network, cidr); pool != nil && pool.Offers(a.IP) {
					return pool
				}
			}
			pool := externalservice.PVEPublicNetwork{ID: a.Network, CIDR: cidr, Gateway: gateway}
			if pool.Offers(a.IP) {
				return &pool
			}
		}
	}
	return nil
}

// claimClusterAddresses claims the addresses that a Kubernetes cluster got at its create, off its own settings on the
// management cluster: no VM shows the ones its workers do not use yet.
func (j *Job) claimClusterAddresses(ctx context.Context, p *project.Project, es *externalservice.ExternalService, ks *kamaji.Service) {
	if j.ipInventory == nil {
		return
	}
	clusters, err := j.cloud.FindByServiceProjectAndType(ctx, es.ID, p.ID, cloud.TypeKubernetesCluster)
	if err != nil {
		j.log.Warn("syncjob: read the clusters of a project, their addresses wait for the next sync", "project", p.ID, "serviceId", es.ID, "err", err)
		return
	}
	for i := range clusters {
		id := clusters[i].ExternalID
		if all, err := j.ipInventory.ClusterReserved(ctx, p.ID, id); err != nil || all {
			continue
		}
		n, err := ks.ClusterNetwork(ctx, id)
		if err != nil || n.ProjectID != p.ID {
			j.log.Warn("syncjob: the reserved addresses of a cluster cannot be read, retrying on the next sync", "project", p.ID, "serviceId", es.ID, "cluster", id, "err", err)
			continue
		}
		compute, err := j.services.Get(ctx, n.ComputeServiceID)
		if err != nil || n.Bridge == "" {
			j.log.Warn("syncjob: the network of a cluster is not known, its addresses are not claimed", "project", p.ID, "serviceId", es.ID, "cluster", id, "err", err)
			continue
		}
		for _, ip := range append(n.Workers, n.LoadBalancers...) {
			j.claim(ctx, compute, project.ClusterAddress(compute.ID, n.Bridge, p.ID, id, strings.TrimSuffix(ip, "/32"), n.Prefix),
				func(ctx context.Context) (bool, error) {
					_, err := ks.ClusterNetwork(ctx, id)
					return err == nil, err
				})
		}
	}
}

// claim writes one allocation. One that another server holds is told to the operator, once while it lasts: an ERROR line
// and an audit event on the provider.
func (j *Job) claim(ctx context.Context, es *externalservice.ExternalService, a project.PublicIP, still func(context.Context) (bool, error)) {
	claimed, holder, err := j.ipInventory.Claim(ctx, a, still)
	about := map[string]any{"projectId": a.ProjectID, "server": a.ServerID, "network": a.NetworkID, "address": a.IP}
	if err != nil {
		j.log.Warn("syncjob: claim the address of a server, retrying on the next sync", "serviceId", es.ID, "about", about, "err", err)
		return
	}
	if claimed {
		j.log.Info("syncjob: claimed an address that was in use and not in the table", "serviceId", es.ID, "about", about)
	}
	key := es.ID + "/" + a.NetworkID + "/" + a.IP + "/" + a.ServerID
	if holder == nil || holder.IsHold() { // a hold is nobody's: the address is claimed once its old reverse name is gone
		j.conflicts.Delete(key)
		return
	}
	if _, told := j.conflicts.LoadOrStore(key, true); told {
		return
	}
	about["heldByProjectId"], about["heldByServer"] = holder.ProjectID, holder.ServerID
	j.log.Error("a server uses an address that is allocated to another one; nothing was changed on either",
		"alert", "pve_address_conflict", "serviceId", es.ID, "service", es.Name, "about", about)
	j.providerAudit(es, auditAddressConflict, audit.OutcomeFailure,
		"Server "+a.ServerID+" uses "+a.IP+" on "+a.NetworkID+", which is allocated to server "+holder.ServerID, j.now(), about)
}
