### Fixed

- Deleting a project with object storage on Ceph RGW no longer stays in progress for good when the deletion needs more than one
  pass, for example because a database is still on its way out. Projects that hang this way end by themselves after the upgrade.
- Deleting a project also deletes a database or Kubernetes cluster whose create was cut off before the portal had recorded it. Before, the
  project could be reported as deleted while the database or cluster went on running. A project now stays in deletion while one
  of them is left, and the operator sees which one.
- Databases and clusters that earlier deletions left running are named in the API's log, with the steps in
  [managed-dbaas.md](../managed-dbaas.md#a-database-that-runs-for-a-deleted-project) and [managed-k8s.md](../managed-k8s.md). The portal
  does not delete them by itself.
- Creating a database goes on when the caller hangs up, and a database that cannot be recorded is deleted again.
- Rotating an S3 key goes on when the caller hangs up. On Ceph RGW the new key is stored before the old one is removed. If a rotation on
  RustFS was cut and the old secret may have ended, the answer says so and asks you to rotate once more, and the object pages say the
  same when the store does not accept the stored key.
