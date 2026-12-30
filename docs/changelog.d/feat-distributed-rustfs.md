### Added

- A new portal-managed object store pair can opt in to distributed RustFS through the installation API. Each store uses four local drives on four selected Proxmox hosts. The tenant S3 endpoint and the separate internal store are unchanged.

### Upgrade notes

- Standalone is still the default. An upgrade does not move existing objects or convert a store in place. Existing Ansible installs are unchanged. Distributed switch-off and Remove are not automated. The distributed path has offline render and validation coverage; four-host failover and recovery are not yet verified.
