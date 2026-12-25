## 2026-12-25: The system image of a PostgreSQL database is updated in place

**What changed**
- Component DBaaS: new action `UPDATE_SYSTEM_IMAGE` (`internal/cloud/dbaas/systemimage.go`, with its two queries and the list of old time zone names beside it).
  New relation: the API connects to a customer's PostgreSQL database, on the load balancer address of the database cluster,
  port 5432, TLS checked against the CA CloudNativePG made for that database, read only.
- The Application of an updated database has the annotation `proxcloud.io/os-base-since`. A restore to a time before it takes
  the Debian 11 image. The sync compares the pods with it for `system_image_updating`, and `UPGRADE` waits for its end.
- Before the look and after it the action reads the `Cluster` too: not ready or a full disk is a refusal. With several instances
  the provider's chart comes along only when the `Cluster` has its PostgreSQL parameters already (`parametersArrive` in `holds.go`).

**Why**
- The images on Debian 11 get no more fixes, and a customer could only copy the data into a new database. Collation `C`, the
  default of every database here, sorts by byte on every Debian release. What a customer stored in another way can give wrong
  answers without an error, and only a query inside the database can tell. That query has lists of what is proven and refuses the rest.
- The query needs no new right in Kubernetes: the API already reads the account and the address for the connection info.
  `pods/exec` stays ruled out, and a Job would need a new chart.

**Diagrams updated:** none; the component table of c3-components.md.
