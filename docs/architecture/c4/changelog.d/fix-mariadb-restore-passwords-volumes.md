## 2026-12-25: a restored MariaDB database starts, and a deleted one leaves no volumes

**What changed:**

- Component "DBaaS" (`dbaas/service.go`): the portal writes the root password of a new MariaDB database (`<id>-root`) before its
  Application, for a restore the one of its source, read in the project's own namespace. The password secrets that can change
  carry the label by which mariadb-operator follows a Secret.
- `DeleteDatabase` notes the wish on the marker Secret before it deletes the Application. The orphan sweep deletes the volume claims of a
  MariaDB database for that note alone; without it the claims, the secrets and the namespace stay. The marker also has the engine, and from the
  delete on the Application of a MariaDB database, so that its backups can be restored until the sweep has removed the password.
- ArgoCD deletes a MariaDB database in the background (the finalizer `…/background`, set at the delete), because the operator's
  ClusterRoleBinding for several instances holds a foreground delete for ever.
- The Application of a new MariaDB database notes with how many instances it was made. For older ones ArgoCD's history
  and what is asked for now say whether a backup can start several.
- No new right: `get` and `delete` on volume claims came with the rebuild of an instance (platform chart 0.1.6).

**Why:** a physical backup brings the accounts of its source along, so a copy with a root password of its own never started.
The operator keeps volumes for good, and a sweep that cannot tell a delete from a lost Application must not remove data.

**Diagrams updated:** none (docs/architecture/c4/c3-components.md, row "DBaaS")
