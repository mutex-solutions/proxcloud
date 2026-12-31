package metal

import (
	"context"
	"github.com/jackc/pgx/v5"
)

// WorkerCheck names an existing portal cluster row, never a caller-supplied
// provider, network, machine address or Kubernetes API endpoint.
type WorkerCheck struct {
	ProjectID    string `json:"project_id"`
	ClusterRowID string `json:"cluster_row_id"`
	Generation   int64  `json:"generation"`
	Revision     int64  `json:"revision"`
}

type WorkerCandidate struct {
	Binding                      NetworkBinding
	MachineID, Site, ProxmoxNode string
}

func (s *Store) WorkerCandidate(ctx context.Context, id, site string, in WorkerCheck) (WorkerCandidate, error) {
	return workerCandidate(ctx, s.db.Pool, id, site, in)
}

type workerReader interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func workerCandidate(ctx context.Context, q workerReader, id, site string, in WorkerCheck) (WorkerCandidate, error) {
	if !validID(id) || !validID(in.ProjectID) || !validID(in.ClusterRowID) || !validID(site) || in.Generation < 1 || in.Revision < 1 {
		return WorkerCandidate{}, ErrInvalid
	}
	// One primary-DB snapshot, re-read after remote observations. No transaction
	// is held across a provider call. No inventory record does NOT mean CPU-only.
	var c WorkerCandidate
	err := q.QueryRow(ctx, `SELECT b.binding,l.machine_id,d.site,m.identity->>'proxmox_node'
FROM metal_leases l
JOIN metal_machines m ON m.id=l.machine_id
JOIN metal_gpu_inventories hw ON hw.machine_id=m.id AND hw.card_count=0
JOIN metal_deliveries d ON d.lease_id=l.id AND d.phase='delivered' AND d.site=m.identity->>'site'
JOIN metal_network_bindings b ON b.lease_id=l.id AND b.binding->>'lease_id'=l.id AND b.binding->>'project_id'=l.project_id
  AND b.binding->>'generation'=l.generation::text AND b.binding->>'service_id'=b.service_id AND b.binding->>'vnet'=b.vnet
JOIN "pvePublicIp" ip ON ip.id=b.service_id||'/'||b.vnet||'/'||(b.binding->>'ip')
  AND ip.doc->>'serviceId'=b.service_id AND ip.doc->>'projectId'=l.project_id AND ip.doc->>'networkId'=b.vnet
  AND ip.doc->>'ip'=b.binding->>'ip' AND ip.doc->>'nic'=$6 AND ip.doc->>'serverId'=$7
JOIN "project" p ON p.id=l.project_id AND p.doc->>'status'='ENABLED'
WHERE l.id=$1 AND l.project_id=$2 AND l.generation=$3 AND l.revision=$4 AND d.site=$5 AND l.assignment_mode='dedicated' AND l.assignment_state='offline_handover_verified'`,
		id, in.ProjectID, in.Generation, in.Revision, site, AddressNIC, AddressOwner(id)).Scan(&c.Binding, &c.MachineID, &c.Site, &c.ProxmoxNode)
	if err != nil {
		return WorkerCandidate{}, rowError(err)
	}
	if c.Binding.NetworkRequest.Validate() != nil || !validID(c.MachineID) || !validID(c.ProxmoxNode) {
		return WorkerCandidate{}, ErrConflict
	}
	return c, nil
}

// A successful check does not reserve capacity or authorize a join.
type WorkerReport struct {
	LeaseID            string `json:"lease_id"`
	Generation         int64  `json:"generation"`
	Revision           int64  `json:"revision"`
	ClusterRowID       string `json:"cluster_row_id"`
	ApplicationUID     string `json:"application_uid"`
	VMWorkersAtMaximum int    `json:"vm_workers_at_maximum"`
	JoinAuthorized     bool   `json:"join_authorized"`
}
