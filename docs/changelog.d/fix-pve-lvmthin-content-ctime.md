### Upgrade notes

- **On LVM or LVM-thin, the release of a deleted cluster that was stuck on its block volumes goes on after the upgrade
  and deletes them** (#1268), `Retain` PersistentVolumes included: with the release job in the first 24 hours after the
  cluster's deletion, later with the next full provider sync, or when its project is deleted. Without the job scheduler,
  start that sync with `POST /api/v1/admin/job/external-service/sync`; **Sync** on a single project does not release a
  cluster, and the full sync skips a disabled Kubernetes provider. Before the upgrade, copy what you still need off
  every block volume of such a cluster, on its other stores (ZFS, NFS, Ceph) too: the release stopped at the first
  volume it could not delete, and now deletes the rest as well. No page lists such clusters, but the API log names them
  before the upgrade: look for `syncjob: kamaji orphan sweep` (written by a full provider sync, one line for each
  Kubernetes provider) or `kamaji: release of a deleted cluster, will retry` (in the first 24 hours), with
  `csigw: delete <volume>` and `ctime` in the error. The error names only the first volume that failed; the cluster can
  have more. While the project exists, `GET /api/v1/admin/cloud-resource?type=VOLUME` shows them with the cluster's id
  in `data.volume.k8sCluster`, except those whose creation was never confirmed. Read from the code, not run on an
  installation; the string was seen on LVM-thin, and plain LVM sends it by Proxmox's source.
- **Bills for clusters' block volumes on LVM or LVM-thin can change with the first provider sync after the upgrade**
  (#1268), because the portal can compare them with the store again. The volumes of a cluster whose release was stuck
  were billed until now, except those whose creation or deletion was not finished, and so was a volume whose disk is
  gone. A missing disk stops being billed at the first sync, and a stuck cluster's volumes at the first sync after their
  deletion (without the job scheduler, start two full syncs). Nothing is credited. A volume whose creation was never
  confirmed, but whose disk exists, is billed from its creation, at most from the start of the current billing month. A
  volume whose recorded size is wrong is billed at the size Proxmox reports from then on. With a monthly price, a larger
  size is billed for the whole current month, or from the volume's creation if that was in this month. Read from the
  code, not run on an installation.

### Fixed

- **The content of an LVM-thin store can be read** (#1268, `internal/cloud/pve/storage.go`). Proxmox VE sends the
  creation time of such a volume as a string, and one such row made the portal refuse the whole list. The platform's
  Check then warned that the content of the boot store "could not be listed" and did not name the other VMs' disks on
  it. Everything else that lists a store's content through the same call reads the string too, among it the deletion of
  a cluster's block volumes, the check of the billed block volumes against the store, the platform's Remove and the
  deletion of a withdrawn template.
