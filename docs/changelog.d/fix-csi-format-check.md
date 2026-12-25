### Upgrade notes

- **Move every customer cluster with block volumes to cluster chart 0.3.2, before any of its nodes is replaced.** Until then its storage driver can
  format a volume that holds data: rarely, when Proxmox attached the disk to a node a moment ago and the node cannot read it yet. A
  Kubernetes upgrade, another flavor, a smaller node group and a drained node all attach volumes anew. The fault is in every release since `v0.4.0` (and its release candidate), the first with
  managed Kubernetes, and in every cluster chart from 0.1.10 to 0.3.1.
  - **What to do:** first get the Kubernetes provider's chart version to 0.3.2 or later. On a managed-services platform the upgrade to 0.18.0 sets it, and every platform run
    sets it again, on an older platform release back to the older one, so look at the provider's page. On a site that the installer built you set it there, after the etcd has
    [its CPU request](docs/install.md#a-cpu-request-for-an-etcd-that-runs). Then press **Bump all** on that page at a quiet hour; it names the clusters it concerns. A bump only asks for the
    update: replace nodes when the new driver runs on every node of the cluster. The steps, and how to look for traces of the fault:
    [managed-k8s.md](docs/managed-k8s.md#a-storage-driver-that-can-format-a-disk).
  - **What the move restarts:** the storage driver, for a moment, in which no volume is attached or created; cert-manager where the cluster has it; and the API servers once,
    from 0.2.1 and older ones, and from 0.2.2 and 0.3.0 only where the cluster has a single one. From 0.3.1 they are not restarted. Mounted volumes stay mounted, and no node is replaced.
  - **A site that updates and does nothing keeps the fault**: a portal upgrade moves no customer cluster.
  - Managed databases run on the platform's own cluster, whose driver is right since the platform BOM of `0.17.0`. A platform on an older one: upgrade it.

### Fixed

- **The storage driver of customer clusters no longer formats a disk it cannot read** (cluster chart `proxmox-kamaji-cluster` 0.3.2: proxmox-csi chart 0.5.16,
  driver v0.22.1). It waits up to 10 seconds for a disk that was just attached, and otherwise mounts nothing and tries again. The platform BOM pins
  the chart. On two test sites volumes went from worker to worker 24 times each with this driver: none was formatted, and every checksum was right.
- **A chart that a cluster cannot move to is refused before anything is written.** A new load balancer credential replaced the old one first, and the controller could then not sign in.
- After a new chart version is saved on the provider's page, **Bump all** offers that version without a reload, and says why a cluster was refused.

### Added

- The page of the Kubernetes provider names the clusters with block volumes whose storage driver has that fault, and the cluster list of the API marks them
  (`diskFormatRisk`).
- A cluster with block volumes that has the fixed driver does not go back to a chart without it: a bump, a platform update, a new load balancer credential or the switch
  to the CSI gateway is refused with a 409 when the provider's chart version is below 0.3.2.

### Security

- **The cert-manager add-on of customer clusters goes from v1.20.2 to v1.20.5** with the same chart (CVE-2026-62290, high: whoever could create an ACME Challenge in
  a namespace could use the DNS credentials of a ClusterIssuer). In such a cluster the roles `edit` and `admin` no longer allow to create a Challenge, or to create or
  change an Order.
