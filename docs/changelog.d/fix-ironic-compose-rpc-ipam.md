### Fixed

- The standalone Ironic Compose package keeps the conductor's fixed RPC address out of Docker's dynamic allocation pool, so the portal API cannot take it during startup.
