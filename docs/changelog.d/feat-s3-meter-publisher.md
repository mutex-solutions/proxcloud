### Added

- `s3-meter publish` converts a dedicated gateway Kafka stream to private, numbered collector segments. It archives the original metering lines, resumes at the stored broker offset, and refuses gaps rather than skipping records.
- The verified S3 billing runbook shows the Admin API requests for a provider-scoped tariff and payer assignment.
