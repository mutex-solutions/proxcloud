### Upgrade notes

- **A database or a Kubernetes cluster that is removed from the database cluster or the management cluster by other
  means stays listed while its row is younger than two minutes** (#801, refs #780,
  `internal/cloud/dbaas/syncprovider.go`, `internal/cloud/kamaji/syncprovider.go`). The row of a database that the
  database cluster's list does not hold, or of a Kubernetes cluster that the management cluster's list does not hold,
  was archived by the next list, read of one Kubernetes cluster or services sync, whatever its age, and a read of such a
  Kubernetes cluster answered `404` from then on. A row created less than two minutes ago is now kept: the list shows
  it, and a read of the one Kubernetes cluster answers `200` with the cached row, until the first refresh after the row
  is two minutes old. The two minutes count from the creation of the row, which is the create, or the refresh that found
  a database or a Kubernetes cluster with no row. The other side of the same rule: a database or a Kubernetes cluster
  whose row was archived and that is on the database cluster or the management cluster again, for example put back by
  hand, is listed again at the first refresh two minutes after the archive, where it was listed again at the next
  refresh. It gets a new id, as before. A delete through ProxCloud archives the row at once, as before. Nothing is
  migrated, and nothing is to be done at the upgrade.
- **A read of one database that is gone from the database cluster answers `404`, where it answered `200`** (#801, refs
  #777, `internal/platform/project/cloud_writes.go`). `GET /project/{id}/cloud/{resourceId}` answered the cached row of
  such a database until a list of the project's databases or the 15-minute services sync archived the row, and `404`
  after that. The read now archives the row itself, as the list does, and answers `404` (`Resource not found`), once the
  row is two minutes old (the note above). A database deleted through ProxCloud answered `404` at once before and still
  does. Nothing is migrated, and nothing is to be done at the upgrade.

### Fixed

- **Databases and clusters: one created while a list of the project is under way keeps its row and its id** (#801, refs
  #780, `internal/cloud/dbaas/syncprovider.go`, `internal/cloud/kamaji/syncprovider.go`). The refresh behind a list of
  the project's databases or Kubernetes clusters, a read of one Kubernetes cluster and the 15-minute services sync reads
  the database cluster or the management cluster first and the project's rows afterwards, and archives a row whose
  database or Kubernetes cluster that first read does not hold. A create applies its Application and then inserts its
  row: when both fell between the two reads of a refresh, the refresh archived the new row. The id the create had
  answered then answered `404`, and the next refresh wrote a new row for the database or Kubernetes cluster, with
  another id and another creation date. The customer console lists the databases every 15 seconds while one is not
  settled, which is when a second create could meet a refresh. The two providers of the refresh now say, as the Proxmox
  ones do, that a row is kept for two minutes from its creation (`VanishGrace`); an older row whose database or
  Kubernetes cluster is not there is archived as before. The other order needs no change and is held by a test too: a
  refresh that runs between a create's apply and its insert writes a row, and the create's insert lands on that row.
  Proven by tests through the list and the create routes, with a fake database cluster, a fake management cluster and a
  fake Proxmox (`test/integration/dbaas_refresh_grace_test.go`, `kamaji_refresh_grace_test.go`); they hold the two
  minutes too. Not seen on a deployment, and not verified on a lab.
- **Databases: a read of one database follows the database cluster** (#801, refs #777,
  `internal/platform/project/cloud_writes.go`, `cloud_dbaas.go`, `handler.go`, `internal/platform/mcp/tools_client.go`).
  `GET /project/{id}/cloud/{resourceId}` (the MCP tool `get_cloud_resource`) answered a database from the cached row,
  which after the create only a list of the project's databases and the 15-minute services sync brought up to date. A
  caller that created a database and waited for it with reads of that one database read `PENDING` with no endpoint until
  one of the two ran, and after `SET_PARAMETERS` it read the settings of before the change. The read now runs the list's
  read-through first, as a read of one Kubernetes cluster does, and answers the status, the endpoint and the settings
  the database cluster has now. It refreshes from the database's own service only: the clusters of the project's other
  database services are not asked. When the database cluster cannot be read, the cached row is the answer with `200`, as
  before; when it is the list of the database cluster that fails, the API log has the warning `dbaas: live database list
  refresh`. A database of another project answers `404` before the database cluster is asked. There is no minimum
  interval between refreshes and the read has no deadline of its own: what bounds it today is the cluster client's
  timeout of 30 seconds per call, so a read made while the database cluster does not answer can take that long. The
  description of `get_cloud_resource` and the comment of the route said "live-refreshed" for every type: they now name
  the four types that are refreshed from their provider (a server, a bucket, a Kubernetes cluster, a managed database).
  `docs/api.md` ("Reading one resource"), `docs/cloud-integration.md` and `docs/architecture.md` name the same four, and
  `docs/managed-dbaas.md` says what a read of one database does. A read of one sandbox is unchanged. Proven by tests
  with a fake database cluster (`test/integration/dbaas_read_test.go`). Not verified on a lab.
- **Databases: a database whose load balancer Service cannot be read no longer holds up the refresh of the others**
  (#801, refs #777, `internal/cloud/dbaas/syncprovider.go`). The refresh read the writer Service of every database of
  the project on that service, and one failed read failed the whole refresh: a list and a read of one database then
  answered the cached rows of all of them. The database whose Service cannot be read is now left out of that refresh
  and its row is kept as it is, neither changed nor archived, whatever its age; the others follow the database cluster.
  Proven by a test with a fake database cluster (`test/integration/dbaas_read_test.go`). Not verified on a lab.
- **Resources: a delete archives a row and takes it away in one commit** (#801, refs #780, `internal/cloud/repo.go`).
  `DeleteAndArchive` took the row away and wrote its history in two writes. A refresh whose list was taken before the
  delete and that read between the two found neither the row nor the history its recreate guard reads, and wrote the
  row back under a new id; with the two-minute grace above, a database or a Kubernetes cluster written back that way
  stayed listed for two minutes after its delete. The two writes now commit together. Proven by tests on PostgreSQL: a
  delete and a create made while a refresh is under way, through two more refreshes (the deleted row stays away, the
  created one keeps its id), and a reader that watches each of a hundred deletes (`test/integration/
  reconcile_delete_grace_test.go`). Not seen on a deployment.
