package kamaji

import (
	"net/netip"
	"strings"
)

// WorkerDrain is management API evidence for an optional pre-stop wait. Older Machines
// without it can still leave the pools, but never hold up an infrastructure delete.
type WorkerDrain struct {
	Machine, UID, Infrastructure, ProviderID, Address string
}

func workerDrain(m map[string]any, ns, cluster string) (WorkerDrain, bool) {
	d := WorkerDrain{Machine: digStr(m, "metadata", "name"), UID: digStr(m, "metadata", "uid"),
		Infrastructure: digStr(m, "spec", "infrastructureRef", "name"), ProviderID: digStr(m, "spec", "providerID")}
	if d.Machine == "" || d.UID == "" || d.Infrastructure == "" || !strings.HasPrefix(d.ProviderID, "proxmox://") || d.ProviderID == "proxmox://" ||
		digStr(m, "metadata", "namespace") != ns || digStr(m, "metadata", "deletionTimestamp") == "" ||
		dig(m, "metadata", "labels", "cluster.x-k8s.io/control-plane") != nil || digStr(m, "spec", "clusterName") != cluster ||
		digStr(m, "spec", "infrastructureRef", "apiGroup") != infraGroup || digStr(m, "spec", "infrastructureRef", "kind") != "ProxmoxMachine" {
		return WorkerDrain{}, false
	}
	addresses, _ := dig(m, "status", "addresses").([]any)
	for _, address := range addresses {
		a, _ := address.(map[string]any)
		ip, err := netip.ParseAddr(digStr(a, "address"))
		if digStr(a, "type") != "InternalIP" || err != nil || !ip.Is4() {
			continue
		}
		if d.Address != "" && d.Address != ip.String() {
			return WorkerDrain{}, false
		}
		d.Address = ip.String()
	}
	return d, d.Address != ""
}
