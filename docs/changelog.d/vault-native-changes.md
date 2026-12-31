### Added

- With a short token issued for writing, the `bao` command line can write a secret, delete or undelete a version and encrypt with a Transit key at the workload endpoint of Managed Vault. A reading token can decrypt. These requests share the limits, the check-and-set rule and the audit log with the console, and never create a key. Application logins still only read their one path. After the update, [renew the edge](../managed-vault.md#5-customer-enable-and-clients).
