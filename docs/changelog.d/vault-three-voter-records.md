### Added

- Managed Vault: a new installation on three system hosts can be prepared with `replicas: 3`. The portal makes and records a disk claim and a certificate for each voter and starts the first one. This version does not start the other two, so such a Vault cannot be published yet. A one-voter installation is never converted.
- With three voters, a Vault snapshot records all of them and which one was active.
