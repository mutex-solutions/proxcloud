### Changed

- Update MariaDB's TCP proxy from HAProxy `3.0.33-alpine` to `3.0.35-alpine` in the `database-cluster` chart source (`0.7.4`). Moving a database from `0.7.3` replaces the proxies and closes open connections without restarting the database instances.
