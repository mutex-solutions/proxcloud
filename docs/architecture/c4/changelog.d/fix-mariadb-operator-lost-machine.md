## 2026-12-25: MariaDB's operator on two machines, a new password that is checked

**What changed:**

- Component "Platform installations": with more than one `dbaas` machine the run renders mariadb-operator's controller and
  webhook with two pods each, on different machines, with an election, a disruption budget and short tolerations
  (`operatorPair` in `internal/platformlife/databases.go`). With one machine the render is what it was.
- Component "Platform runs": between waves and machines an upgrade waits until each Deployment of MariaDB's operator has a pod that works, not all of them.
- Component "DBaaS": `RESET_PASSWORD` and `RESET_USER_PASSWORD` of a MariaDB database make a `Connection` of mariadb-operator and
  wait until its login with the new password worked (`dbaas/mariadb_password.go`); otherwise the old password is put back and
  checked the same way. While a reset is open, the account's Secret carries the old password and the annotation `proxcloud.io/password-reset`
  (which request has it, until when): another reset and `GET_CONNECTION_INFO` are refused, and the orphan sweep of the sync finishes one that was left. The
  Secrets with passwords carry `k8s.mariadb.com/watch`. The provider's ClusterRole gets `list`, `create` and `patch` on
  `connections` (platform chart 0.1.8).

**Why:** the operator and its webhook ran once, beside the databases. A lost machine that held a primary and one of them left
the database without a primary until it came back. A new password was handed out although the operator looked at the Secret
again only after 10 hours; it reports no change of a password, and the portal cannot reach the database behind its address filter,
so a login by the operator is the proof.

**Diagrams updated:** none (docs/architecture/c4/c3-components.md, rows "DBaaS" and "Platform installations")
