### Added

- Managed Vault admins can permanently destroy one KV version or forget an entire path with typed confirmation. Destroying a version keeps the paid path; forgetting it releases one slot and revokes access tied to the old item. Older snapshots may still contain forgotten secrets. If a forget is interrupted, Vault maintenance finishes it within 15 minutes without touching a new secret at the same path.
