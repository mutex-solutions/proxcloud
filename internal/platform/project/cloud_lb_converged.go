package project

import "github.com/mutex-solutions/proxcloud/internal/cloud/pve"

// lbConfigurationCurrent checks the exact files of a tenant-configured
// balancer. The caller must ALSO have completed a serving check or push in
// this pass. Cluster-managed balancers have their own per-Service readiness.
// StatusMessage is not part of the proof: a notice such as a pending package
// update says nothing of the configuration that is served.
func lbConfigurationCurrent(lb *loadBalancer) bool {
	if lb.Cluster != nil || lb.Status != lbStatusActive || lb.CertsHeld || lb.waiting ||
		lb.HeldSince != "" || lb.Left != "" || lb.Replacing != "" || lb.AppliedHash == "" {
		return false
	}
	for _, l := range lb.Listeners {
		// A certificate still being issued is deliberately omitted at render
		// time. A matching hash of that partial config is not convergence.
		if len(l.Certificates) != len(l.CertFiles) {
			return false
		}
	}
	for _, pool := range lb.Pools {
		for _, member := range pool.Members {
			if member.Missing {
				return false
			}
		}
	}
	if !lb.HA {
		return lb.ServerID != "" && !lb.HasUDP() && lb.AppliedHash == lbHash(pve.RenderHAProxy(lb.LBSpec)) && lbGensSeen(lb.CertGenerations, lb.certGens)
	}
	if len(lb.Appliances) != 2 || lb.Appliances[0].ServerID == lb.Appliances[1].ServerID || len(lb.VIPs) == 0 || lb.AppliedHash != lbAppliedHash(lb) {
		return false
	}
	current := lbHasConfig(lb)
	holders := 0
	for _, a := range lb.Appliances {
		if a.ServerID == "" || a.State != lbAppUp || a.Reason != "" || a.KeepalivedHash == "" || len(a.PendingProjectCerts) != 0 ||
			!current(a) || !lbGensSeen(a.CertGenerations, lb.certGens) {
			return false
		}
		if a.HoldsVIP {
			if a.Role != "MASTER" {
				return false
			}
			holders++
		} else if a.Role != "BACKUP" {
			return false
		}
	}
	return holders == 1
}
