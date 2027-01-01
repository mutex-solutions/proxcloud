### Fixed

- Managed Vault recovery and review now accept intact backups of projects with deeply nested secret paths.
- Vault usage sampling runs across installations in parallel and moves on when a site times out, without cutting healthy sites short to start another batch.
- Snapshot expiry cleans up completed uploads whose version was not recorded, only at the exact key reserved for the capture.
- Block-volume gateway setup and rotation return a conflict that names the Proxmox token policy when it prevents a non-expiring gateway token.
