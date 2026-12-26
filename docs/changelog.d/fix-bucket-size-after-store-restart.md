### Upgrade notes

- **No migration is needed.** The portal does not guess when RustFS counted a bucket. If the bucket has no recorded count time, the portal checks the store's last completed count instead.
- **After a RustFS restart**, billing keeps the last known size if the portal can tell that the bucket's last count predates the restart. The next count can take minutes or, on large stores, hours. If the store omits its response date or any online server's uptime, the portal uses the reported size even if it is stale. The same applies if no count finishes within 24 hours of startup.
- Ceph and stores without count information, including the installer's RustFS 1.0.4, are read as before.

### Fixed

- **RustFS bucket usage after a restart.** An emptied bucket could be billed at its old size again, and a growing bucket at too little. The portal now checks counts against the store's start time. For a bucket that changed during a count, it can use what the count found instead of the running total. See [how the portal chooses a size](docs/cloud-integration.md#sizes-after-a-restart-of-a-rustfs-store).
- A delayed refresh no longer overwrites a newer count. Removing a quota takes effect even while the previous size is held.
