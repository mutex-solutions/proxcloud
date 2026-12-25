## 2026-12-25: customer clusters get a storage driver that formats no disk it cannot read

**What changed**
- The cluster chart 0.3.2 installs proxmox-csi v0.22.1 (was v0.22.0), in the customer's cluster and as the controller on the services cluster. The calls
  that the CSI gateway allows stay the same.
- The operator's cluster list names the clusters with block volumes on an older chart (`kamaji.ClusterPin.DiskFormatRisk`).
- A chart that a cluster cannot move to is refused when it takes its turn (`kamaji.Service.TakeChartTurn`), before a credential is replaced. New among
  the reasons: a cluster with block volumes does not go from 0.3.2 or later back to an older chart.

**Why**
- The node plugin of v0.22.0 can take a disk with data for an empty one, when it was just attached and does not answer yet, and formats it. v0.23.0 has the fix
  too, but reads a store from `GET /storage`, which the gateway does not serve.
- A platform run writes the chart version of its BOM to the provider, also an older one, and a bump would then have brought the old driver back.

**Diagrams updated:** none, as no container and no edge changes. `c2-containers.md`: the row of the chart `proxmox-kamaji-cluster`. `c3-components.md`: the
row "CSI gateway".
