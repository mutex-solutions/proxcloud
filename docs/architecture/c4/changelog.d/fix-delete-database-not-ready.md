## 2026-12-26: the portal deletes the operator's object of a deleted database

**What changed:**

- Component "DBaaS" (`dbaas/service.go`, `deleteEngineObject`): after the Application, a delete also deletes the object that the operator
  runs the database from, `clusters.postgresql.cnpg.io` or `mariadbs.k8s.mariadb.com`. The orphan sweep does it again while the
  Application is still being deleted, but only when the marker Secret, read again, says that the portal was asked, and only the object
  that this Application made. A failure is a line in the log, and the delete goes on.
- The orphan sweep (`podLeft`) keeps the marker, the backup credentials and the project's namespace while a pod of the database is left, and
  counts it as pending, so the teardown of the project waits.
- A new right for the Database provider: `delete` on these two objects (platform chart 0.1.9, `deploy/dbaas-cluster/rbac.yaml`). Until now
  it only read them.

**Why:** ArgoCD deletes the objects of the highest sync wave first and waits for them. Those are the customer's logical databases, users and
grants, and their finalizers wait for a server that takes the change. A database that was not ready was therefore never removed, nor was a
PostgreSQL database with a client connected to such a logical database. Both operators drop these finalizers once their own object is gone.
Another order of the sync waves would not do: the operators' webhooks refuse a user of a database that does not exist yet.

The Application can now be gone before the last pod. PostgreSQL still archives then, and a namespace that is deleted while a pod on a lost
machine holds it takes no new database until that machine is back.

**Diagrams updated:** none (docs/architecture/c4/c3-components.md, row "DBaaS")
