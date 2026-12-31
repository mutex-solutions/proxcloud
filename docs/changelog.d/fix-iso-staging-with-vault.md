### Fixed

- ISO uploads and URL imports keep working when the native Vault listener is on. The chart no longer sets a pod-wide `fsGroup` when an ISO staging volume is configured, which could change the private modes of that volume.
