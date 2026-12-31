### Added

- Vault administrators can grant one secret path to a Kubernetes service account of a managed cluster, in the console and with `POST /project/{id}/vault/approles`. No SecretID is issued. The list shows the role, audience and Vault namespace, and revoking works as for other application logins. The workload endpoint does not accept these logins yet.
