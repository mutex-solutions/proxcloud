### Changed

- The platform release moves to services gateway 0.5.4, database chart 0.8.1 and platform chart 0.1.11. An upgrade from 0.19.x accepts all three. Where object storage runs, the two gateway pods are replaced one after the other: new requests can fail for some seconds, and a transfer still open after 295 seconds must be repeated.
- On a platform with this release, new databases can have query statistics (PostgreSQL 18) and startup plugins (MariaDB 11.8), and `spec.objectStore.meterEventHeader` can be switched on. Existing databases keep their chart until you move them with `bump-chart`. For a MariaDB that replaces its proxies with HAProxy 3.0.35 and closes open connections once; the instances do not restart.
