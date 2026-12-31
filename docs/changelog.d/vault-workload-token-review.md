### Added

- The portal can verify the token of a Kubernetes service account for Managed Vault: it asks the managed cluster itself, for one audience, and compares the UIDs of the cluster, the namespace and the account with the recorded ones. No login route uses it yet.
