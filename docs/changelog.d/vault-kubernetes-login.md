### Added

- A Kubernetes service account with a Managed Vault login can sign in at the workload endpoint with its own token (`/v1/auth/kubernetes/login`) and read its one secret. The managed cluster reviews the token at each login. The answer is a token for at most five minutes; no SecretID is given out. Renew the native edge after the update: the portal refuses native requests while the edge runs another route list.
