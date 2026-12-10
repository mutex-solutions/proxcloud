### Fixed

- **A project's sync no longer writes a row of another project** (#737, refs #721,
  `internal/cloud/providers/providers.go`, `internal/cloud/repo.go`). The scheduled sync found the row of a listed id by the service and the id alone, and its
  update or insert wrote whatever row held that id, with the lister's project. The Proxmox servers, volumes, images and
  networks prove their inventory and so only ever wrote rows of the project; the other syncs of a project did not
  compare: the disks of tenant clusters, Kubernetes clusters, databases, sandboxes, security groups, floating
  addresses, DNS zones, buckets and shares. A volume id names its VM's number (`<storage>:vm-<vmid>-disk-<n>`), and
  Proxmox gives a freed number to the next VM of any project, so another project's row could hold an id a tenant
  cluster's disk is listed under; no path to such a row was found (the CSI gateway refuses a disk name another cluster
  holds). Every sync of a project now leaves a row of another project as it is, with the warning `the id is held by a
  row of another project` in the log, the same text as the writes of #697. It compares on the read, and the update and
  the insert compare again on the row they find in their own transaction, so a row committed while the sync is on its
  way is left too. The listed resource gets its row once the other project's sync has retired the stale one. Until
  then the lister's reads do not show the resource, and the other project's reads still show the stale row; before,
  the sync moved that row into the lister's project. *Test.* `TestReconcileWritesNoRowOfAnotherProject`
  (`test/integration/cloud_reconcile_test.go`, PostgreSQL): a row of another project under a listed id, one committed
  between the read and the update, and one committed between the read and the insert keep their project, data and
  date (the first, seeded without `createdAt`, also gets none), and the project's own row is updated. Without the fix
  all three are written.
