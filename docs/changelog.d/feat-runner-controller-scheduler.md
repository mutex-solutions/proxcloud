### Added

- Add bounded, fair scheduling and retry backoff for the managed runner controller. Pools on a rate-limited GitHub installation wait without blocking other installations. Runner execution remains disabled until a qualified runtime is configured.
