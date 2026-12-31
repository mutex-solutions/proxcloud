### Added

- Managed Vault: a restore can take the snapshot from an exported copy that the operator mounts, so the loss of the internal object store no longer makes the export useless. The portal checks the receipt, the manifest, the recorded snapshot and the journal before it sends anything. `deploy/scripts/vault-export.sh` downloads an export and keeps it only when its size and SHA-256 match.

### Changed

- Managed Vault: `manifest.json` in an export also has `snapshotJournal`, the journal head at the time of the snapshot. A restore from an exported copy needs an export with this field.
