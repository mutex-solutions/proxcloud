### Added

- **An invoice waits for its verified S3 period.** When an S3 tariff was authorized for a customer and month, the invoice of that month stays open until the period is posted or you record that nothing is charged for it (`s3-meter no-charge` with a reason). The invoice went out at 00:30 on the first before, so evidence that came later could not be charged any more. Setting the bill to sent or paid by hand, or moving it to another customer, is refused until then too; a bill with a posted period stays with its customer. No other invoice waits. `s3-meter settlements` lists every authorized month and what it waits for.
- **The portal can post approved S3 periods by itself** (off by default, `PROXCLOUD_S3_PERIOD_POSTING_ENABLED=true`, native billing only). `s3-meter approve` records your yes to one sealed evidence digest for one customer and plan; the hourly job `s3PeriodPosting` posts it once. `s3-meter post` still works by hand.

After the upgrade an ended month that was authorized but never posted holds its open bill too: look at `s3-meter settlements`, then post it or record `no-charge`.
