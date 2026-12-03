### Fixed

- **A deleted project's final charge alerts only when something is left to charge**
  (#633, `internal/platform/billingjob/stopped.go`, `internal/platform/pricing/bill_build.go`). `ChargeStoppedProject`
  charges the cycle the project's `billingStoppedAt` falls in. A project stopped in the last half hour of a month
  whose deletion cascade kept failing past the send at 00:30 found that cycle's bill already sent: every retry of the
  deletion sweep (once a minute) got `ErrChargeReconciliation`, and `project/deletion.go` logged
  `ERROR alert=project_final_charge_unbilled` each time, although the held passes at 00:00 had billed that hour. The
  final charge now first reads the cycle's issued bill and returns without charging when every item of the project
  has its watermark at or past the end of the unit the project stopped in (or of the row's deletion, for a row
  deleted earlier). A unit the issued bill did not count still returns `ErrChargeReconciliation` and the alert. The
  same check covers the side a project leaves in a move (`alert=project_move_unsettled`). Checked with the
  integration fixture: a project stopped at 23:50 on the 31st, the minute and hour passes at 00:00, the bill sent at
  00:30, then a sweep whose cascade fails logs no alert and the final charge returns nil (the test fails on the
  previous `main` with the alert logged); without the 00:00 passes the alert is still logged and October keeps the
  3 hours it was billed. Not verified on a lab.
