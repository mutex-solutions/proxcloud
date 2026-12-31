### Fixed

- **Verified S3 request and egress charges work for a site of any size.** `s3-meter export-counters`, `export-owners`, `draft`, `check-draft` and `seal` refused a month of more than 50,000 requests, so a busy site could never charge it. They now read any number of requests with little memory. The events of the evidence have to be in event ID order, as `draft` writes them.
- **One request without an owner no longer blocks the month.** A request in the second in which its bucket was created, or of a project whose payer is not proven for the whole month, is signed without an owner. Nobody is charged for it, and the reports count it.
- **A late request no longer blocks the posting.** What reaches the ledger after the seal is not charged. Until the first posting, `s3-meter seal` with newly signed evidence replaces the seal.
- **A project that was disabled, moved, detached or deleted no longer blocks the charge** of the payer's other projects, and its own usage of the month is still charged to the payer that the signed evidence names. A payer who is suspended by now is charged too.
- **`s3-meter authorize` refuses a payer that could never be posted** (another currency than the site's base currency), instead of holding the invoice of the month.
