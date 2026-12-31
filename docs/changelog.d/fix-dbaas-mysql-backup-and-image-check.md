### Fixed

- The backup jobs of a MySQL database can reach its instances. The database's network policy dropped the call, so every backup failed. This is in database chart `0.8.0`: existing databases take it with `bump-chart` once the provider pins that version. MySQL stays marked as not recommended: on the platform-managed store its backups still cannot be listed, and restores do not work yet.
- **Update and rebuild** of a PostgreSQL database's system image waits until the server really runs another image before it builds the indexes again. Where the container runtime reports only a digest, a pod that named the new image while its container still ran the old one could pass for finished.
- `docs/api.md` describes the fields `read_endpoint`, `read_endpoint_host` and `read_endpoint_lb` of a database.
