### Added

- Stage 40 of the management HA preview prepares two CloudNativePG controllers on separate nodes and checks the live database before enabling portal replicas. Use `database` before `on` and again before `off`. Move consumers back and remove the VIP Services manually before rollback. The preview is not a production failover guarantee.
