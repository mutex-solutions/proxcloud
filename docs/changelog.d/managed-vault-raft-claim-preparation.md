### Added

- Added an installation-locked preparation step for the fresh single-voter Vault PVC. It records the original claim UID and refuses adoption; it does not mount a disk, initialize OpenBao or enable Vault.
