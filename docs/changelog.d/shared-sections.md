### Upgrade notes

- Drain older replicas before relying on the shared leases. Allow up to 24 PostgreSQL connections per API replica beyond `PROXCLOUD_DB_MAX_CONNS`, up from 16. The extra sessions open on demand: eight of them are for Vault requests.

### Fixed

- Worker firewall changes and RustFS policy updates stop when the API loses the provider lease instead of continuing under a process lock alone.
- Concurrent API starts seed missing mail templates in one transaction without replacing operator edits.
