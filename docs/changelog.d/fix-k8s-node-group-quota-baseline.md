### Fixed

- **Kubernetes: two node group edits of one cluster shortly after each other could pass the project's quota** (#679,
  refs #667, `internal/platform/project/cloud_kamaji_create.go`). A node group edit asked the quota for the new groups
  less the replicas on the cluster's row. Those are the Machines that exist, while the usage counts the project's
  servers and disks: after a scale-down the row is up to 15 minutes old, and after a scale-up the Machines exist
  before their VMs do, so the next edit subtracted workers the usage did not hold. With a limit of 5 servers, 5
  workers scaled down to 1 and then up to 9 passed. The edit now asks for the new groups less the workers the cluster
  holds as servers at that moment (the servers named after the cluster's id that do not carry the portal's creation
  stamp, and their root disks, from the same read as the usage), and never for less than before. A server a tenant
  names like a worker makes no room when the portal created it. One whose row has no creation stamp is still taken for
  a worker: after a scale-down it can stand in for a worker that is gone until the cluster's row is refreshed. The
  answer is the same `409 Quota exceeded for <key>`. An edit to no more workers than the cluster holds as servers, and
  no more than the replicas the cluster last reported, asks for nothing. While a scale-up is still cloning, the
  workers that are no servers yet are asked for again, so an edit made then, a scale-down to more workers than are
  servers too, is counted as its final total. While the cluster's row is older than a scale-up, an edit asks for the
  new groups less the replicas on that row, as before this fix. Not changed: the edits of two clusters of one project
  are still not counted against each other, because the workers one cluster has asked for are in no usage until they
  are servers. The Quota row of `docs/managed-k8s.md` names the other case an edit still counts short (the workers a
  removed node group left behind); the extra worker of a rolling replacement has an entry of its own in this release.
  The GPU limit is not concerned: a node group cannot hold a GPU flavor.
