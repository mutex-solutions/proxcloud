## 2026-12-31: Keep each Vault inventory check within one sampling window

**What changed:** `vaultMeterCheckpoint.finish` in `internal/cloud/vault_meter.go` checks the start of the walk as well
as its completion. A walk crossing into another window clears the pending hour proofs without discarding the verified
display count. `internal/cloud/vault_meter_test.go` covers the UTC month boundary and recovery on fresh evidence.

**Why:** A delayed opening check could finish just after midnight and stand in for a missing closing check. The
receipt key, tariff selection, opt-in switch and invoice settlement flow are unchanged. No new component or data store.
