### Added

- `s3-meter check-draft` compares an unsigned monthly S3 evidence draft with the existing event ledger before signing. It reports missing, extra and conflicting event IDs even when aggregate counters match. It does not seal a period or change a bill.
