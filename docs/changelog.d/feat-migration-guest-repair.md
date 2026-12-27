### Added

- **Linux repair for disk migrations.** Operators can set a repair CD and its SHA-256 on a provider. The [migration job](docs/api.md#operator-disk-migrations) checks the CD before copying disks and repairs a BIOS or UEFI guest without a network card. It removes the CD and leaves the VM stopped. Kernels with the virtio drivers built in, such as Ubuntu 24.04's, are accepted, and a failed check is named by a fixed code. Without a CD, the job still copies disks only.
