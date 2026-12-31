package project

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/lbgw"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

const drainFresh = 40 * time.Second // one 30-second controller resync plus scheduling slack

// Under the room lock reuse a decision only across identical, uninterrupted PUTs.
// A withdrawal followed by the very same removal needs another pair confirmation.
func lbDrainEpoch(st, last *lbgw.State) {
	now := time.Now().UTC()
	st.UpdatedAt = &now // PutState stamps it again; lbStateDigest checks the TTL
	st.DrainEpoch = ""
	if last != nil && last.UpdatedAt != nil && !last.UpdatedAt.After(now) && now.Sub(*last.UpdatedAt) <= drainFresh {
		st.DrainEpoch = last.DrainEpoch
	}
	if st.DrainEpoch == "" || lbStateDigest(st) != lbStateDigest(last) {
		st.DrainEpoch = pgdoc.NewID()
	}
}

// A drain wait is narrower than a pool removal. Require a unique cordoned Node, its
// management-side address and an alternative in EVERY Service that selects it.
func lbDrainTargets(st *lbgw.State, project string, nodes []lbgw.Node, workers map[string]kamaji.WorkerDrain) {
	for _, n := range nodes {
		w, ok := workers[n.Name]
		if !ok || n.Drain == nil || !n.Drain.Cordoned || w.Address != n.Address || !slices.Contains(st.Nodes, n.Address) {
			continue
		}
		if slices.ContainsFunc(nodes, func(other lbgw.Node) bool {
			return (other.Name == n.Name) != (other.Address == n.Address)
		}) {
			continue
		}
		if !lbDrainSelected(st, w.Address) {
			continue
		}
		st.DrainTargets = append(st.DrainTargets, lbgw.DrainTarget{Address: w.Address, DrainIdentity: lbgw.DrainIdentity{
			Namespace: kamaji.NamespaceFor(project), Machine: w.Machine, MachineUID: w.UID, Infrastructure: w.Infrastructure, ProviderID: w.ProviderID,
		}})
	}
}

func lbDrainSelected(st *lbgw.State, addr string) bool {
	if !slices.Contains(st.Nodes, addr) {
		return false
	}
	selected := false
	for _, svc := range st.Services {
		if svc.Nodes != nil && !slices.Contains(*svc.Nodes, addr) {
			continue
		}
		keep := st.DrainMembers[svc.UID]
		if len(svc.Ports) == 0 || len(keep) == 0 || slices.Contains(keep, addr) {
			return false
		}
		selected = true
	}
	return selected
}

// Verify the actual membership, not merely absence: a missing pool, empty pool,
// stale UDP table or unrelated successful reload is not a successful removal.
func lbDrainPools(lb *loadBalancer, st *lbgw.State, addr string) bool {
	for _, p := range lb.Pools {
		for _, m := range p.Members {
			if m.Address == addr {
				return false
			}
		}
	}
	for _, svc := range st.Services {
		if svc.Nodes != nil && !slices.Contains(*svc.Nodes, addr) {
			continue
		}
		keep := st.DrainMembers[svc.UID]
		for _, port := range svc.Ports {
			name := lbClusterPoolPrefix(svc.UID) + strconv.Itoa(port.NodePort)
			if port.Protocol == "UDP" {
				name += "-udp"
			}
			found := false
			for _, pool := range lb.Pools {
				if pool.Name != name {
					continue
				}
				if found || len(pool.Members) != len(keep) || (pool.Protocol == "udp") != (port.Protocol == "UDP") {
					return false
				}
				for i, m := range pool.Members {
					if m.Missing || !m.Node || m.Address != keep[i] || m.Port != port.NodePort {
						return false
					}
				}
				found = true
			}
			if !found {
				return false
			}
		}
	}
	return true
}

// A cluster's ACTIVE/AppliedHash can come from just the holder. Bind the complete
// pass to both appliance identities AND their own current TCP/UDP file hashes.
// Recompute on read so an intervening partial row write cannot reuse the receipt.
func lbDrainReceipt(lb *loadBalancer, st *lbgw.State) string {
	if lb.Cluster == nil || st == nil || st.DrainEpoch == "" || st.ID != lb.Cluster.ID || len(lbDrainMembers(st)) == 0 || !lb.HA ||
		lb.Status != lbStatusActive || lb.CertsHeld || lb.HeldSince != "" || lb.Replacing != "" || lb.Left != "" ||
		len(lb.Appliances) != 2 || lb.Appliances[0].ServerID == lb.Appliances[1].ServerID ||
		lb.Appliances[0].HoldsVIP == lb.Appliances[1].HoldsVIP || len(lb.Pools) == 0 || lb.AppliedHash != lbAppliedHash(lb) {
		return ""
	}
	// The same decision can be re-sent for minutes without a new appliance
	// pass. A fresh PUT must never renew the earlier pair observation.
	if age := time.Since(lb.Cluster.DrainReadAt); age < 0 || age > drainFresh {
		return ""
	}
	current := lbHasConfig(lb)
	for _, a := range lb.Appliances {
		if a.ServerID == "" || a.State != lbAppUp || a.Reason != "" || a.KeepalivedHash == "" || len(a.PendingProjectCerts) != 0 || !current(a) ||
			(a.HoldsVIP && a.Role != "MASTER") || (!a.HoldsVIP && a.Role != "BACKUP") {
			return ""
		}
	}
	// A receipt from a replica that checked only files and listeners cannot
	// attest to the running backends during a rolling upgrade.
	raw, _ := json.Marshal([]any{"runtime-v1", lbStateDigest(st), lb.AppliedHash, lb.Appliances, lb.Cluster.DrainReadAt})
	return lbHash(string(raw))
}

// Admission reads only the two existing rows. No API-server reentry, PVE requests,
// locks, state writes or retries of its own. Never queue behind another deletion.
func (h *Handler) LBDrainWait(ctx context.Context, cred *lbgw.Credential, id lbgw.DrainIdentity) bool {
	if h.lbGW == nil || h.cloud == nil || cred.RevokedAt != nil || id.Namespace != kamaji.NamespaceFor(cred.ProjectID) {
		return false
	}
	ext := lbClusterExternalID(cred.ID)
	return waitForDrain(ctx, id, 300*time.Millisecond, func(ctx context.Context) (*lbgw.State, *loadBalancer) {
		st, err := h.lbGW.State(ctx, cred.ID)
		if err != nil || st == nil || st.ID != cred.ID {
			return nil, nil
		}
		row, err := h.cloud.FindByServiceIDAndExternalID(ctx, cred.ComputeServiceID, ext)
		if err != nil || row == nil || row.ProjectID != cred.ProjectID || row.Type != cloud.TypeLoadBalancer || row.ServiceID != cred.ComputeServiceID || row.ExternalID != ext {
			return nil, nil
		}
		lb, err := lbOfRow(row)
		if err != nil || lb.Cluster == nil || lb.Cluster.ID != cred.ID || lb.ID != strings.TrimPrefix(ext, "lb-") || lb.NetworkRef != cred.NetworkID {
			return nil, nil
		}
		if lb.Cluster.DrainAck != "" && lbDrainTarget(st, id) >= 0 {
			// A withdrawal can race the two reads. Only accept a receipt bracketed
			// by the same decision. Never hold the room lock in admission.
			latest, err := h.lbGW.State(ctx, cred.ID)
			if err != nil || latest == nil || latest.ID != cred.ID || latest.DrainEpoch != st.DrainEpoch || lbStateDigest(latest) != lbStateDigest(st) {
				return nil, nil
			}
		}
		return st, lb
	})
}

// lbDrainPossible says whether a later PUT of the same Services and workers could declare any drain (lbDrainSelected).
func lbDrainPossible(st *lbgw.State) bool {
	return slices.ContainsFunc(st.Nodes, func(addr string) bool {
		without := *st
		without.DrainMembers = map[string][]string{}
		for _, svc := range st.Services {
			without.DrainMembers[svc.UID] = slices.DeleteFunc(slices.Clone(st.Nodes), func(ip string) bool {
				return ip == addr || svc.Nodes != nil && !slices.Contains(*svc.Nodes, ip)
			})
		}
		return lbDrainSelected(&without, addr)
	})
}

func lbDrainTarget(st *lbgw.State, id lbgw.DrainIdentity) int {
	return slices.IndexFunc(st.DrainTargets, func(d lbgw.DrainTarget) bool { return d.DrainIdentity == id })
}

// waitForDrain returns once the pair confirmed the removal, or when it cannot. The DELETE can come before the
// controller's PUT that names the worker (cmd/lb-controller waits a second for more changes), so a pair in service
// with a recent state is given the rest of the caller's time to name it. A decision once seen must stay as it was.
func waitForDrain(ctx context.Context, id lbgw.DrainIdentity, interval time.Duration, read func(context.Context) (*lbgw.State, *loadBalancer)) bool {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	var digest string
	for ctx.Err() == nil {
		st, lb := read(ctx)
		if st == nil || lb == nil || lb.Cluster == nil || st.UpdatedAt == nil || time.Since(*st.UpdatedAt) < 0 || time.Since(*st.UpdatedAt) > drainFresh ||
			!lb.HA || len(lb.Appliances) != 2 || lb.Appliances[0].ServerID == lb.Appliances[1].ServerID || lb.Replacing != "" {
			return false
		}
		if i := lbDrainTarget(st, id); i >= 0 {
			if st.DrainEpoch == "" || !lbDrainSelected(st, st.DrainTargets[i].Address) {
				return false
			}
			if next := lbStateDigest(st); digest != "" && next != digest {
				return false // the decision was superseded
			} else {
				digest = next
			}
			if ack := lb.Cluster.DrainAck; ack != "" && ack == lbDrainReceipt(lb, st) {
				return lbDrainPools(lb, st, st.DrainTargets[i].Address) && ctx.Err() == nil
			}
		} else if digest != "" || !lbDrainPossible(st) || (lb.Status != lbStatusActive && lb.Status != lbStatusDegraded) {
			return false // withdrawn, or nothing that a later PUT could take the worker out of
		}
		select {
		case <-ctx.Done():
			return false
		case <-tick.C:
		}
	}
	return false
}
