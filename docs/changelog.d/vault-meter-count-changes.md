### Fixed

- Opt-in Vault metering no longer drops an hour when a key is rotated, a secret is reserved, or any project in the location changes a login. An hour in which the number of secrets or keys changed is charged at the lower of the counts taken just before and just after it, where it was not charged at all before. Projects with up to 100 folders are metered (63 before). See [Billing](docs/billing.md#resource-types--billable-attributes).
