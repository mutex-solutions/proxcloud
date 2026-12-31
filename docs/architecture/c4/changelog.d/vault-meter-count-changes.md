## 2026-12-31: Keep Vault hours across rotations, login changes and count changes

**What changed:** Two observations of an hour now have to agree on scope, tariff and stop time only
(`internal/cloud/vault_meter.go`). The inventory revision stays in the observation but is not compared, and
`VaultUsageContinuity` in `internal/platformlife/vault_evidence.go` leaves out the journal head. It still binds the
cluster, the seal and the workload, and an open recovery case refuses it. When the counts differ, the receipt holds
the lower of the opening and the closing sample, for secrets and for keys. The samples inside the hour must succeed with
the same terms, but do not set a count. The inventory walk reads up to 101 directories.

**Why:** The revision changes at every reservation and rotation, and the journal head at every login change of any
project in the location, so one customer's change voided the hour of all others. A missing or failed sample still
produces no receipt, and a receipt is still written once for each project, service and hour. No new component or data store.
