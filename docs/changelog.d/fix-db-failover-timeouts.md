### Added

- `PROXCLOUD_DB_PEER_TIMEOUT`: with a database that has a standby, the API drops its connections to a primary that lost power after this time (for example `10s`) instead of waiting up to 15 minutes for the kernel. Off by default.
