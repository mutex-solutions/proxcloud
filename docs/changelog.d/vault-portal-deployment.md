### Added

- Configure the independent Vault continuity disk on Docker Compose or Kubernetes. Compose can also publish the optional native mTLS listener on a private address.

### Fixed

- The Compose upgrade script refuses portal releases older than v0.20.0 when Vault is recorded or its PostgreSQL state cannot be checked. A development build is accepted with a warning.
