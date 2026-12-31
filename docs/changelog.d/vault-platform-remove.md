### Added

- Managed Vault: a platform with a Vault can be removed. Until now **Remove** was refused for good once a Vault was published. `POST /api/v1/admin/platform/installations/{id}/vault/withdraw` takes the Vault out of service and takes a snapshot; after `vault/export` the Remove starts with `deleteData` and a confirmation that names the number of projects. The run deletes the Vault before anything else, stops at any raft disk that the portal did not record, and ends the provider, the bindings and the attachments of every project. `vault/publish` puts a withdrawn Vault back into service instead. A Vault that was never published goes with the Remove without these steps.
- Managed Vault: the hours that were metered before a Vault was taken out of service or removed are still charged.
