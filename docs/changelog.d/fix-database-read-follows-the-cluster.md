### Upgrade notes

- **A database or a Kubernetes cluster that is removed from the database cluster or the management cluster by other
  means stays listed while its row is younger than two minutes** (refs #780, `internal/cloud/dbaas/syncprovider.go`,
  `internal/cloud/kamaji/syncprovider.go`). The row of a database that the database cluster's list does not hold, or
  of a Kubernetes cluster that the management cluster's list does not hold, was archived by the next list, read of one
  Kubernetes cluster or services sync, whatever its age, and a read of such a Kubernetes cluster answered `404` from
  then on. A row created less than two minutes ago is now kept: the list shows it, and a read of the one Kubernetes
  cluster answers `200` with the cached row, until the first refresh after the row is two minutes old. The two minutes
  count from the creation of the row, which is the create, or the refresh that found a database or a Kubernetes
  cluster with no row. The other side of the same rule: a database or a Kubernetes cluster whose row was archived and
  that is on the database cluster or the management cluster again, for example put back by hand, is listed again at the
  first refresh two minutes after the archive, where it was listed again at the next refresh. It gets a new id, as
  before. A delete through ProxCloud archives the row at once, as before. Nothing is migrated, and nothing is to be
  done at the upgrade.

### Fixed

- **Databases and clusters: one created while a list of the project is under way keeps its row and its id** (refs
  #780, `internal/cloud/dbaas/syncprovider.go`, `internal/cloud/kamaji/syncprovider.go`). The refresh behind a list of
  the project's databases or Kubernetes clusters, a read of one Kubernetes cluster and the 15-minute services sync
  reads the database cluster or the management cluster first and the project's rows afterwards, and archives a row
  whose database or Kubernetes cluster that first read does not hold. A create applies its Application and then
  inserts its row: when both fell between the two reads of a refresh, the refresh archived the new row. The id the
  create had answered then answered `404`, and the next refresh wrote a new row for the database or Kubernetes cluster,
  with another id and another creation date. The customer console lists the databases every 15 seconds while one is
  not settled, which is when a second create could meet a refresh. The two providers of the refresh now say, as the
  Proxmox ones do, that a row is kept for two minutes from its creation (`VanishGrace`); an older row whose database
  or Kubernetes cluster is not there is archived as before. The other order needs no change and is held by a test too:
  a refresh that runs between a create's apply and its insert writes a row, and the create's insert lands on that row.
  Proven by tests through the list and the create routes, with a fake database cluster, a fake management cluster and
  a fake Proxmox (`test/integration/dbaas_refresh_grace_test.go`, `kamaji_refresh_grace_test.go`); they hold the two
  minutes too. Not seen on a deployment, and not verified on a lab.
