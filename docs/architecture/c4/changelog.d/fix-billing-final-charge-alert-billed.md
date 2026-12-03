## 2026-12-03: a deleted project's final charge alerts only when something is left to charge (#633, no new element)

**What changed:** no container, component or relation. `billingjob.Service.chargeProjectAt`
(`internal/platform/billingjob/stopped.go`), on the side that charges (`ChargeStoppedProject`, the profile a project
leaves in `settleMove`), reads the cycle's issued bill (`pricing.Repo.IssuedBill`, `internal/platform/pricing/billrepo.go`,
also used by `ChargeBillingResources` now) and skips the charge when `pricing.ChargedUpTo`
(`internal/platform/pricing/bill_build.go`) finds every item of the project with its minute or hour watermark at or past
the end of what it ran. Anything left still goes to `ChargeBillingResources`, which answers `ErrChargeReconciliation`.

**Why:** a project stopped in the last half hour of a month, with a deletion cascade failing past the bill send at
00:30, got `ErrChargeReconciliation` at every sweep (once a minute), each logged as
`alert=project_final_charge_unbilled`, although the held passes at 00:00 had billed the unit it stopped in.

**Diagrams updated:** `c4-code.md`, the billing rating table: a row for `ChargeStoppedProject` and `ChargedUpTo`, and the
line references of `ChargeBillingResources`, `MoveProject`, `MoveOrganization` and `settleMove` refreshed.
