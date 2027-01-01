## 2026-12-31: Snapshot reservations and managed Kubernetes worker and volume checks

The project API reserves provisioned disk space through the server row refresh on a snapshot create. Quota reads use the same snapshot inventory as billing. Proxmox admission checks the snapshot count and headroom on each store. Worker placement bounds disk totals before converting to bytes and checks new and larger disks against one capacity snapshot, including the even split on charts before 0.1.13.

The worker firewall watch matches Nodes to running VMs in the cluster's project pool or to the bound physical worker. Only a first-time protection can roll back on a failed watch. CSI migration reads tenant and services cluster claims across Kubernetes providers that can use the compute provider. Each new registry entry requires an operator-verified PV name and exact Proxmox volume ID; attachment alone no longer qualifies.
