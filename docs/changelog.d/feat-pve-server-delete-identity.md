### Added

- A guarded server deletion can now require the original VM UUID and compute service. A stale plan stops before retirement. Verify that every API replica supports `ifServerUUID` before relying on it.
