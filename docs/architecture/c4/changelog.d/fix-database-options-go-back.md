## 2026-12-31: Database options and plugins that never came up

**What changed:** DBaaS takes out a PostgreSQL option or MariaDB plugin that did not come up without the checks that its failed rollout cannot pass. PostgreSQL's logical databases are still read for uses, unless no instance has started and no successful sync had the option. The services sync deletes the pod of a CloudNativePG instance that cannot start and mounts a package which its Cluster no longer asks for. The row of an index rebuild is deleted with its database, and definitions that are no longer needed are cleared.

**Why:** The checks for a safe rollout also refused the way back. CloudNativePG rolls no instance while another one is not active, so the values alone do not end the failure. Saved index definitions can hold values from the customer's tables.

**Diagrams updated:** None. The portal already deletes pods of this cluster with the same credential.
