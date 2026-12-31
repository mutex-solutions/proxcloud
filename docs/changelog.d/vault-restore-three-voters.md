### Added

- Managed Vault: a snapshot can be restored for a Vault with three voters. The portal stops all three old voters, puts the snapshot into one voter on a new disk, and then starts the other two on new disks in the phase `joining_voters`. Vault stays closed until all three are healthy. The old disks stay and are not used again.

### Changed

- `GET .../vault/voters` answers `409` while a recovery case moves Vault to new disks. Before, it could show the Proxmox hosts of the old disks.
