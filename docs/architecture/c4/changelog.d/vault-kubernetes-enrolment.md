## 2026-12-31: application logins of Vault can name a Kubernetes account

**What changed:** An application login has a second kind. It records the cluster, the namespace and the service account with their UIDs and an audience of its own, and creates the same one-path policy and role without a SecretID. The journal, quota, listing, revocation and cleanup are shared with the AppRole logins.

**Why:** One store of grants means one set of checks after a transfer, a suspension, a restore or a replaced secret, and one journal that a regional recovery has to follow.

**Diagrams updated:** none. Updated the code view.
