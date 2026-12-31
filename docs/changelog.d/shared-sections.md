### Upgrade notes

- Allow up to 28 PostgreSQL connections per API replica beyond `PROXCLOUD_DB_MAX_CONNS`, up from 16. The extra sessions open on demand: four for shared operations and eight for Vault requests. During a rolling upgrade, older replicas still use only their previous guards.

### Fixed

- API replicas now take turns updating a provider's worker firewalls, changing policies on the same RustFS store, and seeding system mail templates. If a PostgreSQL lock session fails, the API logs a warning and continues without cross-replica protection.
