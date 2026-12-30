### Added

- Operators can compare an offline Metal lease to its upstream Ironic node record and retain the result in the lease receipts. An unavailable or inconsistent record quarantines the lease without releasing its holds. The [read-only check](../metal-a.md#optional-compare-an-offline-lease-to-an-ironic-node-record) is off by default and does not provision or power a machine.
