## 2026-12-31: What a removed node or a lost clone leaves ends with the cluster

`csigw.census.find` tells two cases apart that were one error. `errLost`: a quorate `/cluster/status`, read with the portal's token, does not name the row's node, or the provider no longer defines the store. The disk is gone for good, so the sync (`VolumeRows.settle`) and the release close the live row and log it. `errNoPlace` alone: no node offers the store now, or the node is only missing from `/nodes`, which a node that is not connected to its cluster answers with itself alone. The row stays then. The sync gets the portal's own client for this (`VolumeRows.Portal`), since Proxmox drops the gateway token's right together with the store. The gateway answers 404 instead of 403 for the status of such a store, which the CSI controller takes for a volume that is deleted.

`pve.Service.RemoveLostClones` destroys the untouched, stopped clones of a cluster's workers in the project's pool before the release looks at that pool. It runs only when the management cluster listed the cluster's Machines and none is left (`kamaji.MachinesGone`), or a registered cluster's objects are proven gone. It sends each delete as a holder operation bound to the config it read. The project teardown writes the reason why a cluster's release waits on the project.

The Proxmox provider's ninth patch (`delete-moved`, build `v0.9.2-pc.7`) asks for the node of a VM before it takes the VM for gone.

**Diagrams updated:** None. Updated the CSI gateway and Managed Kubernetes rows in `c3-components.md` and the `capmox.yml` text in `c2-containers.md`.
