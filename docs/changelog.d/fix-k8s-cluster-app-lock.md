### Fixed

- **Kubernetes: two changes of one cluster no longer undo each other** (#738, refs #721,
  `internal/cloud/kamaji/service.go`, `internal/platform/project/cloud_kamaji_create.go`,
  `internal/platform/project/cloud_lb_cluster_pve.go`, `internal/platform/project/cloud_kamaji_csimigrate.go`,
  `cmd/api/main.go`). Every change of a cluster reads its Application and writes all of it back, and only node group
  edits and upgrades waited for each other: a change that crossed another one (an OIDC change and an upgrade, for
  example) wrote back the values it had read, and the other change was lost. One that read the values before a node
  group was removed, and wrote after the delete, put the group back, and new workers were made in place of the drained
  ones. The later pass of the sync and of a read of the clusters could delete the old MachineDeployment of a moved group
  that an edit had just put back on that node. The read and the write of a change, and the reads and the deletes of a
  prune, now run under one lock of the cluster (`k8s-app-<provider id>-<cluster id>` in the `shedLock` table, so across
  API replicas): `UPGRADE`, `SET_NODE_GROUPS`, `SET_OIDC`, `SET_ADDONS`, `APPLY_PLATFORM_UPDATE` and the operator's
  changes of one cluster run one after the other. A change waits up to 30 s for another change of the same cluster, then
  answers `409 Another change of this cluster is running. Try again in a moment.` and changes nothing; the operator's
  switch to the CSI gateway and load balancer controller enable take the lock before their first write (disk rows,
  credential, Secrets), so their 409 leaves those as they were. The later pass does not wait and leaves the cluster to
  the next pass. Changes of different clusters do not wait for each other. Proven by tests that run each crossing 50
  times with the lock and 50 times without it as the control (`docs/managed-k8s.md`, "A node group that is removed");
  not run on a lab.
