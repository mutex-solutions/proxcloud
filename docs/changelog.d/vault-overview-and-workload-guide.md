### Added

- The Managed Vault page shows the price, the limits, the last usage measurement, the age of the last backup, the next login expiry (Vault administrators only) and a warning for a location with one server, before and after a project enables Vault.
- **Connect** on the Managed Vault page shows the address, the namespace, the region and the mounts of a location and issues a one-time CLI token. It needs Vault read and project cloud API access. The credential of a new application login is shown with the address.
- The Managed Vault guide has a complete pod and a complete Linux service that read a secret through the OpenBao Agent, with the output in memory and a reload after a change.
