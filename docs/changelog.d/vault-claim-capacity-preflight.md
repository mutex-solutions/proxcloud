### Added

- Vault checks system workers, including those still joining, before preparing the namespace and again before requesting the Raft disk. Each host's local boot store must fit the whole claim with 15% left free, and the `std` storage class must use that store. Operators with an already prepared namespace can restore the saved hosts to match the live deployments without moving workers or replacing the seal.
