### Fixed

- **Create pressed again after a lost answer no longer makes a second database or Kubernetes cluster.** The console now
  sends an `Idempotency-Key` with these creates and with restores, as it does for servers. While the first try still
  runs it says so. When its result is not known, it says to look in the list first.
- **A database or cluster create that is refused before anything was made can be repeated with the same
  `Idempotency-Key`.** Before, a restore while the backup store was away, or a cluster without room, answered "Try
  again" and then `409` for ever for that key.
- **Disk autoscale no longer raises the billed size while the volumes have not grown.** When the storage class, a quota or
  a hanging resize kept a volume at its old size, every sync added another 20 %. Now, for every engine, the next step
  waits until the volume of each instance has the size before. On a database cluster of your own the provider's
  credential needs `get` on volume claims for this, as in `deploy/dbaas-cluster/rbac.yaml`.
- **A database whose marker Secret (`<id>-marker`) was removed by hand can be deleted again**, and so can its project.
  The delete answered `500` every time, and the database went on running and being billed.
